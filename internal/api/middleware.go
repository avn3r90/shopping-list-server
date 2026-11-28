package api

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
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

// RequestIDMiddleware attaches a unique request_id to every request context and X-Request-Id header.
func RequestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := newRequestID()
		w.Header().Set("X-Request-Id", reqID)
		ctx := context.WithValue(r.Context(), ctxRequestID, reqID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// LoggingMiddleware logs HTTP requests (excluding raw secrets).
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

// RequireAuth validates the Bearer device_token and injects AuthContext.
func RequireAuth(st *store.Store, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if authHeader == "" || !strings.HasPrefix(authHeader, "Bearer ") {
			WriteError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Missing or invalid Authorization header.", nil)
			return
		}
		token := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
		if token == "" {
			WriteError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Missing Bearer token.", nil)
			return
		}

		user, device, err := st.AuthenticateDevice(r.Context(), token)
		if err != nil {
			switch {
			case errors.Is(err, store.ErrTokenRevoked):
				WriteError(w, r, http.StatusUnauthorized, "TOKEN_REVOKED", "Device token has been revoked.", nil)
			case errors.Is(err, store.ErrUserDisabled):
				WriteError(w, r, http.StatusForbidden, "USER_DISABLED", "User account is disabled.", nil)
			case errors.Is(err, store.ErrUnauthorized):
				WriteError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Invalid device token.", nil)
			default:
				WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Authentication failed.", nil)
			}
			return
		}

		// Update last_seen_at if stale by > 30s to keep writes light.
		if device.LastSeenAt == nil || time.Since(*device.LastSeenAt) > 30*time.Second {
			_ = st.TouchDeviceLastSeen(r.Context(), device.ID, time.Now())
		}

		ctx := context.WithValue(r.Context(), ctxAuth, AuthContext{User: user, Device: device})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// RateLimiter implements a simple per-key sliding window rate limiter.
type RateLimiter struct {
	mu      stdsync.Mutex
	window  time.Duration
	maxReqs int
	hits    map[string][]time.Time
}

func NewRateLimiter(maxReqs int, window time.Duration) *RateLimiter {
	return &RateLimiter{
		window:  window,
		maxReqs: maxReqs,
		hits:    make(map[string][]time.Time),
	}
}

func (rl *RateLimiter) Allow(key string, now time.Time) (bool, time.Duration) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	cutoff := now.Add(-rl.window)
	prev := rl.hits[key]
	kept := prev[:0]
	for _, t := range prev {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= rl.maxReqs {
		rl.hits[key] = kept
		retryAfter := kept[0].Add(rl.window).Sub(now)
		if retryAfter < time.Second {
			retryAfter = time.Second
		}
		return false, retryAfter
	}
	kept = append(kept, now)
	rl.hits[key] = kept
	return true, 0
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

func ClientIPKey(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		if p := strings.TrimSpace(parts[0]); p != "" {
			return p
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}
