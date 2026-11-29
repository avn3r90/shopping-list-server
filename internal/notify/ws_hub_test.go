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

func setupWSServer(t *testing.T, sharedHousehold bool, pingInterval, pongTimeout, debounce time.Duration) (*store.Store, *notify.WSHub, *httptest.Server, store.User, store.User, string, string) {
	t.Helper()
	st, err := store.OpenWithConfig(":memory:", store.Config{SharedHousehold: sharedHousehold})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub := notify.NewWSHub(notify.WSHubConfig{
		PingInterval: pingInterval,
		PongTimeout:  pongTimeout,
		Debounce:     debounce,
		Authorizer:   st,
	})
	t.Cleanup(hub.Close)

	syncSvc := sync.NewService(st, hub)
	router := api.NewRouter(api.RouterDeps{
		Store:         st,
		SyncService:   syncSvc,
		RedeemLimiter: api.NewRateLimiter(100, time.Minute),
		TicketLimiter: api.NewRateLimiter(100, time.Minute),
		WSHandler:     hub.ServeConn,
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
	return st, hub, srv, r1.User, r2.User, r1.DeviceToken, r2.DeviceToken
}

func wsURL(srv *httptest.Server) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/ws"
}

func postChangesHTTPWithPrivacy(t *testing.T, srvURL, token, listID, mutID, name string, isPrivate *bool) {
	t.Helper()
	payload := map[string]any{"name": name, "sort_order": 0}
	if isPrivate != nil {
		payload["is_private"] = *isPrivate
	}
	mutBody := map[string]any{
		"mutations": []map[string]any{
			{
				"mutation_id": mutID,
				"type":        "list_upsert",
				"entity_id":   listID,
				"updated_at":  store.FormatTime(time.Now().UTC()),
				"payload":     payload,
			},
		},
	}
	rawBody, _ := json.Marshal(mutBody)
	req, _ := http.NewRequest(http.MethodPost, srvURL+"/api/v1/changes", strings.NewReader(string(rawBody)))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	httpResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("changes status %d", httpResp.StatusCode)
	}
}

func postChangesHTTP(t *testing.T, srvURL, token, listID, mutID, name string) {
	postChangesHTTPWithPrivacy(t, srvURL, token, listID, mutID, name, nil)
}

