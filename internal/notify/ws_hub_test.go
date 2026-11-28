package notify_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"shoplist-server/internal/api"
	"shoplist-server/internal/notify"
	"shoplist-server/internal/store"
	"shoplist-server/internal/sync"
)

func setupWSServer(t *testing.T, pingInterval, pongTimeout, debounce time.Duration) (*store.Store, *notify.WSHub, *httptest.Server, string, string) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub := notify.NewWSHub(notify.WSHubConfig{
		PingInterval: pingInterval,
		PongTimeout:  pongTimeout,
		Debounce:     debounce,
	})
	t.Cleanup(hub.Close)

	syncSvc := sync.NewService(st, hub)
	router := api.NewRouter(api.RouterDeps{
		Store:         st,
		SyncService:   syncSvc,
		RedeemLimiter: api.NewRateLimiter(100, time.Minute),
		WSHandler: func(w http.ResponseWriter, r *http.Request) {
			auth, _ := api.AuthFromContext(r.Context())
			hub.ServeConn(w, r, auth.User.ID, auth.Device.ID)
		},
	})
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	ctx := context.Background()
	now := time.Now().UTC()
	_, inv1, _ := st.CreateInvite(ctx, store.CreateInviteInput{
		InviteType: "new_user", Role: "admin", CreatedBy: store.SystemCreatorID, TTL: time.Hour,
	}, now)
	r1, err := st.RedeemInvite(ctx, store.RedeemInviteInput{
		InviteToken: inv1, DisplayName: "Tomek", DeviceName: "D1", Platform: "android",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, inv2, _ := st.CreateInvite(ctx, store.CreateInviteInput{
		InviteType: "new_user", Role: "member", CreatedBy: r1.User.ID, TTL: time.Hour,
	}, now)
	r2, err := st.RedeemInvite(ctx, store.RedeemInviteInput{
		InviteToken: inv2, DisplayName: "Ania", DeviceName: "D2", Platform: "android",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	return st, hub, srv, r1.DeviceToken, r2.DeviceToken
}

func wsURL(srv *httptest.Server) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/ws"
}

func TestWSHubBroadcastAndAuthorExclusion(t *testing.T) {
	st, hub, srv, tok1, tok2 := setupWSServer(t, 30*time.Second, 15*time.Second, 20*time.Millisecond)
	_ = st

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Unauthorized WS should fail handshake with 401.
	_, resp, err := websocket.Dial(ctx, wsURL(srv), nil)
	if err == nil || (resp != nil && resp.StatusCode != http.StatusUnauthorized) {
		t.Fatalf("expected 401 on unauthenticated WS, got err=%v resp=%v", err, resp)
	}

	c1, _, err := websocket.Dial(ctx, wsURL(srv), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok1}},
	})
	if err != nil {
		t.Fatalf("dial c1: %v", err)
	}
	defer func() { _ = c1.Close(websocket.StatusNormalClosure, "done") }()

	c2, _, err := websocket.Dial(ctx, wsURL(srv), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok2}},
	})
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}
	defer func() { _ = c2.Close(websocket.StatusNormalClosure, "done") }()

	// Wait briefly for hub registration.
	deadline := time.Now().Add(time.Second)
	for hub.ConnectedCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if hub.ConnectedCount() != 2 {
		t.Fatalf("expected 2 connected WS clients, got %d", hub.ConnectedCount())
	}

	// Device 1 submits a mutation via HTTP POST /changes.
	listID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	mutBody := map[string]any{
		"mutations": []map[string]any{
			{
				"mutation_id": "11111111-1111-4111-8111-111111111111",
				"type":        "list_upsert",
				"entity_id":   listID,
				"updated_at":  store.FormatTime(time.Now().UTC()),
				"payload":     map[string]any{"name": "Zakupy", "sort_order": 0},
			},
		},
	}
	rawBody, _ := json.Marshal(mutBody)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/changes", strings.NewReader(string(rawBody)))
	req.Header.Set("Authorization", "Bearer "+tok1)
	req.Header.Set("Content-Type", "application/json")
	httpResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("changes status %d", httpResp.StatusCode)
	}

	// Client 2 MUST receive sync_available.
	_, msgBytes, err := c2.Read(ctx)
	if err != nil {
		t.Fatalf("c2 read: %v", err)
	}
	var msg notify.SyncAvailableMessage
	if err := json.Unmarshal(msgBytes, &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Type != "sync_available" || msg.Version != 1 || len(msg.OriginDeviceIDs) != 1 {
		t.Fatalf("unexpected ws msg: %+v", msg)
	}

	// Client 1 (sole author) MUST NOT receive sync_available.
	c1Ctx, c1Cancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer c1Cancel()
	if _, data, err := c1.Read(c1Ctx); err == nil {
		t.Fatalf("expected c1 (author) not to receive msg, got %s", string(data))
	}
}

func TestWSHubPingPongAndCleanClose(t *testing.T) {
	_, hub, srv, tok1, _ := setupWSServer(t, 40*time.Millisecond, 100*time.Millisecond, 0)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	c1, _, err := websocket.Dial(ctx, wsURL(srv), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// coder/websocket client responds to Ping automatically while Read is running.
	readCtx, readCancel := context.WithCancel(ctx)
	errCh := make(chan error, 1)
	go func() {
		_, _, err := c1.Read(readCtx)
		errCh <- err
	}()

	// Survive multiple ping intervals (~160ms > 40ms*3).
	time.Sleep(160 * time.Millisecond)
	if hub.ConnectedCount() != 1 {
		t.Fatalf("expected connection to stay alive via ping/pong, got %d", hub.ConnectedCount())
	}

	// Cleanly close client -> hub unregisters.
	readCancel()
	_ = c1.Close(websocket.StatusNormalClosure, "bye")
	<-errCh

	deadline := time.Now().Add(time.Second)
	for hub.ConnectedCount() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if hub.ConnectedCount() != 0 {
		t.Fatalf("expected 0 connected clients after close, got %d", hub.ConnectedCount())
	}
}
