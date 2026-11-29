package notify_test

import (
	"context"
	"encoding/json"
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
	st, err := store.OpenWithConfig(":memory:", store.Config{SharedHousehold: false})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	now := time.Now().UTC()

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
	u2, d2 := redeem("new_user", "member", "Ania", "Ania-Phone", "tok_d2", nil)
	u3, d3 := redeem("new_user", "member", "Kasia", "Kasia-Phone", "tok_d3", nil)
	_, d4 := redeem("link_device", "admin", "", "Tomek-Tablet", "tok_dead", &u1.ID)
	// u5 is NOT a member of the list (should never get push)
	_, _ = redeem("new_user", "member", "Outsider", "Out-Phone", "tok_outsider", nil)

	// Create list owned by u1 and share with u2 and u3.
	listID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	payload, _ := json.Marshal(map[string]any{"name": "Sekretna lista", "sort_order": 0})
	if _, err := st.ApplyMutations(ctx, u1.ID, d1.ID, now, []store.MutationInput{
		{
			MutationID: "11111111-1111-4111-8111-111111111111",
			Type:       "list_upsert",
			EntityID:   listID,
			UpdatedAt:  store.FormatTime(now),
			Payload:    payload,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.AddListMember(ctx, listID, u1.ID, u2.ID, false, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.AddListMember(ctx, listID, u1.ID, u3.ID, false, now); err != nil {
		t.Fatal(err)
	}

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

	// Multiple rapid updates from d1 coalesce into 1 push with latest version 12.
	notifier.NotifyChange(10, d1.ID, []string{listID})
	notifier.NotifyChange(11, d1.ID, []string{listID})
	notifier.NotifyChange(12, d1.ID, []string{listID})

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
	if msgs[0].Data["type"] != "sync_available" || msgs[0].Data["version"] != "12" ||
		msgs[0].Data["origin_device_ids"] != d1.ID || msgs[0].Data["list_ids"] != listID {
		t.Fatalf("unexpected FCM data payload: %+v", msgs[0].Data)
	}
	// Ensure no list/item names leak into FCM data payload.
	for k, v := range msgs[0].Data {
		if v == "Sekretna lista" {
			t.Fatalf("sensitive list name leaked into FCM field %s", k)
		}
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

func TestFCMPrivateListTargetsOnlyOwnerDevicesAndFiltersListIDs(t *testing.T) {
	st, err := store.OpenWithConfig(":memory:", store.Config{SharedHousehold: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ctx := context.Background()
	now := time.Now().UTC()

	redeem := func(invType, role, name, devName, fcmTok string, targetUser *string) (store.User, store.Device) {
		var createdBy = store.SystemCreatorID
		if targetUser != nil {
			createdBy = *targetUser
		}
		_, tok, err := st.CreateInvite(ctx, store.CreateInviteInput{
			InviteType: invType, TargetUserID: targetUser, Role: role, CreatedBy: createdBy, TTL: time.Hour,
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		res, err := st.RedeemInvite(ctx, store.RedeemInviteInput{
			InviteToken: tok, DisplayName: name, DeviceName: devName, Platform: "android", FCMToken: &fcmTok,
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		return res.User, res.Device
	}

	u1, d1a := redeem("new_user", "admin", "Ania", "Ania-Phone", "tok_d1a", nil)
	_, d1b := redeem("link_device", "admin", "", "Ania-Tablet", "tok_d1b", &u1.ID)
	_, _ = redeem("new_user", "member", "Tomek", "Tomek-Phone", "tok_d2", nil)

	privListID := "aaaaaaaa-0000-4000-8000-000000000001"
	pubListID := "bbbbbbbb-0000-4000-8000-000000000002"
	privPayload, _ := json.Marshal(map[string]any{"name": "Prywatna Ani", "sort_order": 0, "is_private": true})
	pubPayload, _ := json.Marshal(map[string]any{"name": "Wspólna", "sort_order": 1})

	out, err := st.ApplyMutations(ctx, u1.ID, d1a.ID, now, []store.MutationInput{
		{
			MutationID: "11111111-1111-4111-8111-111111111111",
			Type:       "list_upsert",
			EntityID:   privListID,
			UpdatedAt:  store.FormatTime(now),
			Payload:    privPayload,
		},
		{
			MutationID: "22222222-2222-4222-8222-222222222222",
			Type:       "list_upsert",
			EntityID:   pubListID,
			UpdatedAt:  store.FormatTime(now),
			Payload:    pubPayload,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	sender := &fakeFCMSender{}
	notifier := notify.NewFCMNotifier(notify.FCMNotifierConfig{
		Store:  st,
		Sender: sender,
		Window: 30 * time.Millisecond,
	})
	defer notifier.Close()

	// 1. Private list change alone: only Ania's second device (d1b) gets push; Tomek (d2) gets nothing.
	notifier.NotifyChange(out.CurrentVersion, d1a.ID, []string{privListID})
	time.Sleep(80 * time.Millisecond)

	msgs := sender.Messages()
	if len(msgs) != 1 || msgs[0].Token != "tok_d1b" || msgs[0].Data["list_ids"] != privListID {
		t.Fatalf("expected only tok_d1b for private list push, got %+v", msgs)
	}

	// 2. Coalesced batch with both private + shared list: Tomek gets only pubListID in list_ids!
	notifier.NotifyChange(out.CurrentVersion+1, d1a.ID, []string{privListID, pubListID})
	time.Sleep(80 * time.Millisecond)

	msgs = sender.Messages()
	if len(msgs) != 3 { // 1 from step 1 + 2 (d1b and d2) from step 2
		t.Fatalf("expected 3 total messages across both pushes, got %d (%+v)", len(msgs), msgs)
	}
	for _, m := range msgs[1:] {
		if m.Token == "tok_d2" && m.Data["list_ids"] != pubListID {
			t.Fatalf("private list UUID leaked to Tomek FCM list_ids: %+v", m.Data)
		}
		if m.Token == "tok_d1a" {
			t.Fatalf("sole author d1a should not receive FCM")
		}
	}
	_ = d1b
}
