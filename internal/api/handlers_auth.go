package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"shoplist-server/internal/store"
)

type AuthHandler struct {
	store         *store.Store
	logger        *slog.Logger
	redeemLimiter *RateLimiter
	trusted       *TrustedProxies
}

func NewAuthHandler(st *store.Store, logger *slog.Logger, redeemLimiter *RateLimiter, trusted *TrustedProxies) *AuthHandler {
	return &AuthHandler{
		store:         st,
		logger:        logger,
		redeemLimiter: redeemLimiter,
		trusted:       trusted,
	}
}

type createInviteRequest struct {
	InviteType   string  `json:"invite_type"`
	TargetUserID *string `json:"target_user_id"`
	Role         string  `json:"role"`
	TTLSeconds   int64   `json:"ttl_seconds"`
}

func (h *AuthHandler) CreateInvite(w http.ResponseWriter, r *http.Request) {
	auth, _ := AuthFromContext(r.Context())

	var req createInviteRequest
	if err := decodeStrictJSON(w, r, &req, DefaultMaxBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}

	if req.InviteType != "new_user" && req.InviteType != "link_device" {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "invite_type must be 'new_user' or 'link_device'.", nil)
		return
	}

	ttlSecs := req.TTLSeconds
	if ttlSecs == 0 {
		ttlSecs = 86400
	}
	if ttlSecs < 60 || ttlSecs > 30*86400 {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "ttl_seconds must be between 60 and 2592000.", nil)
		return
	}

	var targetUserID *string
	role := req.Role
	if req.InviteType == "new_user" {
		if role == "" {
			role = "member"
		}
		if role != "member" && role != "admin" {
			WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "role must be 'member' or 'admin'.", nil)
			return
		}
		if role == "admin" && auth.User.Role != "admin" {
			WriteError(w, r, http.StatusForbidden, "FORBIDDEN", "Only admins can create admin invites.", nil)
			return
		}
	} else {
		targetID := auth.User.ID
		if req.TargetUserID != nil && *req.TargetUserID != "" {
			if !store.IsValidUUID(*req.TargetUserID) {
				WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "target_user_id must be a valid UUID.", nil)
				return
			}
			targetID = *req.TargetUserID
		}
		if targetID != auth.User.ID {
			WriteError(w, r, http.StatusForbidden, "FORBIDDEN", "Cannot create device link invite for another user.", nil)
			return
		}
		targetUserID = &targetID
		role = auth.User.Role
	}

	inv, rawToken, err := h.store.CreateInvite(r.Context(), store.CreateInviteInput{
		InviteType:   req.InviteType,
		TargetUserID: targetUserID,
		Role:         role,
		CreatedBy:    auth.User.ID,
		TTL:          time.Duration(ttlSecs) * time.Second,
	}, time.Now())
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create invite.", nil)
		return
	}

	if h.logger != nil {
		h.logger.Info("audit_invite_created",
			"invite_id", inv.ID,
			"invite_type", inv.InviteType,
			"role", inv.Role,
			"created_by", auth.User.ID,
			"request_id", RequestIDFromContext(r.Context()),
		)
	}

	invitePayload := map[string]any{
		"id":          inv.ID,
		"invite_type": inv.InviteType,
		"role":        inv.Role,
		"expires_at":  store.FormatTime(inv.ExpiresAt),
	}
	if inv.TargetUserID != nil {
		invitePayload["target_user_id"] = *inv.TargetUserID
	}

	WriteJSON(w, http.StatusCreated, map[string]any{
		"invite":       invitePayload,
		"invite_token": rawToken,
		"invite_uri":   "shoplist://invite?token=" + rawToken,
	})
}

func (h *AuthHandler) ListInvites(w http.ResponseWriter, r *http.Request) {
	auth, _ := AuthFromContext(r.Context())
	invites, err := h.store.ListActiveInvites(r.Context(), auth.User.ID, false, time.Now())
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to list invites.", nil)
		return
	}

	out := make([]map[string]any, 0, len(invites))
	for _, inv := range invites {
		out = append(out, map[string]any{
			"id":             inv.ID,
			"invite_type":    inv.InviteType,
			"target_user_id": inv.TargetUserID,
			"role":           inv.Role,
			"token_preview":  inv.TokenPreview,
			"created_by":     inv.CreatedBy,
			"expires_at":     store.FormatTime(inv.ExpiresAt),
		})
	}
	WriteJSON(w, http.StatusOK, map[string]any{"invites": out})
}

