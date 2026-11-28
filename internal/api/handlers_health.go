package api

import (
	"net/http"
	"time"

	"shoplist-server/internal/store"
)

func handleHealth(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusOK, map[string]any{
		"status":      "ok",
		"api_version": "v1",
		"server_time": store.FormatTime(time.Now()),
	})
}
