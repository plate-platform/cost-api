// Per-endpoint auth for cost-api (plan §12.3, §16).
//
// Three middleware chains:
//
//   s2sOnlyMW            — POST /api/v1/usage/events
//                          Service-to-service bearer token only.
//                          Browser-origin (Origin header) requests are explicitly denied.
//
//   adminOrS2SMW         — GET /api/v1/cost/*
//                          Platform-admin user JWT (via plate-auth-common) OR S2S token.
//                          Source services (assure-api, agents-factory) proxy here with S2S.
//
//   adminOnlyMW          — GET /api/v1/admin/*
//                          Platform-admin user JWT only. S2S is explicitly rejected so
//                          ops endpoints can't be reached by automation tokens.

package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MicahParks/keyfunc/v2"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/plate-platform/plate-auth-common/auth"
)

const (
	ctxKeyAuthSource = "cost_api_auth_source"
	ctxKeyUserCtx    = "cost_api_user_context"

	authSourceUser = "user"
)

// jwtValidator wraps a plate-auth-common Config and resolves it into a
// validate-token function. Decoupled from any single Gin middleware so it
// composes with our route-specific guards.
type jwtValidator struct {
	cfg     auth.Config
	keyFunc jwt.Keyfunc
	skip    bool // SkipVerify
}

// newJWTValidator constructs a validator from the auth config. Returns nil
// when auth is disabled (cfg.Enabled=false) — middlewares treat nil as "no
// JWT path available" and fall through to S2S-only behavior where applicable.
func newJWTValidator(cfg auth.Config) (*jwtValidator, error) {
	if !cfg.Enabled {
		return nil, nil
	}

	v := &jwtValidator{cfg: cfg, skip: cfg.SkipVerify}

	switch {
	case cfg.SkipVerify:
		v.keyFunc = func(*jwt.Token) (interface{}, error) { return []byte(""), nil }
	case cfg.HMACSecret != "":
		secret := []byte(cfg.HMACSecret)
		v.keyFunc = func(t *jwt.Token) (interface{}, error) {
			if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
			}
			return secret, nil
		}
	case cfg.JWKSURL != "":
		jwks, err := keyfunc.Get(cfg.JWKSURL, keyfunc.Options{
			Ctx:              context.Background(),
			RefreshInterval:  time.Hour,
			RefreshRateLimit: 5 * time.Minute,
		})
		if err != nil {
			return nil, fmt.Errorf("auth: init JWKS: %w", err)
		}
		v.keyFunc = jwks.Keyfunc
	default:
		return nil, fmt.Errorf("auth: must configure HMACSecret or JWKSURL when enabled")
	}

	return v, nil
}

// validate parses + validates the bearer token and returns the resolved user
// context. Returns nil + error on any failure.
func (v *jwtValidator) validate(token string) (*auth.UserContext, error) {
	if v == nil {
		return nil, fmt.Errorf("jwt validator not configured")
	}

	var parsed *jwt.Token
	var err error
	if v.skip {
		parsed, _, err = new(jwt.Parser).ParseUnverified(token, jwt.MapClaims{})
	} else {
		parsed, err = jwt.Parse(token, v.keyFunc)
	}
	if err != nil {
		return nil, err
	}
	if !v.skip && !parsed.Valid {
		return nil, fmt.Errorf("token invalid")
	}
	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		return nil, fmt.Errorf("token claims malformed")
	}

	if v.cfg.Audience != "" {
		audMatched := false
		if aud, err := claims.GetAudience(); err == nil {
			for _, a := range aud {
				if a == v.cfg.Audience {
					audMatched = true
					break
				}
			}
		}
		if !audMatched {
			if s, ok := claims["aud"].(string); ok && s == v.cfg.Audience {
				audMatched = true
			}
		}
		if !audMatched {
			return nil, fmt.Errorf("token audience mismatch")
		}
	}
	if v.cfg.Issuer != "" {
		if iss, err := claims.GetIssuer(); err == nil && iss != v.cfg.Issuer {
			return nil, fmt.Errorf("token issuer mismatch")
		}
	}

	return normalizeClaims(v.cfg.Provider, claims), nil
}

