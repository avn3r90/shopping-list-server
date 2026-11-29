package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"shoplist-server/internal/api"
	"shoplist-server/internal/recipes"
	"shoplist-server/internal/store"
	"shoplist-server/internal/sync"
)

type fakeRecipeFetcher struct {
	res *recipes.RecipeImport
	err error
}

func (f fakeRecipeFetcher) Fetch(_ context.Context, _ string) (*recipes.RecipeImport, error) {
	return f.res, f.err
}

func setupTestServerWithDeps(t *testing.T, depsModifier func(*api.RouterDeps)) (*store.Store, http.Handler, string) {
	return setupTestServerWithConfig(t, true, depsModifier)
}

func setupTestServerWithConfig(t *testing.T, sharedHousehold bool, depsModifier func(*api.RouterDeps)) (*store.Store, http.Handler, string) {
	t.Helper()
	st, err := store.OpenWithConfig(":memory:", store.Config{SharedHousehold: sharedHousehold})
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	syncSvc := sync.NewService(st)
	qty1 := 1.0
	unitKg := "kg"
	noteCube := "pokrojona w kostkę"
	noteTaste := "do smaku"
	recipeHandler := api.NewRecipeHandler(fakeRecipeFetcher{
		res: &recipes.RecipeImport{
			SourceURL:  "https://www.jadlonomia.com/przepisy/zupa-z-dyni/",
			SourceSite: "jadlonomia.com",
			Title:      "Kremowa zupa z pieczonej dyni",
			Ingredients: []recipes.Ingredient{
				{Qty: &qty1, Unit: &unitKg, Name: "dynia hokkaido", Note: &noteCube},
				{Qty: nil, Unit: nil, Name: "sól i pieprz", Note: &noteTaste},
			},
		},
	}, syncSvc, nil)

	deps := api.RouterDeps{
		Store:           st,
		SyncService:     syncSvc,
		RedeemLimiter:   api.NewRateLimiter(100, time.Minute),
		TicketLimiter:   api.NewRateLimiter(100, time.Minute),
		TokenLimiter:    api.NewRateLimiter(500, time.Minute),
		RecipeLimiter:   api.NewRateLimiter(20, time.Hour),
		RecipeImport:    recipeHandler.ImportRecipe,
		ItemsFromRecipe: recipeHandler.AddItemsFromRecipe,
	}
	if depsModifier != nil {
		depsModifier(&deps)
	}

	router := api.NewRouter(deps)
	_, invToken, err := st.CreateInvite(context.Background(), store.CreateInviteInput{
		InviteType: "new_user",
		Role:       "admin",
		CreatedBy:  store.SystemCreatorID,
		TTL:        time.Hour,
	}, time.Now())
	if err != nil {
		t.Fatalf("create bootstrap invite: %v", err)
	}
	return st, router, invToken
}

