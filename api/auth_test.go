package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/plate-platform/plate-auth-common/auth"
)

func init() {
	gin.SetMode(gin.TestMode)
}

// HMAC-signed JWT for tests — avoids JWKS HTTP dependency.
const testHMACSecret = "test-hmac-secret-do-not-use-in-prod"
const testAdminRole = "platform-admin"

func mintToken(t *testing.T, role string, audience string, issuer string) string {
	t.Helper()
	claims := jwt.MapClaims{
		"sub":   "user-123",
		"email": "u@example.com",
		"exp":   time.Now().Add(time.Hour).Unix(),
		"role":  role,
	}
	if audience != "" {
		claims["aud"] = audience
	}
	if issuer != "" {
		claims["iss"] = issuer
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	s, err := tok.SignedString([]byte(testHMACSecret))
	if err != nil {
		t.Fatalf("mint token: %v", err)
	}
	return s
}

func testValidator(t *testing.T) *jwtValidator {
	t.Helper()
	v, err := newJWTValidator(auth.Config{
		Enabled:    true,
		Provider:   auth.ProviderSupabase, // supabase reads "role" claim directly
		HMACSecret: testHMACSecret,
	})
	if err != nil {
		t.Fatalf("new validator: %v", err)
	}
	return v
}

// runMW invokes the middleware against a synthetic request; returns the
// recorded response code so each test stays single-assertion.
func runMW(mw gin.HandlerFunc, method, path string, headers map[string]string) int {
	r := gin.New()
	r.Use(mw)
	r.Handle(method, path, func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	req := httptest.NewRequest(method, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code
}

// ─── s2sOnlyMW (POST /usage/events) ─────────────────────────────────────

func TestS2SOnly_AcceptsValidToken(t *testing.T) {
	mw := s2sOnlyMW([]string{"svc-token-1"})
	got := runMW(mw, "POST", "/api/v1/usage/events", map[string]string{
		"Authorization": "Bearer svc-token-1",
	})
	if got != http.StatusOK {
		t.Errorf("valid S2S token → %d, want 200", got)
	}
}

func TestS2SOnly_DeniesBrowserOrigin(t *testing.T) {
	// Critical: plan §12.3 — leaked tokens cannot be used from a browser.
	mw := s2sOnlyMW([]string{"svc-token-1"})
	got := runMW(mw, "POST", "/api/v1/usage/events", map[string]string{
		"Authorization": "Bearer svc-token-1",
		"Origin":        "http://localhost:3000",
	})
	if got != http.StatusForbidden {
		t.Errorf("browser-origin POST with valid token → %d, want 403", got)
	}
}

func TestS2SOnly_RejectsMissingAuth(t *testing.T) {
	mw := s2sOnlyMW([]string{"svc-token-1"})
	got := runMW(mw, "POST", "/api/v1/usage/events", nil)
	if got != http.StatusUnauthorized {
		t.Errorf("missing auth → %d, want 401", got)
	}
}

func TestS2SOnly_RejectsUnknownToken(t *testing.T) {
	mw := s2sOnlyMW([]string{"svc-token-1"})
	got := runMW(mw, "POST", "/api/v1/usage/events", map[string]string{
		"Authorization": "Bearer wrong-token",
	})
	if got != http.StatusUnauthorized {
		t.Errorf("unknown token → %d, want 401", got)
	}
}

// ─── adminOrS2SMW (GET /cost/*) ────────────────────────────────────────

func TestAdminOrS2S_AcceptsS2S(t *testing.T) {
	v := testValidator(t)
	mw := adminOrS2SMW([]string{"svc-token-1"}, v, testAdminRole)
	got := runMW(mw, "GET", "/api/v1/cost/summary", map[string]string{
		"Authorization": "Bearer svc-token-1",
	})
	if got != http.StatusOK {
		t.Errorf("S2S → /cost/* → %d, want 200", got)
	}
}

func TestAdminOrS2S_AcceptsAdminJWT(t *testing.T) {
	v := testValidator(t)
	mw := adminOrS2SMW([]string{"svc-token-1"}, v, testAdminRole)
	got := runMW(mw, "GET", "/api/v1/cost/summary", map[string]string{
		"Authorization": "Bearer " + mintToken(t, testAdminRole, "", ""),
	})
	if got != http.StatusOK {
		t.Errorf("admin JWT → /cost/* → %d, want 200", got)
	}
}

func TestAdminOrS2S_RejectsNonAdminJWT(t *testing.T) {
	v := testValidator(t)
	mw := adminOrS2SMW([]string{"svc-token-1"}, v, testAdminRole)
	got := runMW(mw, "GET", "/api/v1/cost/summary", map[string]string{
		"Authorization": "Bearer " + mintToken(t, "user", "", ""),
	})
	if got != http.StatusForbidden {
		t.Errorf("non-admin JWT → /cost/* → %d, want 403", got)
	}
}

func TestAdminOrS2S_RejectsMissingAuth(t *testing.T) {
	v := testValidator(t)
	mw := adminOrS2SMW([]string{"svc-token-1"}, v, testAdminRole)
	got := runMW(mw, "GET", "/api/v1/cost/summary", nil)
	if got != http.StatusUnauthorized {
		t.Errorf("missing auth → /cost/* → %d, want 401", got)
	}
}

func TestAdminOrS2S_RejectsInvalidJWT(t *testing.T) {
	v := testValidator(t)
	mw := adminOrS2SMW([]string{"svc-token-1"}, v, testAdminRole)
	got := runMW(mw, "GET", "/api/v1/cost/summary", map[string]string{
		"Authorization": "Bearer this.is.not.a.jwt",
	})
	if got != http.StatusUnauthorized {
		t.Errorf("malformed JWT → /cost/* → %d, want 401", got)
	}
}

// ─── adminOnlyMW (GET /admin/*) ────────────────────────────────────────

func TestAdminOnly_RejectsS2S(t *testing.T) {
	// Critical: S2S tokens are explicitly forbidden on /admin/* per plan §12.3.
	v := testValidator(t)
	mw := adminOnlyMW(v, testAdminRole)
	got := runMW(mw, "GET", "/api/v1/admin/backfill-status", map[string]string{
		"Authorization": "Bearer svc-token-1",
	})
	if got != http.StatusUnauthorized && got != http.StatusForbidden {
		t.Errorf("S2S → /admin/* → %d, want 401/403", got)
	}
}

func TestAdminOnly_AcceptsAdminJWT(t *testing.T) {
	v := testValidator(t)
	mw := adminOnlyMW(v, testAdminRole)
	got := runMW(mw, "GET", "/api/v1/admin/backfill-status", map[string]string{
		"Authorization": "Bearer " + mintToken(t, testAdminRole, "", ""),
	})
	if got != http.StatusOK {
		t.Errorf("admin JWT → /admin/* → %d, want 200", got)
	}
}

func TestAdminOnly_RejectsNonAdminJWT(t *testing.T) {
	v := testValidator(t)
	mw := adminOnlyMW(v, testAdminRole)
	got := runMW(mw, "GET", "/api/v1/admin/backfill-status", map[string]string{
		"Authorization": "Bearer " + mintToken(t, "user", "", ""),
	})
	if got != http.StatusForbidden {
		t.Errorf("non-admin JWT → /admin/* → %d, want 403", got)
	}
}

func TestAdminOnly_NilValidator(t *testing.T) {
	// When auth is disabled (cfg.Enabled=false), no admin path should accept anyone.
	mw := adminOnlyMW(nil, testAdminRole)
	got := runMW(mw, "GET", "/api/v1/admin/backfill-status", map[string]string{
		"Authorization": "Bearer something",
	})
	if got != http.StatusUnauthorized {
		t.Errorf("nil validator → /admin/* → %d, want 401", got)
	}
}

// ─── jwtValidator standalone behavior ─────────────────────────────────

func TestJWTValidator_AudienceMismatch(t *testing.T) {
	v, err := newJWTValidator(auth.Config{
		Enabled:    true,
		Provider:   auth.ProviderSupabase,
		HMACSecret: testHMACSecret,
		Audience:   "expected-aud",
	})
	if err != nil {
		t.Fatalf("new validator: %v", err)
	}
	token := mintToken(t, testAdminRole, "wrong-aud", "")
	if _, err := v.validate(token); err == nil {
		t.Errorf("expected audience mismatch error, got nil")
	}
}

func TestJWTValidator_IssuerMismatch(t *testing.T) {
	v, err := newJWTValidator(auth.Config{
		Enabled:    true,
		Provider:   auth.ProviderSupabase,
		HMACSecret: testHMACSecret,
		Issuer:     "expected-iss",
	})
	if err != nil {
		t.Fatalf("new validator: %v", err)
	}
	token := mintToken(t, testAdminRole, "", "wrong-iss")
	if _, err := v.validate(token); err == nil {
		t.Errorf("expected issuer mismatch error, got nil")
	}
}

func TestJWTValidator_SkipVerify(t *testing.T) {
	// SkipVerify is dev-only; ensure it actually accepts unverified tokens.
	v, err := newJWTValidator(auth.Config{
		Enabled:    true,
		Provider:   auth.ProviderSupabase,
		SkipVerify: true,
	})
	if err != nil {
		t.Fatalf("new validator: %v", err)
	}
	token := mintToken(t, testAdminRole, "", "")
	uc, err := v.validate(token)
	if err != nil {
		t.Fatalf("skip-verify rejected valid HMAC token: %v", err)
	}
	if uc.Role != testAdminRole {
		t.Errorf("role = %q, want %q", uc.Role, testAdminRole)
	}
}

// ─── Authentik role extraction (realm_access.roles) ────────────────────

func TestJWTValidator_AuthentikRoleExtraction(t *testing.T) {
	v, err := newJWTValidator(auth.Config{
		Enabled:    true,
		Provider:   auth.ProviderAuthentik,
		HMACSecret: testHMACSecret,
	})
	if err != nil {
		t.Fatalf("new validator: %v", err)
	}

	claims := jwt.MapClaims{
		"sub":   "user-456",
		"email": "auth-user@example.com",
		"exp":   time.Now().Add(time.Hour).Unix(),
		"realm_access": map[string]interface{}{
			"roles": []interface{}{testAdminRole, "other-role"},
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, _ := tok.SignedString([]byte(testHMACSecret))

	uc, err := v.validate(signed)
	if err != nil {
		t.Fatalf("validate authentik token: %v", err)
	}
	if uc.Role != testAdminRole {
		t.Errorf("authentik realm_access.roles[0] = %q, want %q", uc.Role, testAdminRole)
	}
}