func (h *AuthHandler) DeleteInvite(w http.ResponseWriter, r *http.Request) {
	auth, _ := AuthFromContext(r.Context())
	inviteID := r.PathValue("invite_id")
	if !store.IsValidUUID(inviteID) {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "invite_id must be a valid UUID.", nil)
		return
	}

	err := h.store.DeleteInvite(r.Context(), inviteID, auth.User.ID, false)
	if errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, http.StatusNotFound, "NOT_FOUND", "Resource not found.", nil)
		return
	}
	if errors.Is(err, store.ErrForbidden) {
		WriteError(w, r, http.StatusForbidden, "FORBIDDEN", "Access denied.", nil)
		return
	}
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to delete invite.", nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type redeemInviteRequest struct {
	InviteToken string  `json:"invite_token"`
	DisplayName string  `json:"display_name"`
	DeviceName  string  `json:"device_name"`
	Platform    string  `json:"platform"`
	FCMToken    *string `json:"fcm_token"`
}

func (h *AuthHandler) RedeemInvite(w http.ResponseWriter, r *http.Request) {
	var req redeemInviteRequest
	if err := decodeStrictJSON(w, r, &req, DefaultMaxBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}

	req.InviteToken = strings.TrimSpace(req.InviteToken)
	req.DeviceName = strings.TrimSpace(req.DeviceName)
	req.Platform = strings.TrimSpace(req.Platform)
	if req.Platform == "" {
		req.Platform = "android"
	}

	if req.InviteToken == "" || len(req.InviteToken) > 256 {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "invite_token is required.", nil)
		return
	}
	if n := len([]rune(req.DeviceName)); n < 1 || n > 64 {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "device_name must be 1..64 characters.", nil)
		return
	}
	if len([]rune(req.Platform)) > 32 {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "platform is too long.", nil)
		return
	}
	if req.FCMToken != nil && len(*req.FCMToken) > 4096 {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "fcm_token is too long.", nil)
		return
	}

	ip := ""
	if h.trusted != nil {
		ip = h.trusted.ClientIP(r)
	}

	res, err := h.store.RedeemInvite(r.Context(), store.RedeemInviteInput{
		InviteToken: req.InviteToken,
		DisplayName: req.DisplayName,
		DeviceName:  req.DeviceName,
		Platform:    req.Platform,
		FCMToken:    req.FCMToken,
	}, time.Now())
	if err != nil {
		if errors.Is(err, store.ErrInvalidInviteToken) || errors.Is(err, store.ErrUserDisabled) {
			if h.redeemLimiter != nil && ip != "" {
				h.redeemLimiter.RecordFailure(ip, time.Now())
			}
			if h.logger != nil {
				h.logger.Warn("audit_auth_failed", "client_ip", ip, "path", r.URL.Path, "reason", "invalid_invite_token", "request_id", RequestIDFromContext(r.Context()))
			}
			// Uniform message prevents account/invite enumeration
			WriteError(w, r, http.StatusUnauthorized, "INVALID_INVITE_TOKEN", "Invite token is invalid or expired.", nil)
			return
		}
		if errors.Is(err, store.ErrValidation) {
			WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", err.Error(), nil)
			return
		}
		WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to redeem invite.", nil)
		return
	}

	if h.redeemLimiter != nil && ip != "" {
		h.redeemLimiter.ResetFailures(ip)
	}
	if h.logger != nil {
		h.logger.Info("audit_device_registered",
			"user_id", res.User.ID,
			"device_id", res.Device.ID,
			"platform", res.Device.Platform,
			"request_id", RequestIDFromContext(r.Context()),
		)
	}

	WriteJSON(w, http.StatusCreated, map[string]any{
		"user": map[string]any{
			"id":           res.User.ID,
			"display_name": res.User.DisplayName,
			"role":         res.User.Role,
		},
		"device": map[string]any{
			"id":       res.Device.ID,
			"name":     res.Device.Name,
			"platform": res.Device.Platform,
		},
		"device_token": res.DeviceToken,
	})
}

// LogoutCurrentDevice revokes the token of the calling device.
func (h *AuthHandler) LogoutCurrentDevice(w http.ResponseWriter, r *http.Request) {
	auth, _ := AuthFromContext(r.Context())
	if err := h.store.RevokeDevice(r.Context(), auth.User.ID, false, auth.Device.ID, time.Now()); err != nil {
		WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to log out device.", nil)
		return
	}
	if h.logger != nil {
		h.logger.Info("audit_device_revoked",
			"device_id", auth.Device.ID,
			"user_id", auth.User.ID,
			"by", "self_logout",
			"request_id", RequestIDFromContext(r.Context()),
		)
	}
	w.WriteHeader(http.StatusNoContent)
}