func doJSON(t *testing.T, handler http.Handler, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if raw, ok := body.(string); ok {
			buf.WriteString(raw)
		} else if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

type redeemedClient struct {
	UserID      string
	DeviceID    string
	DeviceToken string
}

func redeemUser(t *testing.T, router http.Handler, invToken, name, devName string) redeemedClient {
	t.Helper()
	rec := doJSON(t, router, http.MethodPost, "/api/v1/auth/redeem", "", map[string]any{
		"invite_token": invToken,
		"display_name": name,
		"device_name":  devName,
		"platform":     "android",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("redeem %s expected 201, got %d: %s", name, rec.Code, rec.Body.String())
	}
	var out struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		Device struct {
			ID string `json:"id"`
		} `json:"device"`
		DeviceToken string `json:"device_token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return redeemedClient{UserID: out.User.ID, DeviceID: out.Device.ID, DeviceToken: out.DeviceToken}
}

func TestRESTAuthAndSyncEndToEnd(t *testing.T) {
	_, router, bootstrapInvite := setupTestServerWithDeps(t, nil)

	// 1. Public health & security headers
	rec := doJSON(t, router, http.MethodGet, "/api/v1/health", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("health expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" ||
		rec.Header().Get("Cache-Control") != "no-store" ||
		rec.Header().Get("X-Frame-Options") != "DENY" ||
		rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("unexpected security headers: %v", rec.Header())
	}

	// 2. Protected endpoint without auth -> 401 UNAUTHORIZED
	rec = doJSON(t, router, http.MethodGet, "/api/v1/me", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("me without auth expected 401, got %d", rec.Code)
	}

	// 3. Redeem admin invite
	tomek := redeemUser(t, router, bootstrapInvite, "Tomek", "Pixel 8")

	// 4. Create member invite & redeem as Ania
	rec = doJSON(t, router, http.MethodPost, "/api/v1/invites", tomek.DeviceToken, map[string]any{
		"invite_type": "new_user",
		"role":        "member",
		"ttl_seconds": 3600,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create invite expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var invResp struct {
		Invite struct {
			ID string `json:"id"`
		} `json:"invite"`
		InviteToken string `json:"invite_token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &invResp)
	ania := redeemUser(t, router, invResp.InviteToken, "Ania", "Pixel 8 Ani")

	// 5. Member cannot create admin invite (403 FORBIDDEN)
	rec = doJSON(t, router, http.MethodPost, "/api/v1/invites", ania.DeviceToken, map[string]any{
		"invite_type": "new_user",
		"role":        "admin",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member creating admin invite expected 403, got %d", rec.Code)
	}

	// 6. FCM token PUT / DELETE
	rec = doJSON(t, router, http.MethodPut, "/api/v1/devices/current/fcm-token", ania.DeviceToken, map[string]any{
		"fcm_token": "fcm_abc_123",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("put fcm expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 7. Ania creates a list and shares it with Tomek -> Tomek receives it in /sync
	nowStr := store.FormatTime(time.Now().UTC())
	listID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	itemID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	rec = doJSON(t, router, http.MethodPost, "/api/v1/changes", ania.DeviceToken, map[string]any{
		"mutations": []map[string]any{
			{
				"mutation_id": "11111111-1111-4111-8111-111111111111",
				"type":        "list_upsert",
				"entity_id":   listID,
				"updated_at":  nowStr,
				"payload":     map[string]any{"name": "Zakupy", "sort_order": 0},
			},
			{
				"mutation_id": "22222222-2222-4222-8222-222222222222",
				"type":        "item_upsert",
				"entity_id":   itemID,
				"updated_at":  nowStr,
				"payload":     map[string]any{"list_id": listID, "name": "mleko", "quantity": "2 l", "checked": false},
			},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("post changes expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, router, http.MethodPost, "/api/v1/lists/"+listID+"/members", ania.DeviceToken, map[string]any{
		"user_id": tomek.UserID,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("share list expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = doJSON(t, router, http.MethodGet, "/api/v1/sync?since=0", tomek.DeviceToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("sync expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var syncResp store.SyncDelta
	if err := json.Unmarshal(rec.Body.Bytes(), &syncResp); err != nil {
		t.Fatal(err)
	}
	if syncResp.CurrentVersion != 3 || len(syncResp.Lists) != 2 || len(syncResp.Items) != 1 || len(syncResp.Members) != 2 {
		t.Fatalf("unexpected sync delta: %+v", syncResp)
	}

	// 8. Logout current device -> subsequent call gets 401 TOKEN_REVOKED
	rec = doJSON(t, router, http.MethodPost, "/api/v1/auth/logout", ania.DeviceToken, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("logout expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, router, http.MethodGet, "/api/v1/me", ania.DeviceToken, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("logged out device expected 401, got %d", rec.Code)
	}
	var errEnv api.ErrorEnvelope
	_ = json.Unmarshal(rec.Body.Bytes(), &errEnv)
	if errEnv.Error.Code != "TOKEN_REVOKED" {
		t.Fatalf("expected TOKEN_REVOKED, got %s", errEnv.Error.Code)
	}

	// 9. Recipe import & add items from recipe (including idempotency)
	rec = doJSON(t, router, http.MethodPost, "/api/v1/recipes/import", tomek.DeviceToken, map[string]any{
		"url": "https://www.jadlonomia.com/przepisy/zupa-z-dyni/",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("recipes/import expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	fromRecipePayload := map[string]any{
		"mutation_id": "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee",
		"scale":       1.5,
		"recipe": map[string]any{
			"title":    "Kremowa zupa z pieczonej dyni",
			"servings": 4,
			"ingredients": []map[string]any{
				{"qty": 1, "unit": "kg", "name": "dynia hokkaido", "note": "pokrojona w kostkę", "optional": false},
				{"qty": nil, "unit": nil, "name": "sól i pieprz", "note": "do smaku", "optional": false},
			},
		},
	}
	rec = doJSON(t, router, http.MethodPost, "/api/v1/lists/"+listID+"/items:from-recipe", tomek.DeviceToken, fromRecipePayload)
	if rec.Code != http.StatusCreated {
		t.Fatalf("from-recipe expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var fromResp store.FromRecipeOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &fromResp); err != nil {
		t.Fatal(err)
	}
	if len(fromResp.CreatedItems) != 2 || *fromResp.CreatedItems[0].Quantity != "1.5 kg" || *fromResp.CreatedItems[1].Quantity != "do smaku" {
		t.Fatalf("unexpected created items: %+v", fromResp.CreatedItems)
	}

	rec = doJSON(t, router, http.MethodPost, "/api/v1/lists/"+listID+"/items:from-recipe", tomek.DeviceToken, fromRecipePayload)
	if rec.Code != http.StatusOK {
		t.Fatalf("from-recipe replay expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSecurityIDORAcrossAllEndpoints(t *testing.T) {
	st, router, invA := setupTestServerWithConfig(t, false, nil)
	userA := redeemUser(t, router, invA, "UserA", "PhoneA")

	_, invB, _ := st.CreateInvite(context.Background(), store.CreateInviteInput{
		InviteType: "new_user", Role: "member", CreatedBy: store.SystemCreatorID, TTL: time.Hour,
	}, time.Now())
	userB := redeemUser(t, router, invB, "UserB", "PhoneB")

	// User A creates an invite (should not be visible/deletable by User B)
	rec := doJSON(t, router, http.MethodPost, "/api/v1/invites", userA.DeviceToken, map[string]any{
		"invite_type": "new_user", "role": "member",
	})
	var invAResp struct {
		Invite struct {
			ID string `json:"id"`
		} `json:"invite"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &invAResp)

	// User A creates private list L1 and item I1
	nowStr := store.FormatTime(time.Now().UTC())
	listA := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	itemA := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	rec = doJSON(t, router, http.MethodPost, "/api/v1/changes", userA.DeviceToken, map[string]any{
		"mutations": []map[string]any{
			{
				"mutation_id": "11111111-1111-4111-8111-111111111111",
				"type":        "list_upsert",
				"entity_id":   listA,
				"updated_at":  nowStr,
				"payload":     map[string]any{"name": "Sekretna A", "sort_order": 0},
			},
			{
				"mutation_id": "22222222-2222-4222-8222-222222222222",
				"type":        "item_upsert",
				"entity_id":   itemA,
				"updated_at":  nowStr,
				"payload":     map[string]any{"list_id": listA, "name": "Tajny produkt", "checked": false},
			},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}

	// B cannot see A's list/items or A in /sync
	rec = doJSON(t, router, http.MethodGet, "/api/v1/sync?since=0", userB.DeviceToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	var deltaB store.SyncDelta
	_ = json.Unmarshal(rec.Body.Bytes(), &deltaB)
	if len(deltaB.Lists) != 0 || len(deltaB.Items) != 0 || len(deltaB.Members) != 1 || deltaB.Members[0].ID != userB.UserID {
		t.Fatalf("IDOR in /sync: userB saw %+v", deltaB)
	}

	// B cannot see A in /me
	rec = doJSON(t, router, http.MethodGet, "/api/v1/me", userB.DeviceToken, nil)
	var meB struct {
		Members []store.MemberSummary `json:"members"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &meB)
	if len(meB.Members) != 1 || meB.Members[0].ID != userB.UserID {
		t.Fatalf("IDOR in /me: userB saw %+v", meB.Members)
	}

	// B cannot see A's devices or revoke A's device
	rec = doJSON(t, router, http.MethodGet, "/api/v1/devices", userB.DeviceToken, nil)
	if strings.Contains(rec.Body.String(), userA.DeviceID) {
		t.Fatalf("IDOR in /devices: userB saw userA's device")
	}
	rec = doJSON(t, router, http.MethodDelete, "/api/v1/devices/"+userA.DeviceID, userB.DeviceToken, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("IDOR DELETE /devices expected 403, got %d", rec.Code)
	}

	// B cannot see or delete A's invite
	rec = doJSON(t, router, http.MethodGet, "/api/v1/invites", userB.DeviceToken, nil)
	if strings.Contains(rec.Body.String(), invAResp.Invite.ID) {
		t.Fatalf("IDOR in GET /invites")
	}
	rec = doJSON(t, router, http.MethodDelete, "/api/v1/invites/"+invAResp.Invite.ID, userB.DeviceToken, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("IDOR DELETE /invites expected 403, got %d", rec.Code)
	}

	// B cannot mutate A's list or items via /changes
	rec = doJSON(t, router, http.MethodPost, "/api/v1/changes", userB.DeviceToken, map[string]any{
		"mutations": []map[string]any{
			{
				"mutation_id": "33333333-3333-4333-8333-333333333333",
				"type":        "list_upsert",
				"entity_id":   listA,
				"updated_at":  store.FormatTime(time.Now().UTC().Add(time.Second)),
				"payload":     map[string]any{"name": "Zhakowana", "sort_order": 0},
			},
			{
				"mutation_id": "44444444-4444-4444-8444-444444444444",
				"type":        "item_upsert",
				"entity_id":   itemA,
				"updated_at":  store.FormatTime(time.Now().UTC().Add(time.Second)),
				"payload":     map[string]any{"list_id": listA, "name": "Hacked", "checked": true},
			},
			{
				"mutation_id": "55555555-5555-4555-8555-555555555555",
				"type":        "list_delete",
				"entity_id":   listA,
				"updated_at":  store.FormatTime(time.Now().UTC().Add(time.Second)),
				"payload":     map[string]any{},
			},
			{
				"mutation_id": "66666666-6666-4666-8666-666666666666",
				"type":        "item_delete",
				"entity_id":   itemA,
				"updated_at":  store.FormatTime(time.Now().UTC().Add(time.Second)),
				"payload":     map[string]any{"list_id": listA},
			},
		},
	})
	var chResp struct {
		Results []store.MutationResult `json:"results"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &chResp)
	for i, res := range chResp.Results {
		if res.Status != "rejected" || res.Error == nil || res.Error.Code != "FORBIDDEN" {
			t.Fatalf("IDOR /changes mut %d expected rejected FORBIDDEN, got %+v", i, res)
		}
	}

	// B cannot add items from recipe or add members to A's list
	rec = doJSON(t, router, http.MethodPost, "/api/v1/lists/"+listA+"/items:from-recipe", userB.DeviceToken, map[string]any{
		"scale": 1.0,
		"recipe": map[string]any{
			"title":       "Test",
			"ingredients": []map[string]any{{"name": "cukier"}},
		},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("IDOR :from-recipe expected 403, got %d", rec.Code)
	}

	rec = doJSON(t, router, http.MethodPost, "/api/v1/lists/"+listA+"/members", userB.DeviceToken, map[string]any{
		"user_id": userB.UserID,
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("IDOR add-member expected 403, got %d", rec.Code)
	}
}

func TestSecurityStrictJSONLimitsRateLimitAndTrustedProxy(t *testing.T) {
	_, router, inv := setupTestServerWithDeps(t, func(d *api.RouterDeps) {
		d.TrustedProxies = api.ParseTrustedProxies("10.0.0.1/32")
		d.RedeemLimiter = api.NewRateLimiter(10, time.Minute).WithFailureLockout(3, time.Minute)
		d.RecipeLimiter = api.NewRateLimiter(2, time.Hour)
	})

	// 1. Strict JSON rejects unknown fields and trailing data
	rec := doJSON(t, router, http.MethodPost, "/api/v1/auth/redeem", "", `{"invite_token":"x","display_name":"A","device_name":"D","unknown_field":1}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown JSON field expected 400, got %d", rec.Code)
	}
	rec = doJSON(t, router, http.MethodPost, "/api/v1/auth/redeem", "", `{"invite_token":"x","display_name":"A","device_name":"D"}{"extra":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON expected 400, got %d", rec.Code)
	}

	// 2. Oversized body (> 1 MB) returns 413
	huge := `{"invite_token":"` + strings.Repeat("a", (1<<20)+100) + `","display_name":"A","device_name":"D"}`
	rec = doJSON(t, router, http.MethodPost, "/api/v1/auth/redeem", "", huge)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body expected 413, got %d", rec.Code)
	}

	// 3. Failure lockout on /auth/redeem & X-Forwarded-For spoofing ignored from untrusted RemoteAddr
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/redeem", strings.NewReader(`{"invite_token":"bad_tok","display_name":"A","device_name":"D"}`))
		req.RemoteAddr = "198.51.100.10:1234"
		// Attacker tries to spoof X-Forwarded-For to bypass rate limit
		req.Header.Set("X-Forwarded-For", "203.0.113."+string(rune('1'+i)))
		r := httptest.NewRecorder()
		router.ServeHTTP(r, req)
		if r.Code != http.StatusUnauthorized {
			t.Fatalf("bad invite attempt #%d expected 401, got %d", i+1, r.Code)
		}
	}
	// 4th attempt from same untrusted RemoteAddr (even with different XFF!) must be locked out -> 429
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/redeem", strings.NewReader(`{"invite_token":"`+inv+`","display_name":"A","device_name":"D"}`))
	req.RemoteAddr = "198.51.100.10:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.99")
	lockedRec := httptest.NewRecorder()
	router.ServeHTTP(lockedRec, req)
	if lockedRec.Code != http.StatusTooManyRequests || lockedRec.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 429 lockout ignoring spoofed XFF, got %d", lockedRec.Code)
	}

	// Redeem from trusted proxy IP 10.0.0.1 with XFF works and respects recipe import rate limit (2/h)
	goodReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/redeem", strings.NewReader(`{"invite_token":"`+inv+`","display_name":"Tomek","device_name":"Pixel"}`))
	goodReq.RemoteAddr = "10.0.0.1:4444"
	goodReq.Header.Set("X-Forwarded-For", "203.0.113.55")
	goodRec := httptest.NewRecorder()
	router.ServeHTTP(goodRec, goodReq)
	if goodRec.Code != http.StatusCreated {
		t.Fatalf("trusted proxy redeem expected 201, got %d: %s", goodRec.Code, goodRec.Body.String())
	}
	var out struct {
		DeviceToken string `json:"device_token"`
	}
	_ = json.Unmarshal(goodRec.Body.Bytes(), &out)

	for i := 0; i < 2; i++ {
		r := doJSON(t, router, http.MethodPost, "/api/v1/recipes/import", out.DeviceToken, map[string]any{
			"url": "https://www.jadlonomia.com/przepisy/zupa-z-dyni/",
		})
		if r.Code != http.StatusOK {
			t.Fatalf("recipe import #%d expected 200, got %d", i+1, r.Code)
		}
	}
	r3 := doJSON(t, router, http.MethodPost, "/api/v1/recipes/import", out.DeviceToken, map[string]any{
		"url": "https://www.jadlonomia.com/przepisy/zupa-z-dyni/",
	})
	if r3.Code != http.StatusTooManyRequests {
		t.Fatalf("recipe import #3 expected 429, got %d", r3.Code)
	}
}

func TestSharedHouseholdEndToEnd(t *testing.T) {
	st, router, invA := setupTestServerWithDeps(t, nil) // default SharedHousehold = true
	userA := redeemUser(t, router, invA, "Ania", "PhoneA")

	_, invB, _ := st.CreateInvite(context.Background(), store.CreateInviteInput{
		InviteType: "new_user", Role: "member", CreatedBy: store.SystemCreatorID, TTL: time.Hour,
	}, time.Now())
	userB := redeemUser(t, router, invB, "Tomek", "PhoneB")

	// User A creates a list & item without calling /members
	nowStr := store.FormatTime(time.Now().UTC())
	listID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	itemID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	rec := doJSON(t, router, http.MethodPost, "/api/v1/changes", userA.DeviceToken, map[string]any{
		"mutations": []map[string]any{
			{
				"mutation_id": "11111111-1111-4111-8111-111111111111",
				"type":        "list_upsert",
				"entity_id":   listID,
				"updated_at":  nowStr,
				"payload":     map[string]any{"name": "Domowa", "sort_order": 0},
			},
			{
				"mutation_id": "22222222-2222-4222-8222-222222222222",
				"type":        "item_upsert",
				"entity_id":   itemID,
				"updated_at":  nowStr,
				"payload":     map[string]any{"list_id": listID, "name": "kawa", "checked": false},
			},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("changes A expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// User B immediately sees User A in /me and sees User A's list + item in /sync
	rec = doJSON(t, router, http.MethodGet, "/api/v1/me", userB.DeviceToken, nil)
	var meB struct {
		Members []store.MemberSummary `json:"members"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &meB)
	if len(meB.Members) != 2 {
		t.Fatalf("expected 2 household members in /me, got %+v", meB.Members)
	}

	rec = doJSON(t, router, http.MethodGet, "/api/v1/sync?since=0", userB.DeviceToken, nil)
	var deltaB store.SyncDelta
	_ = json.Unmarshal(rec.Body.Bytes(), &deltaB)
	if len(deltaB.Lists) != 2 || len(deltaB.Items) != 1 || len(deltaB.Members) != 2 {
		t.Fatalf("expected userB to receive Zakupy + Domowa (2 lists), 1 item, and 2 members in /sync, got %+v", deltaB)
	}

	// User C joins later -> automatically gets existing lists/items via since=0
	_, invC, _ := st.CreateInvite(context.Background(), store.CreateInviteInput{
		InviteType: "new_user", Role: "member", CreatedBy: store.SystemCreatorID, TTL: time.Hour,
	}, time.Now())
	userC := redeemUser(t, router, invC, "Kasia", "PhoneC")

	rec = doJSON(t, router, http.MethodGet, "/api/v1/sync?since=0", userC.DeviceToken, nil)
	var deltaC store.SyncDelta
	_ = json.Unmarshal(rec.Body.Bytes(), &deltaC)
	if len(deltaC.Lists) != 2 || len(deltaC.Items) != 1 || len(deltaC.Members) != 3 {
		t.Fatalf("expected late userC to receive Zakupy + Domowa and 3 members, got %+v", deltaC)
	}

	// Cannot delete default list Zakupy via API
	rec = doJSON(t, router, http.MethodPost, "/api/v1/changes", userA.DeviceToken, map[string]any{
		"mutations": []map[string]any{
			{
				"mutation_id": "99999999-9999-4999-8999-999999999999",
				"type":        "list_delete",
				"entity_id":   store.DefaultShoppingListID,
				"updated_at":  nowStr,
				"payload":     map[string]any{},
			},
		},
	})
	var delDefaultResp struct {
		Results []store.MutationResult `json:"results"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &delDefaultResp)
	if delDefaultResp.Results[0].Status != "rejected" || delDefaultResp.Results[0].Error == nil || delDefaultResp.Results[0].Error.Code != "FORBIDDEN" {
		t.Fatalf("expected FORBIDDEN on default list delete, got %+v", delDefaultResp.Results[0])
	}
}

func TestPrivateListsEndToEnd(t *testing.T) {
	st, router, invA := setupTestServerWithDeps(t, nil) // SharedHousehold = true
	userA1 := redeemUser(t, router, invA, "Ania", "Ania-Phone")

	// Second device for Ania via link_device
	recLink := doJSON(t, router, http.MethodPost, "/api/v1/invites", userA1.DeviceToken, map[string]any{
		"invite_type": "link_device",
	})
	if recLink.Code != http.StatusCreated {
		t.Fatalf("create link_device invite expected 201, got %d: %s", recLink.Code, recLink.Body.String())
	}
	var linkInv struct {
		InviteToken string `json:"invite_token"`
	}
	_ = json.Unmarshal(recLink.Body.Bytes(), &linkInv)
	userA2 := redeemUser(t, router, linkInv.InviteToken, "", "Ania-Tablet")

	_, invB, _ := st.CreateInvite(context.Background(), store.CreateInviteInput{
		InviteType: "new_user", Role: "member", CreatedBy: store.SystemCreatorID, TTL: time.Hour,
	}, time.Now())
	userB := redeemUser(t, router, invB, "Tomek", "Tomek-Phone")

	nowStr := store.FormatTime(time.Now().UTC())
	privListID := "11111111-1111-4111-8111-111111111111"
	privItemID := "22222222-2222-4222-8222-222222222222"

	// Ania creates a private list + item on Phone
	rec := doJSON(t, router, http.MethodPost, "/api/v1/changes", userA1.DeviceToken, map[string]any{
		"mutations": []map[string]any{
			{
				"mutation_id": "aaaaaaaa-1111-4111-8111-111111111111",
				"type":        "list_upsert",
				"entity_id":   privListID,
				"updated_at":  nowStr,
				"payload":     map[string]any{"name": "Moja tajna", "sort_order": 1, "is_private": true},
			},
			{
				"mutation_id": "bbbbbbbb-2222-4222-8222-222222222222",
				"type":        "item_upsert",
				"entity_id":   privItemID,
				"updated_at":  nowStr,
				"payload":     map[string]any{"list_id": privListID, "name": "czekolada", "checked": false},
			},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("changes expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Ania's second device (Tablet) sees the private list + item
	recSyncA2 := doJSON(t, router, http.MethodGet, "/api/v1/sync?since=0", userA2.DeviceToken, nil)
	var deltaA2 store.SyncDelta
	_ = json.Unmarshal(recSyncA2.Body.Bytes(), &deltaA2)
	if len(deltaA2.Lists) != 2 || len(deltaA2.Items) != 1 {
		t.Fatalf("expected Ania's second device to see Zakupy + private list and 1 item, got lists=%+v items=%+v", deltaA2.Lists, deltaA2.Items)
	}
	var foundPriv bool
	for _, l := range deltaA2.Lists {
		if l.ID == privListID && l.IsPrivate {
			foundPriv = true
		}
	}
	if !foundPriv {
		t.Fatalf("expected IsPrivate=true private list on Ania's Tablet, got %+v", deltaA2.Lists)
	}

	// Tomek MUST NOT see the private list or its item in /sync
	recSyncB := doJSON(t, router, http.MethodGet, "/api/v1/sync?since=0", userB.DeviceToken, nil)
	var deltaB store.SyncDelta
	_ = json.Unmarshal(recSyncB.Body.Bytes(), &deltaB)
	if len(deltaB.Lists) != 1 || deltaB.Lists[0].ID != store.DefaultShoppingListID || len(deltaB.Items) != 0 {
		t.Fatalf("expected Tomek to see only Zakupy and 0 items, got lists=%+v items=%+v", deltaB.Lists, deltaB.Items)
	}

	// Adding Tomek via POST /lists/{id}/members on a private list fails with 403 FORBIDDEN
	recMem := doJSON(t, router, http.MethodPost, "/api/v1/lists/"+privListID+"/members", userA1.DeviceToken, map[string]any{
		"user_id": userB.UserID,
	})
	if recMem.Code != http.StatusForbidden {
		t.Fatalf("expected 403 adding member to private list, got %d: %s", recMem.Code, recMem.Body.String())
	}

	// Late joiner Kasia does not see Ania's private list
	_, invC, _ := st.CreateInvite(context.Background(), store.CreateInviteInput{
		InviteType: "new_user", Role: "member", CreatedBy: store.SystemCreatorID, TTL: time.Hour,
	}, time.Now())
	userC := redeemUser(t, router, invC, "Kasia", "Kasia-Phone")
	recSyncC := doJSON(t, router, http.MethodGet, "/api/v1/sync?since=0", userC.DeviceToken, nil)
	var deltaC store.SyncDelta
	_ = json.Unmarshal(recSyncC.Body.Bytes(), &deltaC)
	if len(deltaC.Lists) != 1 || deltaC.Lists[0].ID != store.DefaultShoppingListID || len(deltaC.Items) != 0 {
		t.Fatalf("expected late joiner Kasia to see only Zakupy, got lists=%+v items=%+v", deltaC.Lists, deltaC.Items)
	}
}