func TestWSHubBroadcastIDORAndAuthorExclusion(t *testing.T) {
	st, hub, srv, u1, u2, tok1, tok2 := setupWSServer(t, false, 30*time.Second, 15*time.Second, 20*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Unauthorized WS fails with 401.
	_, resp, err := websocket.Dial(ctx, wsURL(srv), nil)
	if err == nil || (resp != nil && resp.StatusCode != http.StatusUnauthorized) {
		t.Fatalf("expected 401 on unauthenticated WS, got err=%v resp=%v", err, resp)
	}

	// Token in query string is strictly rejected.
	_, resp, err = websocket.Dial(ctx, wsURL(srv)+"?token="+tok1, nil)
	if err == nil || (resp != nil && resp.StatusCode != http.StatusUnauthorized) {
		t.Fatalf("expected 401 when token passed in query string, got err=%v resp=%v", err, resp)
	}

	// Foreign Origin header is rejected with 403.
	_, resp, err = websocket.Dial(ctx, wsURL(srv), &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer " + tok1},
			"Origin":        []string{"https://evil.example.com"},
		},
	})
	if err == nil || (resp != nil && resp.StatusCode != http.StatusForbidden) {
		t.Fatalf("expected 403 on foreign Origin, got err=%v resp=%v", err, resp)
	}

	// Connect c1 via Authorization header and c2 via single-use POST /ws-ticket.
	c1, _, err := websocket.Dial(ctx, wsURL(srv), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok1}},
	})
	if err != nil {
		t.Fatalf("dial c1: %v", err)
	}
	defer func() { _ = c1.Close(websocket.StatusNormalClosure, "done") }()

	tReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/ws-ticket", nil)
	tReq.Header.Set("Authorization", "Bearer "+tok2)
	tResp, err := http.DefaultClient.Do(tReq)
	if err != nil || tResp.StatusCode != http.StatusCreated {
		t.Fatalf("ws-ticket failed: %v %v", err, tResp)
	}
	var ticketOut struct {
		Ticket string `json:"ticket"`
	}
	_ = json.NewDecoder(tResp.Body).Decode(&ticketOut)
	_ = tResp.Body.Close()

	c2, _, err := websocket.Dial(ctx, wsURL(srv), &websocket.DialOptions{
		HTTPHeader: http.Header{"X-WS-Ticket": []string{ticketOut.Ticket}},
	})
	if err != nil {
		t.Fatalf("dial c2 via ticket: %v", err)
	}
	defer func() { _ = c2.Close(websocket.StatusNormalClosure, "done") }()

	// Reusing the same single-use ticket must fail.
	_, resp, err = websocket.Dial(ctx, wsURL(srv), &websocket.DialOptions{
		HTTPHeader: http.Header{"X-WS-Ticket": []string{ticketOut.Ticket}},
	})
	if err == nil || (resp != nil && resp.StatusCode != http.StatusUnauthorized) {
		t.Fatalf("expected 401 on ws-ticket reuse, got err=%v resp=%v", err, resp)
	}

	deadline := time.Now().Add(time.Second)
	for hub.ConnectedCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	c2Msgs := make(chan notify.SyncAvailableMessage, 4)
	go func() {
		for {
			_, msgBytes, err := c2.Read(ctx)
			if err != nil {
				return
			}
			var m notify.SyncAvailableMessage
			if json.Unmarshal(msgBytes, &m) == nil {
				c2Msgs <- m
			}
		}
	}()

	// 1. User 1 creates a PRIVATE list -> User 2 MUST NOT receive WS notification (IDOR protection).
	privateListID := "10000000-0000-4000-8000-000000000001"
	postChangesHTTP(t, srv.URL, tok1, privateListID, "11111111-1111-4111-8111-111111111111", "Prywatna")

	select {
	case m := <-c2Msgs:
		t.Fatalf("IDOR: c2 should not receive WS signal for u1's private list, got %+v", m)
	case <-time.After(100 * time.Millisecond):
	}

	// 2. User 1 creates a shared list, debounce window flushes before u2 is added, then u2 is added and subsequent edit notifies c2.
	sharedListID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	postChangesHTTP(t, srv.URL, tok1, sharedListID, "22222222-2222-4222-8222-222222222222", "Wspólna")
	time.Sleep(60 * time.Millisecond)
	if _, _, err := st.AddListMember(ctx, sharedListID, u1.ID, u2.ID, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	postChangesHTTP(t, srv.URL, tok1, sharedListID, "33333333-3333-4333-8333-333333333333", "Wspólna 2")

	var msg notify.SyncAvailableMessage
	select {
	case msg = <-c2Msgs:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for c2 sync_available")
	}
	if msg.Type != "sync_available" || msg.Version != 5 || len(msg.OriginDeviceIDs) != 1 {
		t.Fatalf("unexpected ws msg: %+v", msg)
	}

	// Client 1 (sole author) MUST NOT receive sync_available.
	c1Ctx, c1Cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer c1Cancel()
	if _, data, err := c1.Read(c1Ctx); err == nil {
		t.Fatalf("expected c1 (author) not to receive msg, got %s", string(data))
	}
}

