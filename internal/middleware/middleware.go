package middleware

import (
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/solveo/tyrelink/backend/internal/cache"
	"github.com/solveo/tyrelink/backend/internal/config"
	"github.com/solveo/tyrelink/backend/internal/database"
)

type contextKey string

const (
	actorContextKey contextKey = "tyrelink_admin_actor"
	SessionCookie              = "tyrelink_admin_session"
)

type Middleware struct {
	cfg          *config.Config
	db           *database.DB
	cache        cache.Cache
	trustedNets  []*net.IPNet
	limiter      *rateLimiter
	loginLimiter *rateLimiter
}

type rateLimiter struct {
	mu      sync.Mutex
	hits    map[string][]time.Time
	window  time.Duration
	maxHits int
	ops     int
}

func newRateLimiter(window time.Duration, maxHits int) *rateLimiter {
	return &rateLimiter{
		hits:    make(map[string][]time.Time),
		window:  window,
		maxHits: maxHits,
	}
}

func (rl *rateLimiter) allow(key string) bool {
	now := time.Now()
	rl.mu.Lock()
	defer rl.mu.Unlock()

	rl.ops++
	// Periodically evict empty/expired IP buckets to avoid unbounded growth
	if rl.ops%500 == 0 {
		for k, times := range rl.hits {
			active := false
			for _, t := range times {
				if now.Sub(t) < rl.window {
					active = true
					break
				}
			}
			if !active {
				delete(rl.hits, k)
			}
		}
	}

	recent := rl.hits[key][:0]
	for _, t := range rl.hits[key] {
		if now.Sub(t) < rl.window {
			recent = append(recent, t)
		}
	}
	if len(recent) >= rl.maxHits {
		rl.hits[key] = recent
		return false
	}
	rl.hits[key] = append(recent, now)
	return true
}

func New(cfg *config.Config, c cache.Cache, db *database.DB) *Middleware {
	var nets []*net.IPNet
	for _, raw := range cfg.TrustedProxies {
		if !strings.Contains(raw, "/") {
			if ip := net.ParseIP(raw); ip != nil {
				bits := 32
				if ip.To4() == nil {
					bits = 128
				}
				nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			}
			continue
		}
		if _, cidr, err := net.ParseCIDR(raw); err == nil {
			nets = append(nets, cidr)
		}
	}
	return &Middleware{
		cfg:          cfg,
		cache:        c,
		db:           db,
		trustedNets:  nets,
		limiter:      newRateLimiter(time.Minute, 180),
		loginLimiter: newRateLimiter(5*time.Minute, 12),
	}
}

func (m *Middleware) isTrustedProxy(ipStr string) bool {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return false
	}
	for _, cidr := range m.trustedNets {
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}

// clientIP resolves the peer IP safely: ignores X-Forwarded-For unless RemoteAddr is
// a trusted reverse proxy, and selects the rightmost untrusted hop to defeat spoofing.
func (m *Middleware) clientIP(r *http.Request) string {
	remoteHost, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || remoteHost == "" {
		remoteHost = r.RemoteAddr
	}
	if m.isTrustedProxy(remoteHost) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				hop := strings.TrimSpace(parts[i])
				if net.ParseIP(hop) != nil && !m.isTrustedProxy(hop) {
					return hop
				}
			}
			first := strings.TrimSpace(parts[0])
			if net.ParseIP(first) != nil {
				return first
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); net.ParseIP(xri) != nil && !m.isTrustedProxy(xri) {
			return xri
		}
	}
	return remoteHost
}

func (m *Middleware) allowRequest(ctx context.Context, scope, ip string, mem *rateLimiter) bool {
	if m.cache != nil {
		key := "tyrelink:rl:" + scope + ":" + ip
		if allowed, ok := m.cache.AllowRateLimit(ctx, key, mem.window, mem.maxHits); ok {
			return allowed
		}
	}
	return mem.allow(ip)
}

// ActorFromContext returns the authenticated admin role/actor for auditing
func ActorFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(actorContextKey).(string); ok && v != "" {
		return v
	}
	return "admin"
}

// CORS middleware supporting preflight and credentials
func (m *Middleware) CORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		w.Header().Add("Vary", "Origin")
		allowed := false
		for _, configured := range m.cfg.CorsAllowedOrigins {
			if origin != "" && strings.EqualFold(configured, origin) {
				allowed = true
				break
			}
		}
		if origin != "" && !allowed {
			JSONError(w, http.StatusForbidden, "origin not allowed")
			return
		}
		if allowed {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Accept, Content-Type, Authorization, X-Requested-With")
			w.Header().Set("Access-Control-Max-Age", "600")
		}
		write := r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions
		if write && !allowed && r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			JSONError(w, http.StatusForbidden, "cross-site write denied")
			return
		}
		if write && (r.Method == http.MethodPost || r.Method == http.MethodPut) && r.URL.Path != "/v1/admin/logout" {
			mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if mediaType != "application/json" {
				JSONError(w, http.StatusUnsupportedMediaType, "application/json required")
				return
			}
		}
		if write && origin == "" && r.Header.Get("Sec-Fetch-Site") != "same-origin" {
			if _, err := r.Cookie(SessionCookie); err == nil && r.Header.Get("Authorization") == "" {
				JSONError(w, http.StatusForbidden, "origin required for cookie-authenticated writes")
				return
			}
		}

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// SecurityHeaders sets hardening headers
func (m *Middleware) SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		next.ServeHTTP(w, r)
	})
}

