package notify_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"firebase.google.com/go/v4/messaging"

	"shoplist-server/internal/notify"
	"shoplist-server/internal/store"
)

type fakeFCMSender struct {
	mu       sync.Mutex
	sent     []*messaging.Message
	errByTok map[string]error
}

func (f *fakeFCMSender) Send(_ context.Context, msg *messaging.Message) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.errByTok[msg.Token]; ok {
		return "", err
	}
	f.sent = append(f.sent, msg)
	return "projects/test/messages/1", nil
}

func (f *fakeFCMSender) Messages() []*messaging.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*messaging.Message, len(f.sent))
	copy(out, f.sent)
	return out
}

type fakePresence struct {
	connected map[string]bool
}

func (p fakePresence) IsDeviceConnected(deviceID string) bool {
	return p.connected[deviceID]
}

func TestFCMBatchingAuthorExclusionWSOnlineAndInvalidTokenCleanup(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	now := time.Now().UTC()

	// Create 3 devices:
	// d1: author with FCM token
	// d2: recipient offline (no WS) with valid FCM token
	// d3: recipient online on WS with FCM token (should be skipped)
	// d4: recipient offline with unregistered FCM token (should be cleared)
	redeem := func(invType, role, name, devName, fcm string, targetUser *string) (store.User, store.Device) {
		_, invTok, err := st.CreateInvite(ctx, store.CreateInviteInput{
			InviteType:   invType,
			TargetUserID: targetUser,
			Role:         role,
			CreatedBy:    store.SystemCreatorID,
			TTL:          time.Hour,
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		res, err := st.RedeemInvite(ctx, store.RedeemInviteInput{
			InviteToken: invTok,
			DisplayName: name,
			DeviceName:  devName,
			Platform:    "android",
			FCMToken:    &fcm,
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		return res.User, res.Device
	}

	u1, d1 := redeem("new_user", "admin", "Tomek", "Tomek-Phone", "tok_d1", nil)
	_, d2 := redeem("new_user", "member", "Ania", "Ania-Phone", "tok_d2", nil)
	_, d3 := redeem("new_user", "member", "Kasia", "Kasia-Phone", "tok_d3", nil)
	_, d4 := redeem("link_device", "admin", "", "Tomek-Tablet", "tok_dead", &u1.ID)

	sender := &fakeFCMSender{
		errByTok: map[string]error{
			"tok_dead": notify.ErrUnregisteredToken,
		},
	}
	presence := fakePresence{
		connected: map[string]bool{
			d3.ID: true,
		},
	}

	notifier := notify.NewFCMNotifier(notify.FCMNotifierConfig{
		Store:      st,
		Sender:     sender,
		WSPresence: presence,
		Window:     40 * time.Millisecond,
	})
	defer notifier.Close()

	// Multiple rapid updates from d1 should coalesce into 1 push with latest version 12.
	notifier.NotifyChange(10, d1.ID, nil)
	notifier.NotifyChange(11, d1.ID, nil)
	notifier.NotifyChange(12, d1.ID, nil)

	time.Sleep(120 * time.Millisecond)

	msgs := sender.Messages()
	if len(msgs) != 1 {
		t.Fatalf("expected exactly 1 FCM message (only d2), got %d", len(msgs))
	}
	if msgs[0].Token != "tok_d2" {
		t.Fatalf("expected target tok_d2, got %s", msgs[0].Token)
	}
	if msgs[0].Notification != nil {
		t.Fatalf("expected data-only message without Notification block")
	}
	if msgs[0].Data["type"] != "sync_available" || msgs[0].Data["version"] != "12" || msgs[0].Data["origin_device_ids"] != d1.ID {
		t.Fatalf("unexpected FCM data payload: %+v", msgs[0].Data)
	}

	// Verify tok_dead was cleared from d4 in DB.
	devs, err := st.ListDevicesWithFCM(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, dev := range devs {
		if dev.ID == d4.ID {
			t.Fatalf("expected d4 invalid FCM token to be cleared")
		}
	}
	_ = d2
}
