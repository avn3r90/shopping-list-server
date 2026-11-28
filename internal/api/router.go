package api

import (
	"log/slog"
	"net/http"
	"time"

	"shoplist-server/internal/store"
	"shoplist-server/internal/sync"
)

type RouterDeps struct {
	Store           *store.Store
	SyncService     *sync.Service
	Logger          *slog.Logger
	RedeemLimiter   *RateLimiter
	RecipeLimiter   *RateLimiter
	WSHandler       http.HandlerFunc
	RecipeImport    http.HandlerFunc
	ItemsFromRecipe http.HandlerFunc
}

// NewRouter constructs the stdlib pattern-based HTTP router for /api/v1.
func NewRouter(deps RouterDeps) http.Handler {
	mux := http.NewServeMux()

	authHandler := NewAuthHandler(deps.Store)
	syncHandler := NewSyncHandler(deps.SyncService)

	redeemLimiter := deps.RedeemLimiter
	if redeemLimiter == nil {
		redeemLimiter = NewRateLimiter(15, time.Minute)
	}

	authed := func(h http.HandlerFunc) http.Handler {
		return RequireAuth(deps.Store, h)
	}

	// Public endpoints
	mux.HandleFunc("GET /api/v1/health", handleHealth)
	mux.Handle("POST /api/v1/auth/redeem", redeemLimiter.Middleware(ClientIPKey, http.HandlerFunc(authHandler.RedeemInvite)))

	// Invites, account & devices
	mux.Handle("POST /api/v1/invites", authed(authHandler.CreateInvite))
	mux.Handle("GET /api/v1/invites", authed(authHandler.ListInvites))
	mux.Handle("DELETE /api/v1/invites/{invite_id}", authed(authHandler.DeleteInvite))

	mux.Handle("GET /api/v1/me", authed(authHandler.Me))
	mux.Handle("GET /api/v1/devices", authed(authHandler.ListDevices))
	mux.Handle("PUT /api/v1/devices/current/fcm-token", authed(authHandler.PutFCMToken))
	mux.Handle("DELETE /api/v1/devices/current/fcm-token", authed(authHandler.DeleteFCMToken))
	mux.Handle("DELETE /api/v1/devices/{device_id}", authed(authHandler.RevokeDevice))

	// Offline-first sync
	mux.Handle("GET /api/v1/sync", authed(syncHandler.GetSync))
	mux.Handle("POST /api/v1/changes", authed(syncHandler.PostChanges))

	// Optional handlers wired in later stages
	if deps.WSHandler != nil {
		mux.Handle("GET /api/v1/ws", authed(deps.WSHandler))
	}
	if deps.RecipeImport != nil {
		recipeLimiter := deps.RecipeLimiter
		if recipeLimiter == nil {
			recipeLimiter = NewRateLimiter(30, time.Minute)
		}
		mux.Handle("POST /api/v1/recipes/import", authed(func(w http.ResponseWriter, r *http.Request) {
			recipeLimiter.Middleware(func(req *http.Request) string {
				if auth, ok := AuthFromContext(req.Context()); ok {
					return auth.Device.ID
				}
				return ClientIPKey(req)
			}, deps.RecipeImport).ServeHTTP(w, r)
		}))
	}
	if deps.ItemsFromRecipe != nil {
		mux.Handle("POST /api/v1/lists/{id}/items:from-recipe", authed(deps.ItemsFromRecipe))
	}

	var handler http.Handler = mux
	if deps.Logger != nil {
		handler = LoggingMiddleware(deps.Logger, handler)
	}
	handler = RequestIDMiddleware(handler)
	return handler
}
