package api

import (
	"context"
	"fmt"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humagin"
	"github.com/gin-gonic/gin"
	"github.com/jmoiron/sqlx"
	"github.com/plate-platform/plate-auth-common/auth"

	"github.com/plate-platform/cost-api/config"
	"github.com/plate-platform/cost-api/internal/adminstate"
	"github.com/plate-platform/cost-api/internal/pricing"
)

type Server struct {
	cfg        *config.Config
	db         *sqlx.DB
	router     *gin.Engine
	api        huma.API
	pricing    *pricing.Store
	adminState *adminstate.Store
	s2sTokens  []string
	metrics    *costAPIMetrics

	// Constructed once at boot, reused across requests.
	jwtVal       *jwtValidator
	mwS2SOnly    gin.HandlerFunc
	mwAdminOrS2S gin.HandlerFunc
	mwAdminOnly  gin.HandlerFunc
}

// NewServer wires routes per plan §12.3:
//
//   POST /api/v1/usage/events  → s2sOnly (also denies browser-origin)
//   GET  /api/v1/cost/*        → admin-OR-S2S
//   GET  /api/v1/admin/*       → admin-only (S2S explicitly rejected)
//   GET  /health               → open
func NewServer(cfg *config.Config, db *sqlx.DB) *Server {
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	router.Use(gin.Recovery())

	// CORS — must run BEFORE dispatchAuth so OPTIONS preflight short-circuits
	// without hitting the auth layer (preflight never carries Authorization).
	router.Use(corsMW(splitTokens(cfg.Server.CORSOrigins)))

	humaConfig := huma.DefaultConfig("cost-api", "0.1.0")
	humaConfig.Info.Description = "Plate AI cost ledger and dashboard API. See ~/.claude/plans/plate-cost-dashboard-transient-cloud.md"
	api := humagin.New(router, humaConfig)

	authCfg := buildAuthConfig(cfg.Auth)
	jwtVal, err := newJWTValidator(authCfg)
	if err != nil {
		// Logged but not fatal — if auth is misconfigured at boot, the affected
		// routes will 401/403 on the first request, surfacing the problem with
		// a clearer signal than a silent crash loop.
		fmt.Printf("[cost-api] WARN: jwt validator init failed: %v\n", err)
	}
	s2sTokens := splitTokens(cfg.Auth.ServiceToServiceTokens)
	adminRole := cfg.Auth.AdminRole

	srv := &Server{
		cfg:          cfg,
		db:           db,
		router:       router,
		api:          api,
		pricing:      pricing.New(db),
		adminState:   adminstate.New(db),
		s2sTokens:    s2sTokens,
		metrics:      newCostAPIMetrics(),
		jwtVal:       jwtVal,
		mwS2SOnly:    s2sOnlyMW(s2sTokens),
		mwAdminOrS2S: adminOrS2SMW(s2sTokens, jwtVal, adminRole),
		mwAdminOnly:  adminOnlyMW(jwtVal, adminRole),
	}

	router.Use(srv.dispatchAuth)
	srv.registerRoutes()
	return srv
}

func (s *Server) Router() *gin.Engine {
	return s.router
}

// dispatchAuth selects the correct middleware per request path so we can keep
// a single Huma API (and so a single OpenAPI spec) while satisfying §12.3.
//
// /health bypasses auth entirely so K8s probes always work.
func (s *Server) dispatchAuth(c *gin.Context) {
	p := c.Request.URL.Path
	m := c.Request.Method

	if p == "/health" {
		c.Next()
		return
	}

	switch {
	case m == "POST" && p == "/api/v1/usage/events":
		s.mwS2SOnly(c)
	case strings.HasPrefix(p, "/api/v1/cost/"):
		s.mwAdminOrS2S(c)
	case strings.HasPrefix(p, "/api/v1/admin/"):
		s.mwAdminOnly(c)
	default:
		// Unknown path — let Gin's default 404 handler fire after the chain.
		c.Next()
	}
}

