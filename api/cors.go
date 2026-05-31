package api

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// corsMW returns a Gin middleware that handles browser CORS for the
// dashboard. Must run BEFORE dispatchAuth so OPTIONS preflight isn't
// rejected by the auth layer (preflight requests never carry the
// Authorization header).
//
// Behavior:
//
//   - OPTIONS request → short-circuit with 204 + Access-Control-* headers.
//     dispatchAuth never sees it.
//   - Other methods  → add Access-Control-Allow-Origin (echoing the request's
//     Origin when it matches the allowlist) + Vary: Origin, then c.Next().
//
// The wildcard "*" entry in allowedOrigins disables origin matching and
// echoes any Origin back. Useful for local dev. Don't ship "*" in prod.
//
// allowedOrigins can be comma-separated env (parsed by the caller). Falls
// back to a localhost dev allowlist when empty so cost-api works out of
// the box for `make dev`.
func corsMW(allowedOrigins []string) gin.HandlerFunc {
	originSet, allowAll := buildOriginSet(allowedOrigins)
	return func(c *gin.Context) {
		origin := c.GetHeader("Origin")
		if origin != "" && (allowAll || originSet[origin]) {
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Vary", "Origin")
			c.Header("Access-Control-Allow-Credentials", "true")
			c.Header("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			c.Header("Access-Control-Allow-Headers", "Origin, Content-Type, Authorization")
			c.Header("Access-Control-Max-Age", "3600")
		}
		if c.Request.Method == http.MethodOptions {
			// Always short-circuit OPTIONS even when origin isn't allowed —
			// it lets the browser surface a clean CORS-blocked message
			// rather than an opaque 401 from dispatchAuth.
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

// buildOriginSet converts the configured list into a fast-lookup map.
// Returns (set, allowAll). If the list contains "*", allowAll is true and
// the set is empty.
func buildOriginSet(origins []string) (map[string]bool, bool) {
	if len(origins) == 0 {
		// Sensible local-dev default — every shell port the umbrella's
		// `make dev` brings up. Production deployments should set
		// COST_API_CORS_ORIGINS explicitly to the dashboard's real URL.
		origins = defaultLocalhostOrigins()
	}
	set := map[string]bool{}
	for _, o := range origins {
		o = strings.TrimSpace(o)
		if o == "" {
			continue
		}
		if o == "*" {
			return nil, true
		}
		set[o] = true
	}
	return set, false
}

func defaultLocalhostOrigins() []string {
	out := make([]string, 0, 10)
	for p := 3000; p <= 3009; p++ {
		out = append(out, "http://localhost:"+itoa(p))
		out = append(out, "http://127.0.0.1:"+itoa(p))
	}
	return out
}

// tiny stdlib-free int-to-string for the dev defaults above so the
// helper stays self-contained.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [6]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