// CreateWSTicket issues a short-lived single-use ticket for WebSocket authentication.
func (h *AuthHandler) CreateWSTicket(w http.ResponseWriter, r *http.Request) {
	auth, _ := AuthFromContext(r.Context())
	ticket, expiresAt, err := h.store.CreateWSTicket(r.Context(), auth.User.ID, auth.Device.ID, 30*time.Second, time.Now())
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create WebSocket ticket.", nil)
		return
	}
	WriteJSON(w, http.StatusCreated, map[string]any{
		"ticket":     ticket,
		"expires_at": store.FormatTime(expiresAt),
	})
}

func (h *AuthHandler) Me(w http.ResponseWriter, r *http.Request) {
	auth, _ := AuthFromContext(r.Context())
	members, err := h.store.ListMembersForUser(r.Context(), auth.User.ID, true)
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load members.", nil)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"user": map[string]any{
			"id":           auth.User.ID,
			"display_name": auth.User.DisplayName,
			"role":         auth.User.Role,
		},
		"device": map[string]any{
			"id":            auth.Device.ID,
			"name":          auth.Device.Name,
			"platform":      auth.Device.Platform,
			"has_fcm_token": auth.Device.FCMToken != nil && *auth.Device.FCMToken != "",
		},
		"members": members,
	})
}

func (h *AuthHandler) ListDevices(w http.ResponseWriter, r *http.Request) {
	auth, _ := AuthFromContext(r.Context())
	devices, err := h.store.ListDevices(r.Context(), auth.User.ID)
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to list devices.", nil)
		return
	}
	out := make([]map[string]any, 0, len(devices))
	for _, d := range devices {
		var lastSeen any
		if d.LastSeenAt != nil {
			lastSeen = store.FormatTime(*d.LastSeenAt)
		}
		out = append(out, map[string]any{
			"id":            d.ID,
			"user_id":       d.UserID,
			"name":          d.Name,
			"platform":      d.Platform,
			"has_fcm_token": d.FCMToken != nil && *d.FCMToken != "",
			"last_seen_at":  lastSeen,
			"current":       d.ID == auth.Device.ID,
		})
	}
	WriteJSON(w, http.StatusOK, map[string]any{"devices": out})
}

type setFCMTokenRequest struct {
	FCMToken string `json:"fcm_token"`
}

func (h *AuthHandler) PutFCMToken(w http.ResponseWriter, r *http.Request) {
	auth, _ := AuthFromContext(r.Context())
	var req setFCMTokenRequest
	if err := decodeStrictJSON(w, r, &req, DefaultMaxBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}
	req.FCMToken = strings.TrimSpace(req.FCMToken)
	if req.FCMToken == "" || len(req.FCMToken) > 4096 {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "fcm_token must be a non-empty string up to 4096 chars.", nil)
		return
	}
	if err := h.store.SetFCMToken(r.Context(), auth.Device.ID, req.FCMToken); err != nil {
		WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to save FCM token.", nil)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"device_id":      auth.Device.ID,
		"fcm_registered": true,
		"updated_at":     store.FormatTime(time.Now()),
	})
}

func (h *AuthHandler) DeleteFCMToken(w http.ResponseWriter, r *http.Request) {
	auth, _ := AuthFromContext(r.Context())
	if err := h.store.ClearFCMToken(r.Context(), auth.Device.ID); err != nil {
		WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to clear FCM token.", nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *AuthHandler) RevokeDevice(w http.ResponseWriter, r *http.Request) {
	auth, _ := AuthFromContext(r.Context())
	deviceID := r.PathValue("device_id")
	if !store.IsValidUUID(deviceID) {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "device_id must be a valid UUID.", nil)
		return
	}
	err := h.store.RevokeDevice(r.Context(), auth.User.ID, false, deviceID, time.Now())
	if errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, http.StatusNotFound, "NOT_FOUND", "Resource not found.", nil)
		return
	}
	if errors.Is(err, store.ErrForbidden) {
		WriteError(w, r, http.StatusForbidden, "FORBIDDEN", "Access denied.", nil)
		return
	}
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to revoke device.", nil)
		return
	}
	if h.logger != nil {
		h.logger.Info("audit_device_revoked",
			"device_id", deviceID,
			"user_id", auth.User.ID,
			"by", "user_action",
			"request_id", RequestIDFromContext(r.Context()),
		)
	}
	w.WriteHeader(http.StatusNoContent)
}
