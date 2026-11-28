package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"shoplist-server/internal/store"
	"shoplist-server/internal/sync"
)

type RouterDeps struct {
	Store           *store.Store
	SyncService     *sync.Service
	Logger          *slog.Logger
	TrustedProxies  *TrustedProxies
	RedeemLimiter   *RateLimiter
	TicketLimiter   *RateLimiter
	TokenLimiter    *RateLimiter
	RecipeLimiter   *RateLimiter
	WSHandler       func(w http.ResponseWriter, r *http.Request, userID, deviceID, clientIP string)
	RecipeImport    http.HandlerFunc
	ItemsFromRecipe http.HandlerFunc
}

// NewRouter constructs the hardened stdlib pattern-based HTTP router for /api/v1.
func NewRouter(deps RouterDeps) http.Handler {
	mux := http.NewServeMux()

	trusted := deps.TrustedProxies
	if trusted == nil {
		trusted = ParseTrustedProxies("")
	}
	redeemLimiter := deps.RedeemLimiter
	if redeemLimiter == nil {
		redeemLimiter = NewRateLimiter(5, time.Minute).WithFailureLockout(5, 5*time.Minute)
	}
	ticketLimiter := deps.TicketLimiter
	if ticketLimiter == nil {
		ticketLimiter = NewRateLimiter(20, time.Minute)
	}
	tokenLimiter := deps.TokenLimiter
	if tokenLimiter == nil {
		tokenLimiter = NewRateLimiter(120, time.Minute)
	}
	recipeLimiter := deps.RecipeLimiter
	if recipeLimiter == nil {
		recipeLimiter = NewRateLimiter(20, time.Hour)
	}

	authHandler := NewAuthHandler(deps.Store, deps.Logger, redeemLimiter, trusted)
	syncHandler := NewSyncHandler(deps.Store, deps.SyncService)

	tokenKey := func(r *http.Request) string {
		if auth, ok := AuthFromContext(r.Context()); ok {
			return "dev:" + auth.Device.ID
		}
		return "ip:" + trusted.ClientIP(r)
	}
	userKey := func(r *http.Request) string {
		if auth, ok := AuthFromContext(r.Context()); ok {
			return "usr:" + auth.User.ID
		}
		return "ip:" + trusted.ClientIP(r)
	}
	ipKey := func(r *http.Request) string {
		return trusted.ClientIP(r)
	}

	authed := func(h http.HandlerFunc) http.Handler {
		return RequireAuth(deps.Store, deps.Logger, trusted, tokenLimiter.Middleware(tokenKey, h))
	}

	// Public endpoints
	mux.HandleFunc("GET /api/v1/health", handleHealth)
	mux.Handle("POST /api/v1/auth/redeem", redeemLimiter.Middleware(ipKey, http.HandlerFunc(authHandler.RedeemInvite)))

	// Auth & devices
	mux.Handle("POST /api/v1/auth/logout", authed(authHandler.LogoutCurrentDevice))
	mux.Handle("POST /api/v1/ws-ticket", RequireAuth(deps.Store, deps.Logger, trusted, ticketLimiter.Middleware(tokenKey, http.HandlerFunc(authHandler.CreateWSTicket))))
	mux.Handle("POST /api/v1/invites", authed(authHandler.CreateInvite))
	mux.Handle("GET /api/v1/invites", authed(authHandler.ListInvites))
	mux.Handle("DELETE /api/v1/invites/{invite_id}", authed(authHandler.DeleteInvite))

	mux.Handle("GET /api/v1/me", authed(authHandler.Me))
	mux.Handle("GET /api/v1/devices", authed(authHandler.ListDevices))
	mux.Handle("PUT /api/v1/devices/current/fcm-token", authed(authHandler.PutFCMToken))
	mux.Handle("DELETE /api/v1/devices/current/fcm-token", authed(authHandler.DeleteFCMToken))
	mux.Handle("DELETE /api/v1/devices/{device_id}", authed(authHandler.RevokeDevice))

	// Offline-first sync & list membership
	mux.Handle("GET /api/v1/sync", authed(syncHandler.GetSync))
	mux.Handle("POST /api/v1/changes", authed(syncHandler.PostChanges))
	mux.Handle("POST /api/v1/lists/{id}/members", authed(syncHandler.AddListMember))
	mux.Handle("DELETE /api/v1/lists/{id}/members/{user_id}", authed(syncHandler.RemoveListMember))

	// WebSocket (authenticated via Authorization header or single-use X-WS-Ticket header, never query string)
	if deps.WSHandler != nil {
		mux.Handle("GET /api/v1/ws", ticketLimiter.Middleware(ipKey, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("token") != "" || r.URL.Query().Get("ticket") != "" {
				WriteError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Credentials in query string are forbidden.", nil)
				return
			}
			var user *store.User
			var device *store.Device
			var err error

			if ticket := strings.TrimSpace(r.Header.Get("X-WS-Ticket")); ticket != "" {
				user, device, err = deps.Store.RedeemWSTicket(r.Context(), ticket, time.Now())
			} else if authHeader := r.Header.Get("Authorization"); strings.HasPrefix(authHeader, "Bearer ") {
				tok := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
				if tok == "" {
					WriteError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Authentication failed.", nil)
					return
				}
				user, device, err = deps.Store.AuthenticateDevice(r.Context(), tok)
			} else {
				WriteError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Authentication failed.", nil)
				return
			}

			if err != nil {
				if deps.Logger != nil {
					deps.Logger.Warn("audit_auth_failed", "client_ip", trusted.ClientIP(r), "path", r.URL.Path, "reason", err.Error(), "request_id", RequestIDFromContext(r.Context()))
				}
				switch {
				case errors.Is(err, store.ErrTokenRevoked):
					WriteError(w, r, http.StatusUnauthorized, "TOKEN_REVOKED", "Device token has been revoked.", nil)
				case errors.Is(err, store.ErrUserDisabled):
					WriteError(w, r, http.StatusForbidden, "USER_DISABLED", "User account is disabled.", nil)
				default:
					WriteError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Authentication failed.", nil)
				}
				return
			}
			if device.LastSeenAt == nil || time.Since(*device.LastSeenAt) > 30*time.Second {
				_ = deps.Store.TouchDeviceLastSeen(r.Context(), device.ID, time.Now())
			}
			deps.WSHandler(w, r, user.ID, device.ID, trusted.ClientIP(r))
		})))
	}

	// Recipe import (per-user 20/hour limit) & adding items
	if deps.RecipeImport != nil {
		mux.Handle("POST /api/v1/recipes/import", RequireAuth(deps.Store, deps.Logger, trusted, recipeLimiter.Middleware(userKey, deps.RecipeImport)))
	}
	if deps.ItemsFromRecipe != nil {
		mux.Handle("POST /api/v1/lists/{id}/items:from-recipe", authed(deps.ItemsFromRecipe))
	}

	var handler http.Handler = mux
	if deps.Logger != nil {
		handler = LoggingMiddleware(deps.Logger, handler)
	}
	handler = SecurityHeadersMiddleware(handler)
	handler = RequestIDMiddleware(handler)
	return handler
}
