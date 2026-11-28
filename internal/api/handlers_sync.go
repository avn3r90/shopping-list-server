package api

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"shoplist-server/internal/store"
	"shoplist-server/internal/sync"
)

type SyncHandler struct {
	store   *store.Store
	syncSvc *sync.Service
}

func NewSyncHandler(st *store.Store, syncSvc *sync.Service) *SyncHandler {
	return &SyncHandler{store: st, syncSvc: syncSvc}
}

func (h *SyncHandler) GetSync(w http.ResponseWriter, r *http.Request) {
	auth, _ := AuthFromContext(r.Context())

	sinceStr := r.URL.Query().Get("since")
	if sinceStr == "" {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Query parameter 'since' is required.", nil)
		return
	}
	since, err := strconv.ParseInt(sinceStr, 10, 64)
	if err != nil || since < 0 {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Query parameter 'since' must be a non-negative integer.", nil)
		return
	}

	limit := 500
	if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
		parsedLimit, err := strconv.Atoi(limitStr)
		if err != nil || parsedLimit < 1 || parsedLimit > 2000 {
			WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Query parameter 'limit' must be between 1 and 2000.", nil)
			return
		}
		limit = parsedLimit
	}

	delta, err := h.syncSvc.GetDelta(r.Context(), auth.User.ID, since, limit)
	if errors.Is(err, store.ErrSyncResetRequired) {
		WriteError(w, r, http.StatusGone, "SYNC_RESET_REQUIRED", "Requested 'since' version is older than server history; perform a full sync from since=0.", nil)
		return
	}
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to read sync delta.", nil)
		return
	}

	WriteJSON(w, http.StatusOK, delta)
}

type postChangesRequest struct {
	Mutations []store.MutationInput `json:"mutations"`
}

func (h *SyncHandler) PostChanges(w http.ResponseWriter, r *http.Request) {
	auth, _ := AuthFromContext(r.Context())

	var req postChangesRequest
	if err := decodeStrictJSON(w, r, &req, ChangesMaxBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}
	if req.Mutations == nil {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Field 'mutations' is required.", nil)
		return
	}
	if len(req.Mutations) > store.MaxMutationsBatch {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Batch size exceeds maximum allowed mutations.", nil)
		return
	}

	out, err := h.syncSvc.ApplyChanges(r.Context(), auth.User.ID, auth.Device.ID, req.Mutations)
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to apply mutations.", nil)
		return
	}

	WriteJSON(w, http.StatusOK, map[string]any{
		"current_version": out.CurrentVersion,
		"server_time":     store.FormatTime(time.Now()),
		"results":         out.Results,
	})
}

type addListMemberRequest struct {
	UserID string `json:"user_id"`
}

func (h *SyncHandler) AddListMember(w http.ResponseWriter, r *http.Request) {
	auth, _ := AuthFromContext(r.Context())
	listID := r.PathValue("id")
	if !store.IsValidUUID(listID) {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "List id must be a valid UUID.", nil)
		return
	}
	var req addListMemberRequest
	if err := decodeStrictJSON(w, r, &req, DefaultMaxBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}
	if !store.IsValidUUID(req.UserID) {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "user_id must be a valid UUID.", nil)
		return
	}
	err := h.store.AddListMember(r.Context(), listID, auth.User.ID, req.UserID, false, time.Now())
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			WriteError(w, r, http.StatusNotFound, "NOT_FOUND", "Resource not found.", nil)
		case errors.Is(err, store.ErrForbidden):
			WriteError(w, r, http.StatusForbidden, "FORBIDDEN", "Access denied.", nil)
		case errors.Is(err, store.ErrUserDisabled):
			WriteError(w, r, http.StatusForbidden, "USER_DISABLED", "Target user is disabled.", nil)
		default:
			WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to add list member.", nil)
		}
		return
	}
	WriteJSON(w, http.StatusCreated, map[string]any{"list_id": listID, "user_id": req.UserID})
}

func (h *SyncHandler) RemoveListMember(w http.ResponseWriter, r *http.Request) {
	auth, _ := AuthFromContext(r.Context())
	listID := r.PathValue("id")
	targetUserID := r.PathValue("user_id")
	if !store.IsValidUUID(listID) || !store.IsValidUUID(targetUserID) {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "list id and user_id must be valid UUIDs.", nil)
		return
	}
	err := h.store.RemoveListMember(r.Context(), listID, auth.User.ID, targetUserID)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			WriteError(w, r, http.StatusNotFound, "NOT_FOUND", "Resource not found.", nil)
		case errors.Is(err, store.ErrForbidden):
			WriteError(w, r, http.StatusForbidden, "FORBIDDEN", "Access denied.", nil)
		default:
			WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to remove list member.", nil)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