func TestWSHubPingPongAndCleanClose(t *testing.T) {
	_, hub, srv, _, _, tok1, _ := setupWSServer(t, true, 40*time.Millisecond, 100*time.Millisecond, 0)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	c1, _, err := websocket.Dial(ctx, wsURL(srv), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	readCtx, readCancel := context.WithCancel(ctx)
	errCh := make(chan error, 1)
	go func() {
		_, _, err := c1.Read(readCtx)
		errCh <- err
	}()

	time.Sleep(160 * time.Millisecond)
	if hub.ConnectedCount() != 1 {
		t.Fatalf("expected connection to stay alive via ping/pong, got %d", hub.ConnectedCount())
	}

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

func TestWSHubSharedHouseholdBroadcast(t *testing.T) {
	st, hub, srv, u1, _, tok1, tok2 := setupWSServer(t, true, 30*time.Second, 15*time.Second, 15*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Link a second device for User 1 so we verify own-device WS broadcast on private lists.
	_, linkInv, err := st.CreateInvite(ctx, store.CreateInviteInput{
		InviteType: "link_device", TargetUserID: &u1.ID, Role: u1.Role, CreatedBy: u1.ID, TTL: time.Hour,
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	r1b, err := st.RedeemInvite(ctx, store.RedeemInviteInput{
		InviteToken: linkInv, DeviceName: "D1-Tablet", Platform: "android",
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}

	c1b, _, err := websocket.Dial(ctx, wsURL(srv), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + r1b.DeviceToken}},
	})
	if err != nil {
		t.Fatalf("dial c1b: %v", err)
	}
	defer func() { _ = c1b.Close(websocket.StatusNormalClosure, "done") }()

	c2, _, err := websocket.Dial(ctx, wsURL(srv), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok2}},
	})
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}
	defer func() { _ = c2.Close(websocket.StatusNormalClosure, "done") }()

	c2Msgs := make(chan notify.SyncAvailableMessage, 4)
	go func() {
		for {
			_, b, err := c2.Read(ctx)
			if err != nil {
				return
			}
			var m notify.SyncAvailableMessage
			if json.Unmarshal(b, &m) == nil {
				c2Msgs <- m
			}
		}
	}()

	// User 1 creates a PRIVATE list -> c1b (u1's second device) receives WS, c2 (u2) MUST NOT receive WS!
	isPriv := true
	privListID := "77777777-7777-4777-8777-777777777777"
	postChangesHTTPWithPrivacy(t, srv.URL, tok1, privListID, "77777777-1111-4111-8111-111111111111", "Tylko moja", &isPriv)

	_, privBytes, err := c1b.Read(ctx)
	if err != nil {
		t.Fatalf("c1b read private list broadcast: %v", err)
	}
	var privMsg notify.SyncAvailableMessage
	if err := json.Unmarshal(privBytes, &privMsg); err != nil {
		t.Fatal(err)
	}
	if privMsg.Type != "sync_available" || privMsg.Version != 2 {
		t.Fatalf("unexpected private ws msg on owner's 2nd device: %+v", privMsg)
	}

	select {
	case unexpected := <-c2Msgs:
		t.Fatalf("u2 MUST NOT receive WS notification for u1's private list, got %+v", unexpected)
	case <-time.After(80 * time.Millisecond):
	}

	// User 1 creates a brand-new shared list; in SharedHousehold=true mode User 2 immediately receives sync_available!
	newListID := "99999999-9999-4999-8999-999999999999"
	postChangesHTTP(t, srv.URL, tok1, newListID, "88888888-8888-4888-8888-888888888888", "Wspólna z domownikami")

	var msg notify.SyncAvailableMessage
	select {
	case msg = <-c2Msgs:
	case <-time.After(time.Second):
		t.Fatalf("c2 read shared household broadcast timed out")
	}
	if msg.Type != "sync_available" || msg.Version != 3 {
		t.Fatalf("unexpected shared ws msg: %+v", msg)
	}

	// Drain shared message from c1b before testing expiration.
	if _, _, err := c1b.Read(ctx); err != nil {
		t.Fatalf("c1b read shared list broadcast: %v", err)
	}

	// Verify system-originated expiration notifies WS (with origin_device_ids: []) without sending FCM.
	fcmSender := &fakeFCMSender{}
	fcm := notify.NewFCMNotifier(notify.FCMNotifierConfig{
		Store: st, Sender: fcmSender, WSPresence: hub, Window: 15 * time.Millisecond,
	})
	defer fcm.Close()

	syncSvc := sync.NewService(st, hub, fcm)
	expRes, err := syncSvc.PruneExpiredLists(ctx, 0) // ttl=0 expires privListID + newListID immediately (empty)
	if err != nil || len(expRes.ExpiredListIDs) != 2 {
		t.Fatalf("expected 2 expired lists, got %+v err=%v", expRes, err)
	}

	var expMsg notify.SyncAvailableMessage
	select {
	case expMsg = <-c2Msgs:
	case <-time.After(time.Second):
		t.Fatalf("c2 read expired broadcast timed out")
	}
	if expMsg.Type != "sync_available" || expMsg.Version != expRes.CurrentVersion || len(expMsg.OriginDeviceIDs) != 0 {
		t.Fatalf("unexpected expired ws msg: %+v", expMsg)
	}

	time.Sleep(50 * time.Millisecond)
	if len(fcmSender.Messages()) != 0 {
		t.Fatalf("expected 0 FCM pushes on system list expiration, got %d", len(fcmSender.Messages()))
	}
}
