package proxy

import (
	"crypto/rand"
	"crypto/subtle"
	"github.com/mariobgsp/routre/internal/config"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

func (h *Handlers) authHeaderName() string {
	if n := h.Cfg.Get().Auth.Header; n != "" {
		return n
	}
	return "X-Routre-Key"
}
func (h *Handlers) authorized(r *http.Request, processToken string) bool {
	cfg := h.Cfg.Get()
	if cfg.Auth.SecretEnv == "" {
		return true
	}
	secret, ok := h.Keys.Get(cfg.Auth.SecretEnv)
	if !ok || secret == "" {
		return false
	}
	presented := r.Header.Get(h.authHeaderName())
	if presented == "" {
		presented = bearerKey(r)
	}
	return presented != "" && (secureEqual(presented, secret) || processToken != "" && secureEqual(presented, processToken))
}
func secureEqual(a, b string) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
func (h *Handlers) authMiddleware(processToken string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if h.Cfg.Get().Auth.SecretEnv == "" || p == "/healthz" || p == "/metrics" || p == "/ui" || strings.HasPrefix(p, "/ui/") {
			next.ServeHTTP(w, r)
			return
		}
		if h.authorized(r, processToken) {
			next.ServeHTTP(w, r)
			return
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": map[string]any{"message": "invalid or missing gateway key", "type": "invalid_api_key"},
		})
	})
}
func (h *Handlers) providerKey(envName string) (string, bool) {
	if h != nil && h.Keys != nil {
		if v, _ := h.Keys.Get(envName); v != "" {
			return v, false
		}
	}
	v := os.Getenv(envName)
	return v, v == ""
}

var opencodeSessionID = sync.OnceValue(rand.Text)

func bearerKey(r *http.Request) string {
	if a := r.Header.Get("Authorization"); strings.HasPrefix(a, "Bearer ") {
		return strings.TrimPrefix(a, "Bearer ")
	}
	return ""
}
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
func parseRetryAfter(s string) time.Duration {
	if secs, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(strings.TrimSpace(s)); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}
func (h *Handlers) refreshCredentials(apiKeyEnv string) bool {
	_, changed := h.Keys.Refresh(config.EnvFilePath(h.Cfg.Path()), apiKeyEnv)
	return changed
}