// normalizeClaims mirrors plate-auth-common's logic for extracting role / email
// / userID per provider type. Kept as a private helper so we don't pull in
// plate-auth-common's exported NewMiddleware just for the side-effect.
func normalizeClaims(provider auth.ProviderType, claims jwt.MapClaims) *auth.UserContext {
	uc := &auth.UserContext{Claims: claims}
	if sub, ok := claims["sub"].(string); ok {
		uc.UserID = sub
	}
	if email, ok := claims["email"].(string); ok {
		uc.Email = email
	} else if upn, ok := claims["preferred_username"].(string); ok {
		uc.Email = upn
	}
	switch provider {
	case auth.ProviderSupabase:
		if r, ok := claims["role"].(string); ok {
			uc.Role = r
		}
	case auth.ProviderAuthentik, auth.ProviderKeycloak:
		if realmAccess, ok := claims["realm_access"].(map[string]interface{}); ok {
			if roles, ok := realmAccess["roles"].([]interface{}); ok && len(roles) > 0 {
				uc.Role = fmt.Sprintf("%v", roles[0])
			}
		}
	}
	if uc.Role == "" {
		uc.Role = "user"
	}
	return uc
}

// ─── Middleware ──────────────────────────────────────────────────────────

// s2sOnlyMW accepts only S2S bearer tokens; explicitly rejects browser-origin
// requests (Origin header present) so that even a leaked token can't be used
// from a browser to forge usage events (plan §12.3 critical rule).
func s2sOnlyMW(tokens []string) gin.HandlerFunc {
	tokenSet := buildTokenSet(tokens)
	return func(c *gin.Context) {
		// Browser-origin denial. Browsers send Origin on all CORS-relevant
		// POSTs; server-to-server calls don't. This is the §12.3 enforcement
		// hook against forged events from compromised dashboard sessions.
		if origin := c.GetHeader("Origin"); origin != "" {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error": "browser-origin requests are not permitted on this endpoint",
			})
			return
		}
		tok, ok := extractBearer(c.GetHeader("Authorization"))
		if !ok {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing bearer token"})
			return
		}
		if _, ok := tokenSet[tok]; !ok {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
			return
		}
		c.Set(ctxKeyAuthSource, authSourceS2S)
		c.Next()
	}
}

// adminOrS2SMW allows either:
//   - S2S token (used by source-service proxies — plan §16), or
//   - User JWT with the configured admin role (direct dashboard MFE).
//
// Returns 401 if neither bearer is valid; 403 if a valid user JWT lacks the
// required role.
func adminOrS2SMW(tokens []string, v *jwtValidator, adminRole string) gin.HandlerFunc {
	tokenSet := buildTokenSet(tokens)
	return func(c *gin.Context) {
		tok, ok := extractBearer(c.GetHeader("Authorization"))
		if !ok {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing bearer token"})
			return
		}
		// Try S2S match first — cheap.
		if _, ok := tokenSet[tok]; ok {
			c.Set(ctxKeyAuthSource, authSourceS2S)
			c.Next()
			return
		}
		// Fall back to user JWT.
		if v == nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
			return
		}
		uc, err := v.validate(tok)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid token", "details": err.Error()})
			return
		}
		if uc.Role != adminRole {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error": fmt.Sprintf("requires role %q; user has %q", adminRole, uc.Role),
			})
			return
		}
		c.Set(ctxKeyAuthSource, authSourceUser)
		c.Set(ctxKeyUserCtx, uc)
		c.Next()
	}
}

// adminOnlyMW requires a user JWT with the admin role. S2S is explicitly
// rejected — ops/admin endpoints should never be reachable by automation tokens.
func adminOnlyMW(v *jwtValidator, adminRole string) gin.HandlerFunc {
	return func(c *gin.Context) {
		tok, ok := extractBearer(c.GetHeader("Authorization"))
		if !ok {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing bearer token"})
			return
		}
		if v == nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "auth not configured"})
			return
		}
		uc, err := v.validate(tok)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid token", "details": err.Error()})
			return
		}
		if uc.Role != adminRole {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error": fmt.Sprintf("requires role %q; user has %q", adminRole, uc.Role),
			})
			return
		}
		c.Set(ctxKeyAuthSource, authSourceUser)
		c.Set(ctxKeyUserCtx, uc)
		c.Next()
	}
}

// ─── Helpers ────────────────────────────────────────────────────────────

func buildTokenSet(tokens []string) map[string]struct{} {
	set := make(map[string]struct{}, len(tokens))
	for _, t := range tokens {
		t = strings.TrimSpace(t)
		if t != "" {
			set[t] = struct{}{}
		}
	}
	return set
}

func extractBearer(h string) (string, bool) {
	const prefix = "Bearer "
	if !strings.HasPrefix(h, prefix) {
		return "", false
	}
	return strings.TrimSpace(h[len(prefix):]), true
}

// Used by tests to assert nothing else owns the auth-source key.
var _ sync.Map
