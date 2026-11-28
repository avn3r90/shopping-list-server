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
	syncSvc *sync.Service
}

func NewSyncHandler(syncSvc *sync.Service) *SyncHandler {
	return &SyncHandler{syncSvc: syncSvc}
}

func (h *SyncHandler) GetSync(w http.ResponseWriter, r *http.Request) {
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

	delta, err := h.syncSvc.GetDelta(r.Context(), since, limit)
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
	if err := decodeJSONLoose(r, &req); err != nil {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid JSON request body.", nil)
		return
	}
	if req.Mutations == nil {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Field 'mutations' is required.", nil)
		return
	}
	if len(req.Mutations) > 1000 {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Batch size exceeds maximum of 1000 mutations.", nil)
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
