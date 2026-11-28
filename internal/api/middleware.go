package api

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	stdsync "sync"
	"time"

	"shoplist-server/internal/store"
)

type contextKey int

const (
	ctxRequestID contextKey = iota
	ctxAuth
)

type AuthContext struct {
	User   *store.User
	Device *store.Device
}

func RequestIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(ctxRequestID).(string); ok && v != "" {
		return v
	}
	return "req_unknown"
}

func AuthFromContext(ctx context.Context) (AuthContext, bool) {
	v, ok := ctx.Value(ctxAuth).(AuthContext)
	return v, ok
}

// SecurityHeadersMiddleware sets defensive headers on all API responses (no CORS).
func SecurityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

// RequestIDMiddleware attaches a unique request_id to every request context and X-Request-Id header.
func RequestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := newRequestID()
		w.Header().Set("X-Request-Id", reqID)
		ctx := context.WithValue(r.Context(), ctxRequestID, reqID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// LoggingMiddleware logs HTTP requests using path only (never query params, tokens, or auth headers).
func LoggingMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		logger.Info("http_request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", sw.status,
			"duration_ms", time.Since(start).Milliseconds(),
			"request_id", RequestIDFromContext(r.Context()),
		)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

// RequireAuth validates Bearer device_token in Authorization header and injects AuthContext.
func RequireAuth(st *store.Store, logger *slog.Logger, trusted *TrustedProxies, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if authHeader == "" || !strings.HasPrefix(authHeader, "Bearer ") {
			WriteError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Authentication failed.", nil)
			return
		}
		token := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
		if token == "" {
			WriteError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Authentication failed.", nil)
			return
		}

		user, device, err := st.AuthenticateDevice(r.Context(), token)
		if err != nil {
			ip := trusted.ClientIP(r)
			if logger != nil {
				logger.Warn("audit_auth_failed", "client_ip", ip, "path", r.URL.Path, "reason", err.Error(), "request_id", RequestIDFromContext(r.Context()))
			}
			switch {
			case errors.Is(err, store.ErrTokenRevoked):
				WriteError(w, r, http.StatusUnauthorized, "TOKEN_REVOKED", "Device token has been revoked.", nil)
			case errors.Is(err, store.ErrUserDisabled):
				WriteError(w, r, http.StatusForbidden, "USER_DISABLED", "User account is disabled.", nil)
			case errors.Is(err, store.ErrUnauthorized):
				WriteError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Authentication failed.", nil)
			default:
				WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Authentication failed.", nil)
			}
			return
		}

		if device.LastSeenAt == nil || time.Since(*device.LastSeenAt) > 30*time.Second {
			_ = st.TouchDeviceLastSeen(r.Context(), device.ID, time.Now())
		}

		ctx := context.WithValue(r.Context(), ctxAuth, AuthContext{User: user, Device: device})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// TrustedProxies parses CIDR/IP allowlist for X-Forwarded-For trust.
// Empty list ignores X-Forwarded-For and always returns RemoteAddr IP.
type TrustedProxies struct {
	prefixes []netip.Prefix
}

func ParseTrustedProxies(raw string) *TrustedProxies {
	tp := &TrustedProxies{}
	for _, part := range strings.Split(raw, ",") {
		s := strings.TrimSpace(part)
		if s == "" {
			continue
		}
		if pfx, err := netip.ParsePrefix(s); err == nil {
			tp.prefixes = append(tp.prefixes, pfx)
			continue
		}
		if addr, err := netip.ParseAddr(s); err == nil {
			bits := 32
			if addr.Is6() {
				bits = 128
			}
			tp.prefixes = append(tp.prefixes, netip.PrefixFrom(addr, bits))
		}
	}
	return tp
}

func (tp *TrustedProxies) isTrusted(addr netip.Addr) bool {
	if tp == nil || len(tp.prefixes) == 0 {
		return false
	}
	addr = addr.Unmap()
	for _, pfx := range tp.prefixes {
		if pfx.Contains(addr) {
			return true
		}
	}
	return false
}

// ClientIP extracts client IP from RemoteAddr, trusting X-Forwarded-For only if RemoteAddr is in TrustedProxies.
func (tp *TrustedProxies) ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peerAddr, parseErr := netip.ParseAddr(strings.TrimSpace(host))
	if parseErr == nil && tp.isTrusted(peerAddr) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			// Walk right-to-left skipping trusted proxies to find the first untrusted client IP.
			for i := len(parts) - 1; i >= 0; i-- {
				cand := strings.TrimSpace(parts[i])
				if addr, err := netip.ParseAddr(cand); err == nil {
					if !tp.isTrusted(addr) {
						return addr.Unmap().String()
					}
				}
			}
		}
	}
	if parseErr == nil {
		return peerAddr.Unmap().String()
	}
	return host
}