func (s *Server) registerRoutes() {
	huma.Register(s.api, huma.Operation{
		OperationID: "health",
		Method:      "GET",
		Path:        "/health",
		Summary:     "Health check",
		Tags:        []string{"Meta"},
	}, s.handleHealth)

	huma.Register(s.api, huma.Operation{
		OperationID: "post-usage-event",
		Method:      "POST",
		Path:        "/api/v1/usage/events",
		Summary:     "Record an AI usage event (service-to-service only)",
		Description: "Idempotent on event_id (plan §10.2). Browser-origin requests are explicitly denied (§12.3).",
		Tags:        []string{"Usage"},
	}, s.handlePostUsageEvent)

	// Cost reads (plan §12.2). Admin-or-S2S.
	huma.Register(s.api, huma.Operation{
		OperationID: "get-cost-summary",
		Method:      "GET",
		Path:        "/api/v1/cost/summary",
		Summary:     "Cost summary with payer split + missing-pricing count",
		Tags:        []string{"Cost"},
	}, s.handleCostSummary)

	huma.Register(s.api, huma.Operation{
		OperationID: "get-cost-by-component",
		Method:      "GET",
		Path:        "/api/v1/cost/by-component",
		Summary:     "Cost grouped by component",
		Tags:        []string{"Cost"},
	}, s.handleCostByComponent)

	huma.Register(s.api, huma.Operation{
		OperationID: "get-cost-by-model",
		Method:      "GET",
		Path:        "/api/v1/cost/by-model",
		Summary:     "Cost grouped by provider/model",
		Tags:        []string{"Cost"},
	}, s.handleCostByModel)

	huma.Register(s.api, huma.Operation{
		OperationID: "get-cost-by-project",
		Method:      "GET",
		Path:        "/api/v1/cost/by-project",
		Summary:     "Cost grouped by project_id (NULL = unattributed)",
		Tags:        []string{"Cost"},
	}, s.handleCostByProject)

	huma.Register(s.api, huma.Operation{
		OperationID: "get-cost-run",
		Method:      "GET",
		Path:        "/api/v1/cost/runs/{run_id}",
		Summary:     "Per-run cost drilldown",
		Tags:        []string{"Cost"},
	}, s.handleRunCost)

	// Admin endpoints (plan §17.3, §17.4). Admin-only.
	huma.Register(s.api, huma.Operation{
		OperationID: "get-backfill-status",
		Method:      "GET",
		Path:        "/api/v1/admin/backfill-status",
		Summary:     "Get historical_backfill_status",
		Description: "Drives the launch banner per plan §17.4.",
		Tags:        []string{"Admin"},
	}, s.handleGetBackfillStatus)

	huma.Register(s.api, huma.Operation{
		OperationID: "get-unpriced-events",
		Method:      "GET",
		Path:        "/api/v1/admin/unpriced-events",
		Summary:     "Events captured with usage but no pricing row matched",
		Tags:        []string{"Admin"},
	}, s.handleUnpricedEvents)

	huma.Register(s.api, huma.Operation{
		OperationID: "get-admin-metrics",
		Method:      "GET",
		Path:        "/api/v1/admin/metrics",
		Summary:     "Process-lifetime cost_api_* counters",
		Tags:        []string{"Admin"},
	}, s.handleAdminMetrics)

	huma.Register(s.api, huma.Operation{
		OperationID: "get-admin-reconciliation",
		Method:      "GET",
		Path:        "/api/v1/admin/reconciliation",
		Summary:     "Monthly reconciliation reports (plan §19)",
		Description: "Lists cost_reconciliation_reports rows for finance review. Filter by from_month / to_month (YYYY-MM) and variance_status.",
		Tags:        []string{"Admin"},
	}, s.handleAdminReconciliation)
}

// ─── Health ─────────────────────────────────────────────────────────────

type HealthOutput struct {
	Body struct {
		Status   string `json:"status"`
		Database string `json:"database"`
	}
}

func (s *Server) handleHealth(_ context.Context, _ *struct{}) (*HealthOutput, error) {
	out := &HealthOutput{}
	out.Body.Status = "healthy"
	if err := s.db.Ping(); err != nil {
		out.Body.Database = fmt.Sprintf("error: %v", err)
		return out, nil
	}
	out.Body.Database = "connected"
	return out, nil
}

// ─── Helpers ────────────────────────────────────────────────────────────

func splitTokens(csv string) []string {
	if csv == "" {
		return nil
	}
	parts := strings.Split(csv, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// buildAuthConfig maps our YAML-friendly auth config into plate-auth-common's
// auth.Config. The provider string is normalized to the supported set.
func buildAuthConfig(c config.AuthConfig) auth.Config {
	return auth.Config{
		Enabled:    c.Enabled,
		Provider:   auth.ProviderType(strings.ToLower(c.Provider)),
		JWKSURL:    c.JWKSURL,
		Issuer:     c.Issuer,
		Audience:   c.Audience,
		HMACSecret: c.HMACSecret,
		SkipVerify: c.SkipVerify,
	}
}
