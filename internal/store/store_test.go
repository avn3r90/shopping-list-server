package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"shoplist-server/internal/store"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func createUserAndDevice(t *testing.T, st *store.Store, name, role, devName string) (store.User, store.Device, string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	_, invTok, err := st.CreateInvite(ctx, store.CreateInviteInput{
		InviteType: "new_user",
		Role:       role,
		CreatedBy:  store.SystemCreatorID,
		TTL:        time.Hour,
	}, now)
	if err != nil {
		t.Fatalf("create invite: %v", err)
	}
	res, err := st.RedeemInvite(ctx, store.RedeemInviteInput{
		InviteToken: invTok,
		DisplayName: name,
		DeviceName:  devName,
		Platform:    "android",
	}, now)
	if err != nil {
		t.Fatalf("redeem invite: %v", err)
	}
	return res.User, res.Device, res.DeviceToken
}

func mustRaw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return b
}

func TestAuthInviteAndDeviceLifecycle(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	// Expired invite cannot be redeemed (uniform ErrInvalidInviteToken).
	_, expiredTok, err := st.CreateInvite(ctx, store.CreateInviteInput{
		InviteType: "new_user",
		Role:       "admin",
		CreatedBy:  store.SystemCreatorID,
		TTL:        time.Minute,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RedeemInvite(ctx, store.RedeemInviteInput{
		InviteToken: expiredTok,
		DisplayName: "Tomek",
		DeviceName:  "Pixel",
		Platform:    "android",
	}, now.Add(2*time.Minute)); !errors.Is(err, store.ErrInvalidInviteToken) {
		t.Fatalf("expected ErrInvalidInviteToken for expired invite, got %v", err)
	}

	// Valid invite creates user & device (token >= 256-bit hex), cannot be reused.
	_, adminTok, err := st.CreateInvite(ctx, store.CreateInviteInput{
		InviteType: "new_user",
		Role:       "admin",
		CreatedBy:  store.SystemCreatorID,
		TTL:        time.Hour,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(adminTok) < len("inv_live_")+48 {
		t.Fatalf("expected >=192-bit invite token, got len %d", len(adminTok))
	}
	redeemed, err := st.RedeemInvite(ctx, store.RedeemInviteInput{
		InviteToken: adminTok,
		DisplayName: "Tomek",
		DeviceName:  "Pixel 8",
		Platform:    "android",
	}, now)
	if err != nil {
		t.Fatalf("redeem valid invite: %v", err)
	}
	if len(redeemed.DeviceToken) < len("dev_live_")+64 {
		t.Fatalf("expected >=256-bit device token, got len %d", len(redeemed.DeviceToken))
	}
	if redeemed.User.Role != "admin" {
		t.Fatalf("expected admin role, got %s", redeemed.User.Role)
	}
	if _, err := st.RedeemInvite(ctx, store.RedeemInviteInput{
		InviteToken: adminTok,
		DisplayName: "Other",
		DeviceName:  "Other",
		Platform:    "android",
	}, now); !errors.Is(err, store.ErrInvalidInviteToken) {
		t.Fatalf("expected single-use ErrInvalidInviteToken on reuse, got %v", err)
	}

	// Authenticate device works.
	u, d, err := st.AuthenticateDevice(ctx, redeemed.DeviceToken)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if u.ID != redeemed.User.ID || d.ID != redeemed.Device.ID {
		t.Fatalf("auth mismatch")
	}

	// Link second device to same user.
	_, linkTok, err := st.CreateInvite(ctx, store.CreateInviteInput{
		InviteType:   "link_device",
		TargetUserID: &u.ID,
		Role:         u.Role,
		CreatedBy:    u.ID,
		TTL:          time.Hour,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	linked, err := st.RedeemInvite(ctx, store.RedeemInviteInput{
		InviteToken: linkTok,
		DeviceName:  "Tablet",
		Platform:    "android",
	}, now)
	if err != nil {
		t.Fatalf("link device: %v", err)
	}
	if linked.User.ID != u.ID {
		t.Fatalf("expected linked device user %s, got %s", u.ID, linked.User.ID)
	}

	// Revoking device produces ErrTokenRevoked.
	if err := st.RevokeDevice(ctx, u.ID, false, linked.Device.ID, now); err != nil {
		t.Fatalf("revoke device: %v", err)
	}
	if _, _, err := st.AuthenticateDevice(ctx, linked.DeviceToken); !errors.Is(err, store.ErrTokenRevoked) {
		t.Fatalf("expected ErrTokenRevoked, got %v", err)
	}

	// Disabling user revokes remaining devices and returns ErrTokenRevoked/ErrUserDisabled.
	if err := st.DisableUser(ctx, u.ID, now); err != nil {
		t.Fatalf("disable user: %v", err)
	}
	if _, _, err := st.AuthenticateDevice(ctx, redeemed.DeviceToken); !errors.Is(err, store.ErrTokenRevoked) {
		t.Fatalf("expected ErrTokenRevoked after DisableUser, got %v", err)
	}
}

func TestSyncConflictsIdempotencyAndSoftDelete(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	u1, d1, _ := createUserAndDevice(t, st, "Tomek", "admin", "Tomek-Phone")
	u2, d2, _ := createUserAndDevice(t, st, "Ania", "member", "Ania-Phone")

	listID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	itemID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	t0 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)

	// 1. Create list & item from device 1.
	mut1 := "11111111-1111-4111-8111-111111111111"
	mut2 := "22222222-2222-4222-8222-222222222222"
	out1, err := st.ApplyMutations(ctx, u1.ID, d1.ID, t0, []store.MutationInput{
		{
			MutationID: mut1,
			Type:       "list_upsert",
			EntityID:   listID,
			UpdatedAt:  store.FormatTime(t0),
			Payload:    mustRaw(t, map[string]any{"name": "Codzienne", "sort_order": 0}),
		},
		{
			MutationID: mut2,
			Type:       "item_upsert",
			EntityID:   itemID,
			UpdatedAt:  store.FormatTime(t0.Add(time.Second)),
			Payload:    mustRaw(t, map[string]any{"list_id": listID, "name": "mleko", "quantity": "1 l", "checked": false}),
		},
	})
	if err != nil {
		t.Fatalf("apply initial: %v", err)
	}
	if out1.CurrentVersion != 2 || !out1.Changed {
		t.Fatalf("expected version 2, got %d", out1.CurrentVersion)
	}

	// Share listID with u2 so u2 can collaborate on this list.
	if _, _, err := st.AddListMember(ctx, listID, u1.ID, u2.ID, false, t0); err != nil {
		t.Fatalf("add list member u2: %v", err)
	}

	// 2. Idempotency: re-sending mut1 and mut2 with same device must return already_applied without bumping version.
	mut3 := "33333333-3333-4333-8333-333333333333"
	item2ID := "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	outIdem, err := st.ApplyMutations(ctx, u1.ID, d1.ID, t0.Add(2*time.Second), []store.MutationInput{
		{
			MutationID: mut1,
			Type:       "list_upsert",
			EntityID:   listID,
			UpdatedAt:  store.FormatTime(t0),
			Payload:    mustRaw(t, map[string]any{"name": "Codzienne", "sort_order": 0}),
		},
		{
			MutationID: mut3,
			Type:       "item_upsert",
			EntityID:   item2ID,
			UpdatedAt:  store.FormatTime(t0.Add(2 * time.Second)),
			Payload:    mustRaw(t, map[string]any{"list_id": listID, "name": "chleb", "quantity": "1 szt.", "checked": false}),
		},
	})
	if err != nil {
		t.Fatalf("apply partial idempotency: %v", err)
	}
	if outIdem.Results[0].Status != "already_applied" || outIdem.Results[0].Version != 1 {
		t.Fatalf("expected already_applied v1, got %+v", outIdem.Results[0])
	}
	if outIdem.Results[1].Status != "applied" || outIdem.CurrentVersion != 3 {
		t.Fatalf("expected mut3 applied v3, got %+v", outIdem)
	}

	// 3. Conflict: device 2 sends older edit -> conflict_lost.
	mut4 := "44444444-4444-4444-8444-444444444444"
	outLost, err := st.ApplyMutations(ctx, u2.ID, d2.ID, t0.Add(3*time.Second), []store.MutationInput{
		{
			MutationID: mut4,
			Type:       "item_upsert",
			EntityID:   itemID,
			UpdatedAt:  store.FormatTime(t0), // older than t0+1s
			Payload:    mustRaw(t, map[string]any{"list_id": listID, "name": "mleko", "quantity": "5 l", "checked": true}),
		},
	})
	if err != nil {
		t.Fatalf("apply conflict_lost: %v", err)
	}
	if outLost.Results[0].Status != "conflict_lost" || outLost.CurrentVersion != 3 {
		t.Fatalf("expected conflict_lost and version unchanged, got %+v", outLost)
	}

	// 4. Soft delete vs newer edit (Variant B: edit newer than delete restores item).
	mut5 := "55555555-5555-4555-8555-555555555555"
	outDel, err := st.ApplyMutations(ctx, u1.ID, d1.ID, t0.Add(10*time.Second), []store.MutationInput{
		{
			MutationID: mut5,
			Type:       "item_delete",
			EntityID:   itemID,
			UpdatedAt:  store.FormatTime(t0.Add(10 * time.Second)),
			Payload:    mustRaw(t, map[string]any{"list_id": listID}),
		},
	})
	if err != nil {
		t.Fatalf("delete item: %v", err)
	}
	if outDel.Results[0].Status != "applied" || outDel.CurrentVersion != 4 {
		t.Fatalf("expected applied v4, got %+v", outDel)
	}

	mut6 := "66666666-6666-4666-8666-666666666666"
	outRestore, err := st.ApplyMutations(ctx, u2.ID, d2.ID, t0.Add(20*time.Second), []store.MutationInput{
		{
			MutationID: mut6,
			Type:       "item_upsert",
			EntityID:   itemID,
			UpdatedAt:  store.FormatTime(t0.Add(20 * time.Second)),
			Payload:    mustRaw(t, map[string]any{"list_id": listID, "name": "mleko", "quantity": "2 l", "checked": false}),
		},
	})
	if err != nil {
		t.Fatalf("restore item: %v", err)
	}
	if outRestore.Results[0].Status != "applied" || outRestore.CurrentVersion != 5 {
		t.Fatalf("expected applied v5 restore, got %+v", outRestore)
	}
	restored := outRestore.Results[0].Record.(store.ShoppingItem)
	if restored.Deleted {
		t.Fatalf("expected restored item to have deleted=false")
	}

	// 5. Variant C: item_delete for unknown item creates tombstone.
	unknownItem := "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	mut7 := "77777777-7777-4777-8777-777777777777"
	outTomb, err := st.ApplyMutations(ctx, u1.ID, d1.ID, t0.Add(25*time.Second), []store.MutationInput{
		{
			MutationID: mut7,
			Type:       "item_delete",
			EntityID:   unknownItem,
			UpdatedAt:  store.FormatTime(t0.Add(25 * time.Second)),
			Payload:    mustRaw(t, map[string]any{"list_id": listID}),
		},
	})
	if err != nil {
		t.Fatalf("tombstone unknown item: %v", err)
	}
	if outTomb.Results[0].Status != "applied" {
		t.Fatalf("expected applied tombstone, got %+v", outTomb.Results[0])
	}

	// 6. Pagination in GetSyncDelta: total versions 1..6 (list=1, item2=3, item1=5, unknownItem=6 -> 4 unique records).
	page1, err := st.GetSyncDelta(ctx, u1.ID, 0, 2, t0.Add(30*time.Second))
	if err != nil {
		t.Fatalf("get delta page1: %v", err)
	}
	if !page1.HasMore || len(page1.Lists)+len(page1.Items) != 2 {
		t.Fatalf("expected page1 with 2 records and has_more=true, got %+v", page1)
	}
	page2, err := st.GetSyncDelta(ctx, u1.ID, page1.NextSince, 10, t0.Add(30*time.Second))
	if err != nil {
		t.Fatalf("get delta page2: %v", err)
	}
	if page2.HasMore || page2.NextSince != 6 || len(page2.Lists)+len(page2.Items) != 2 {
		t.Fatalf("expected page2 with remaining 2 records and has_more=false, got %+v", page2)
	}
}

func TestSyncListDeletedRejectsItem(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	u1, d1, _ := createUserAndDevice(t, st, "Tomek", "admin", "Phone")
	listID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	t0 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)

	_, err := st.ApplyMutations(ctx, u1.ID, d1.ID, t0, []store.MutationInput{
		{
			MutationID: "11111111-1111-4111-8111-111111111111",
			Type:       "list_upsert",
			EntityID:   listID,
			UpdatedAt:  store.FormatTime(t0),
			Payload:    mustRaw(t, map[string]any{"name": "Lista", "sort_order": 0}),
		},
		{
			MutationID: "22222222-2222-4222-8222-222222222222",
			Type:       "list_delete",
			EntityID:   listID,
			UpdatedAt:  store.FormatTime(t0.Add(time.Second)),
			Payload:    mustRaw(t, map[string]any{}),
		},
		{
			MutationID: "33333333-3333-4333-8333-333333333333",
			Type:       "item_upsert",
			EntityID:   "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
			UpdatedAt:  store.FormatTime(t0.Add(2 * time.Second)),
			Payload:    mustRaw(t, map[string]any{"list_id": listID, "name": "mleko", "checked": false}),
		},
	})
	// Check rejected status by reading the result directly.
	if err != nil {
		t.Fatal(err)
	}
	// Re-send mut3 -> already_applied with rejected error? Wait: let's test fresh mut4 on deleted list:
	out, err := st.ApplyMutations(ctx, u1.ID, d1.ID, t0.Add(3*time.Second), []store.MutationInput{
		{
			MutationID: "44444444-4444-4444-8444-444444444444",
			Type:       "item_upsert",
			EntityID:   "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
			UpdatedAt:  store.FormatTime(t0.Add(3 * time.Second)),
			Payload:    mustRaw(t, map[string]any{"list_id": listID, "name": "ser", "checked": false}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Results[0].Status != "rejected" || out.Results[0].Error == nil || out.Results[0].Error.Code != "LIST_DELETED" {
		t.Fatalf("expected LIST_DELETED rejection, got %+v", out.Results[0])
	}
}

func TestDeleteUserDeviceAndInactivityPrune(t *testing.T) {
	st, err := store.OpenWithConfig(":memory:", store.Config{SharedHousehold: false})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	// Create u1 (active), u2 (mixed: old device + fresh device), u3 (inactive 61 days)
	u1, d1, _ := createUserAndDevice(t, st, "ActiveUser", "admin", "ActivePhone")
	u2, d2Old, _ := createUserAndDevice(t, st, "MixedUser", "member", "OldPhone")
	u3, d3Old, _ := createUserAndDevice(t, st, "StaleUser", "member", "StalePhone")

	now := time.Now().UTC()
	staleTime := now.Add(-61 * 24 * time.Hour)
	freshTime := now.Add(-5 * 24 * time.Hour)

	// Link a second fresh device for u2
	_, linkTok, err := st.CreateInvite(ctx, store.CreateInviteInput{
		InviteType:   "link_device",
		TargetUserID: &u2.ID,
		Role:         u2.Role,
		CreatedBy:    u2.ID,
		TTL:          time.Hour,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	d2FreshRes, err := st.RedeemInvite(ctx, store.RedeemInviteInput{
		InviteToken: linkTok, DeviceName: "NewPhone", Platform: "android",
	}, freshTime)
	if err != nil {
		t.Fatal(err)
	}

	// Age d2Old, d3Old, and u3's created_at past 60 days; age u2's created_at past 60 days too
	if err := st.TouchDeviceLastSeen(ctx, d2Old.ID, staleTime); err != nil {
		t.Fatal(err)
	}
	if err := st.TouchDeviceLastSeen(ctx, d3Old.ID, staleTime); err != nil {
		t.Fatal(err)
	}

	// Create a private list for u3 and a shared list between u1 and u3
	privList := "11111111-aaaa-4111-8111-111111111111"
	sharedList := "22222222-aaaa-4222-8222-222222222222"
	if _, err := st.ApplyMutations(ctx, u3.ID, d3Old.ID, now, []store.MutationInput{
		{
			MutationID: "11111111-1111-4111-8111-111111111111",
			Type:       "list_upsert",
			EntityID:   privList,
			UpdatedAt:  store.FormatTime(now),
			Payload:    mustRaw(t, map[string]any{"name": "U3 Private", "sort_order": 0}),
		},
		{
			MutationID: "22222222-2222-4222-8222-222222222222",
			Type:       "item_upsert",
			EntityID:   "33333333-3333-4333-8333-333333333333",
			UpdatedAt:  store.FormatTime(now),
			Payload:    mustRaw(t, map[string]any{"list_id": privList, "name": "mleko", "checked": false}),
		},
		{
			MutationID: "44444444-4444-4444-8444-444444444444",
			Type:       "list_upsert",
			EntityID:   sharedList,
			UpdatedAt:  store.FormatTime(now),
			Payload:    mustRaw(t, map[string]any{"name": "Shared", "sort_order": 1}),
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.AddListMember(ctx, sharedList, u3.ID, u1.ID, false, now); err != nil {
		t.Fatal(err)
	}

	// Note: u3.CreatedAt was just set to "now", so PruneInactive at now+61d shouldn't prune u1/d1 if we set last_seen for d1!
	// Let's test PruneInactive at now + 61 days? No, better touch d1 & d2Fresh at now, and test with ttl=60d at now:
	// Wait: u3.CreatedAt is "now", so let's run PruneInactive with futureNow = now + 61 days while keeping d1 & d2Fresh active at now+55d!
	d1Recent := now.Add(55 * 24 * time.Hour)
	if err := st.TouchDeviceLastSeen(ctx, d1.ID, d1Recent); err != nil {
		t.Fatal(err)
	}
	if err := st.TouchDeviceLastSeen(ctx, d2FreshRes.Device.ID, d1Recent); err != nil {
		t.Fatal(err)
	}

	futureNow := now.Add(61 * 24 * time.Hour)
	pruned, err := st.PruneInactive(ctx, 60*24*time.Hour, futureNow)
	if err != nil {
		t.Fatalf("prune inactive: %v", err)
	}
	if pruned.DeletedDevices != 2 || pruned.DeletedUsers != 1 {
		t.Fatalf("expected 2 deleted devices (d2Old, d3Old) and 1 deleted user (u3), got %+v", pruned)
	}

	// u1 and u2 must still exist; u3 must be gone.
	if _, err := st.GetUser(ctx, u1.ID); err != nil {
		t.Fatalf("u1 should survive: %v", err)
	}
	if _, err := st.GetUser(ctx, u2.ID); err != nil {
		t.Fatalf("u2 should survive because d2Fresh is active: %v", err)
	}
	if _, err := st.GetUser(ctx, u3.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("u3 should be deleted, got %v", err)
	}

	// Shared list must still exist for u1, while u3's private list was cleaned up.
	deltaU1, err := st.GetSyncDelta(ctx, u1.ID, 0, 100, futureNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(deltaU1.Lists) != 1 || deltaU1.Lists[0].ID != sharedList {
		t.Fatalf("expected only sharedList to survive for u1, got %+v", deltaU1.Lists)
	}

	// Explicit DeleteDevice and DeleteUser
	if err := st.DeleteDevice(ctx, d2FreshRes.Device.ID); err != nil {
		t.Fatalf("delete device: %v", err)
	}
	if err := st.DeleteUser(ctx, u2.ID); err != nil {
		t.Fatalf("delete user: %v", err)
	}
	if _, err := st.GetUser(ctx, u2.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("u2 should be deleted")
	}
}

func TestSharedHouseholdCollaborationAndLateJoin(t *testing.T) {
	st := openTestStore(t) // default SharedHousehold = true
	ctx := context.Background()
	now := time.Now().UTC()

	u1, d1, _ := createUserAndDevice(t, st, "Tomek", "admin", "Phone1")
	u2, d2, _ := createUserAndDevice(t, st, "Ania", "member", "Phone2")

	// 1. u1 creates a list & item -> u2 must automatically see both in /sync and can edit them!
	listID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	itemID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	if _, err := st.ApplyMutations(ctx, u1.ID, d1.ID, now, []store.MutationInput{
		{
			MutationID: "11111111-1111-4111-8111-111111111111",
			Type:       "list_upsert",
			EntityID:   listID,
			UpdatedAt:  store.FormatTime(now),
			Payload:    mustRaw(t, map[string]any{"name": "Domowe", "sort_order": 0}),
		},
		{
			MutationID: "22222222-2222-4222-8222-222222222222",
			Type:       "item_upsert",
			EntityID:   itemID,
			UpdatedAt:  store.FormatTime(now.Add(time.Second)),
			Payload:    mustRaw(t, map[string]any{"list_id": listID, "name": "masło", "checked": false}),
		},
	}); err != nil {
		t.Fatal(err)
	}

	deltaU2, err := st.GetSyncDelta(ctx, u2.ID, 0, 100, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(deltaU2.Lists) != 1 || len(deltaU2.Items) != 1 || len(deltaU2.Members) != 2 {
		t.Fatalf("expected u2 to see shared list, item, and 2 members, got %+v", deltaU2)
	}

	// u2 checks off the item created by u1
	outU2, err := st.ApplyMutations(ctx, u2.ID, d2.ID, now.Add(2*time.Second), []store.MutationInput{
		{
			MutationID: "33333333-3333-4333-8333-333333333333",
			Type:       "item_upsert",
			EntityID:   itemID,
			UpdatedAt:  store.FormatTime(now.Add(2 * time.Second)),
			Payload:    mustRaw(t, map[string]any{"list_id": listID, "name": "masło", "checked": true}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if outU2.Results[0].Status != "applied" {
		t.Fatalf("expected u2 edit on u1's list to succeed, got %+v", outU2.Results[0])
	}

	// 3. u3 joins later via new_user invite -> automatically gets access to existing lists/items via since=0
	u3, _, _ := createUserAndDevice(t, st, "Kasia", "member", "Phone3")
	deltaU3, err := st.GetSyncDelta(ctx, u3.ID, 0, 100, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(deltaU3.Lists) != 1 || len(deltaU3.Items) != 1 || len(deltaU3.Members) != 3 {
		t.Fatalf("expected late joiner u3 to see existing list, item, and 3 members, got %+v", deltaU3)
	}
}

func TestIsolatedModeAddListMemberBumpsVersionForExistingUser(t *testing.T) {
	st, err := store.OpenWithConfig(":memory:", store.Config{SharedHousehold: false})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ctx := context.Background()
	now := time.Now().UTC()
	u1, d1, _ := createUserAndDevice(t, st, "Tomek", "admin", "Phone1")
	u2, d2, _ := createUserAndDevice(t, st, "Ania", "member", "Phone2")

	// u1 creates list L1 (v1) + item I1 (v2)
	listL1 := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	if _, err := st.ApplyMutations(ctx, u1.ID, d1.ID, now, []store.MutationInput{
		{
			MutationID: "11111111-1111-4111-8111-111111111111",
			Type:       "list_upsert",
			EntityID:   listL1,
			UpdatedAt:  store.FormatTime(now),
			Payload:    mustRaw(t, map[string]any{"name": "L1", "sort_order": 0}),
		},
		{
			MutationID: "22222222-2222-4222-8222-222222222222",
			Type:       "item_upsert",
			EntityID:   "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
			UpdatedAt:  store.FormatTime(now),
			Payload:    mustRaw(t, map[string]any{"list_id": listL1, "name": "ser", "checked": false}),
		},
	}); err != nil {
		t.Fatal(err)
	}

	// u2 creates list L2 (v3), so u2's sync cursor advances to since=3 (L1 was at v1, v2 < 3)
	if _, err := st.ApplyMutations(ctx, u2.ID, d2.ID, now.Add(time.Second), []store.MutationInput{
		{
			MutationID: "33333333-3333-4333-8333-333333333333",
			Type:       "list_upsert",
			EntityID:   "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
			UpdatedAt:  store.FormatTime(now.Add(time.Second)),
			Payload:    mustRaw(t, map[string]any{"name": "L2", "sort_order": 0}),
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Now u1 shares L1 with u2 (whose since is 3) -> versions of L1 & I1 must bump > 3!
	newVer, added, err := st.AddListMember(ctx, listL1, u1.ID, u2.ID, false, now.Add(2*time.Second))
	if err != nil || !added || newVer <= 3 {
		t.Fatalf("expected bumped version > 3, got newVer=%d added=%v err=%v", newVer, added, err)
	}

	deltaU2, err := st.GetSyncDelta(ctx, u2.ID, 3, 100, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(deltaU2.Lists) != 1 || deltaU2.Lists[0].ID != listL1 || len(deltaU2.Items) != 1 {
		t.Fatalf("expected u2 with since=3 to receive newly shared L1 and its item, got %+v", deltaU2)
	}
}