// CacheHeaders sets stale-while-revalidate caching on public reads and strict no-store on admin/writes
func (m *Middleware) CacheHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if r.Method != http.MethodGet && r.Method != http.MethodHead || strings.HasPrefix(p, "/v1/admin") {
			w.Header().Set("Cache-Control", "no-store")
		} else if strings.HasPrefix(p, "/v1/uploads/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else if strings.HasPrefix(p, "/v1/products") || p == "/v1/campaigns" || p == "/v1/delivery-rates" || p == "/v1/home-sections" || p == "/v1/brands" || p == "/v1/categories" || p == "/v1/payment-methods" {
			w.Header().Set("Cache-Control", "public, max-age=30, stale-while-revalidate=120")
		}
		next.ServeHTTP(w, r)
	})
}

var gzipPool = sync.Pool{
	New: func() any {
		gw, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return gw
	},
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gw          *gzip.Writer
	wroteHeader bool
	skipGzip    bool
}

func (g *gzipResponseWriter) WriteHeader(status int) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	if status == http.StatusNoContent || status == http.StatusNotModified {
		g.skipGzip = true
		g.ResponseWriter.Header().Del("Content-Encoding")
	} else {
		g.ResponseWriter.Header().Del("Content-Length")
	}
	g.ResponseWriter.WriteHeader(status)
}

func (g *gzipResponseWriter) Write(b []byte) (int, error) {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	if g.skipGzip {
		return g.ResponseWriter.Write(b)
	}
	return g.gw.Write(b)
}

// Gzip transparently compresses JSON responses (~75-85% bandwidth reduction for slow links)
func (m *Middleware) Gzip(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Accept-Encoding")
		if r.Method == http.MethodHead || !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")

		gw := gzipPool.Get().(*gzip.Writer)
		gw.Reset(w)
		grw := &gzipResponseWriter{ResponseWriter: w, gw: gw}
		defer func() {
			if !grw.skipGzip && grw.wroteHeader {
				_ = gw.Close()
			}
			gw.Reset(io.Discard)
			gzipPool.Put(gw)
		}()
		next.ServeHTTP(grw, r)
	})
}

// RateLimit implements bounded sliding-window rate limiting (Redis-backed when online)
func (m *Middleware) RateLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !m.allowRequest(r.Context(), "global", m.clientIP(r), m.limiter) {
			w.Header().Set("Retry-After", "60")
			JSONError(w, http.StatusTooManyRequests, "rate limit exceeded, please retry in 60s")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// LoginRateLimit strictly limits admin authentication attempts against brute force
func (m *Middleware) LoginRateLimit(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !m.allowRequest(r.Context(), "login", m.clientIP(r), m.loginLimiter) {
			w.Header().Set("Retry-After", "300")
			JSONError(w, http.StatusTooManyRequests, "too many login attempts; please wait 5 minutes")
			return
		}
		next(w, r)
	}
}

// Logging logs each request method, path, and duration
func (m *Middleware) Logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		next.ServeHTTP(w, r)
		log.Printf("%s %s %s", r.Method, r.URL.Path, time.Since(started))
	})
}

const SessionLifetime = 12 * time.Hour

func (m *Middleware) sessionDigest(token string) string {
	mac := hmac.New(sha256.New, []byte(m.cfg.SessionSecret))
	mac.Write([]byte(token))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (m *Middleware) CreateAdminSession(ctx context.Context) (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(buf[:])
	return token, m.db.CreateSession(ctx, m.sessionDigest(token), time.Now().Add(SessionLifetime))
}

func (m *Middleware) RevokeAdminSession(r *http.Request) error {
	if token := extractAdminToken(r); token != "" {
		return m.db.RevokeSession(r.Context(), m.sessionDigest(token))
	}
	return nil
}

func (m *Middleware) SetSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	isSecure := strings.EqualFold(m.cfg.Env, "production") || r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookie,
		Value:    token,
		Path:     "/",
		MaxAge:   12 * 3600,
		HttpOnly: true,
		Secure:   isSecure,
		SameSite: http.SameSiteLaxMode,
	})
}

func (m *Middleware) ClearSessionCookie(w http.ResponseWriter, r *http.Request) {
	isSecure := strings.EqualFold(m.cfg.Env, "production") || r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isSecure,
		SameSite: http.SameSiteLaxMode,
	})
}

func extractAdminToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	if cookie, err := r.Cookie(SessionCookie); err == nil && cookie.Value != "" {
		return strings.TrimSpace(cookie.Value)
	}
	return ""
}

// RequireAdmin accepts a server-issued session from the browser cookie or an API client.
func (m *Middleware) RequireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := extractAdminToken(r)
		if len(token) != base64.RawURLEncoding.EncodedLen(32) {
			JSONError(w, http.StatusUnauthorized, "admin authorization required")
			return
		}
		active, err := m.db.ActiveSession(r.Context(), m.sessionDigest(token))
		if err != nil {
			JSONError(w, http.StatusServiceUnavailable, "session verification unavailable")
			return
		}
		if !active {
			JSONError(w, http.StatusUnauthorized, "admin session expired")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), actorContextKey, "admin")))
	}
}

// JSON helpers
func JSONWrite(w http.ResponseWriter, status int, v any) {
	if status >= 400 {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func JSONError(w http.ResponseWriter, status int, msg any) {
	JSONWrite(w, status, map[string]any{"error": msg})
}