// RateLimiter implements a token-bucket rate limiter with optional failure lockout.
type RateLimiter struct {
	mu           stdsync.Mutex
	capacity     float64
	refillPerSec float64
	buckets      map[string]*tokenBucket
	failures     map[string]*failureState
	maxFailures  int
	lockoutDur   time.Duration
}

type tokenBucket struct {
	tokens   float64
	lastTime time.Time
}

type failureState struct {
	count        int
	windowStart  time.Time
	blockedUntil time.Time
}

// NewRateLimiter creates a token-bucket limiter allowing capacity burst and window refill.
func NewRateLimiter(maxReqs int, window time.Duration) *RateLimiter {
	if maxReqs < 1 {
		maxReqs = 1
	}
	if window <= 0 {
		window = time.Minute
	}
	return &RateLimiter{
		capacity:     float64(maxReqs),
		refillPerSec: float64(maxReqs) / window.Seconds(),
		buckets:      make(map[string]*tokenBucket),
		failures:     make(map[string]*failureState),
	}
}

// WithFailureLockout configures temporary lockout after repeated auth/invite failures.
func (rl *RateLimiter) WithFailureLockout(maxFailures int, lockout time.Duration) *RateLimiter {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.maxFailures = maxFailures
	rl.lockoutDur = lockout
	return rl
}

const maxLimiterEntries = 10000

func (rl *RateLimiter) pruneLocked(now time.Time) {
	if len(rl.buckets) > maxLimiterEntries {
		for k, b := range rl.buckets {
			if now.Sub(b.lastTime) > 15*time.Minute {
				delete(rl.buckets, k)
			}
		}
		if len(rl.buckets) > maxLimiterEntries {
			for k := range rl.buckets {
				delete(rl.buckets, k)
				if len(rl.buckets) <= maxLimiterEntries/2 {
					break
				}
			}
		}
	}
	if len(rl.failures) > maxLimiterEntries {
		for k, fs := range rl.failures {
			if now.After(fs.blockedUntil) && now.Sub(fs.windowStart) > rl.lockoutDur {
				delete(rl.failures, k)
			}
		}
	}
}

func (rl *RateLimiter) Allow(key string, now time.Time) (bool, time.Duration) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.pruneLocked(now)

	if fs, ok := rl.failures[key]; ok && now.Before(fs.blockedUntil) {
		return false, fs.blockedUntil.Sub(now)
	}

	b, ok := rl.buckets[key]
	if !ok {
		b = &tokenBucket{tokens: rl.capacity, lastTime: now}
		rl.buckets[key] = b
	} else {
		elapsed := now.Sub(b.lastTime).Seconds()
		if elapsed > 0 {
			b.tokens += elapsed * rl.refillPerSec
			if b.tokens > rl.capacity {
				b.tokens = rl.capacity
			}
			b.lastTime = now
		}
	}

	if b.tokens < 1.0 {
		needed := (1.0 - b.tokens) / rl.refillPerSec
		wait := time.Duration(needed * float64(time.Second))
		if wait < time.Second {
			wait = time.Second
		}
		return false, wait
	}
	b.tokens -= 1.0
	return true, 0
}

func (rl *RateLimiter) RecordFailure(key string, now time.Time) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if rl.maxFailures <= 0 {
		return
	}
	fs, ok := rl.failures[key]
	if !ok || now.Sub(fs.windowStart) > rl.lockoutDur {
		fs = &failureState{count: 0, windowStart: now}
		rl.failures[key] = fs
	}
	fs.count++
	if fs.count >= rl.maxFailures {
		fs.blockedUntil = now.Add(rl.lockoutDur)
	}
}

func (rl *RateLimiter) ResetFailures(key string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	delete(rl.failures, key)
}

func (rl *RateLimiter) Middleware(keyFunc func(*http.Request) string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := keyFunc(r)
		allowed, retryAfter := rl.Allow(key, time.Now())
		if !allowed {
			secs := int(retryAfter.Seconds())
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			WriteError(w, r, http.StatusTooManyRequests, "RATE_LIMITED", "Too many requests, please retry later.", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}
