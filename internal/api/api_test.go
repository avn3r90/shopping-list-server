package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

func setupTestServer(t *testing.T) (*store.Store, http.Handler, string) {
	t.Helper()
	st, err := store.Open(":memory:")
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
	}, syncSvc)

	router := api.NewRouter(api.RouterDeps{
		Store:           st,
		SyncService:     syncSvc,
		RedeemLimiter:   api.NewRateLimiter(100, time.Minute),
		RecipeImport:    recipeHandler.ImportRecipe,
		ItemsFromRecipe: recipeHandler.AddItemsFromRecipe,
	})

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
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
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

func TestRESTAuthAndSyncEndToEnd(t *testing.T) {
	_, router, bootstrapInvite := setupTestServer(t)

	// 1. Public health
	rec := doJSON(t, router, http.MethodGet, "/api/v1/health", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("health expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Protected endpoint without auth -> 401 UNAUTHORIZED
	rec = doJSON(t, router, http.MethodGet, "/api/v1/me", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("me without auth expected 401, got %d", rec.Code)
	}

	// 3. Redeem admin invite
	rec = doJSON(t, router, http.MethodPost, "/api/v1/auth/redeem", "", map[string]any{
		"invite_token": bootstrapInvite,
		"display_name": "Tomek",
		"device_name":  "Pixel 8",
		"platform":     "android",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("redeem expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var redeemResp struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		Device struct {
			ID string `json:"id"`
		} `json:"device"`
		DeviceToken string `json:"device_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &redeemResp); err != nil {
		t.Fatal(err)
	}
	adminTok := redeemResp.DeviceToken

	// 4. Create member invite & redeem as Ania
	rec = doJSON(t, router, http.MethodPost, "/api/v1/invites", adminTok, map[string]any{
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

	rec = doJSON(t, router, http.MethodPost, "/api/v1/auth/redeem", "", map[string]any{
		"invite_token": invResp.InviteToken,
		"display_name": "Ania",
		"device_name":  "Pixel 8 Ani",
		"platform":     "android",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("redeem Ania expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var aniaRedeem struct {
		Device struct {
			ID string `json:"id"`
		} `json:"device"`
		DeviceToken string `json:"device_token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &aniaRedeem)
	aniaTok := aniaRedeem.DeviceToken

	// 5. Member cannot create admin invite (403 FORBIDDEN)
	rec = doJSON(t, router, http.MethodPost, "/api/v1/invites", aniaTok, map[string]any{
		"invite_type": "new_user",
		"role":        "admin",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member creating admin invite expected 403, got %d", rec.Code)
	}

	// 6. FCM token PUT / DELETE
	rec = doJSON(t, router, http.MethodPut, "/api/v1/devices/current/fcm-token", aniaTok, map[string]any{
		"fcm_token": "fcm_abc_123",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("put fcm expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, router, http.MethodGet, "/api/v1/me", aniaTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("me expected 200, got %d", rec.Code)
	}

	// 7. Push changes & pull sync
	nowStr := store.FormatTime(time.Now().UTC())
	listID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	itemID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	rec = doJSON(t, router, http.MethodPost, "/api/v1/changes", aniaTok, map[string]any{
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

	rec = doJSON(t, router, http.MethodGet, "/api/v1/sync?since=0", adminTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("sync expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var syncResp store.SyncDelta
	if err := json.Unmarshal(rec.Body.Bytes(), &syncResp); err != nil {
		t.Fatal(err)
	}
	if syncResp.CurrentVersion != 2 || len(syncResp.Lists) != 1 || len(syncResp.Items) != 1 || len(syncResp.Members) != 2 {
		t.Fatalf("unexpected sync delta: %+v", syncResp)
	}

	// 8. Admin revokes Ania's device -> subsequent call gets 401 TOKEN_REVOKED
	rec = doJSON(t, router, http.MethodDelete, "/api/v1/devices/"+aniaRedeem.Device.ID, adminTok, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("revoke device expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, router, http.MethodGet, "/api/v1/me", aniaTok, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked device expected 401, got %d", rec.Code)
	}
	var errEnv api.ErrorEnvelope
	_ = json.Unmarshal(rec.Body.Bytes(), &errEnv)
	if errEnv.Error.Code != "TOKEN_REVOKED" {
		t.Fatalf("expected TOKEN_REVOKED, got %s", errEnv.Error.Code)
	}

	// 9. Recipe import & add items from recipe (including idempotency)
	rec = doJSON(t, router, http.MethodPost, "/api/v1/recipes/import", adminTok, map[string]any{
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
	rec = doJSON(t, router, http.MethodPost, "/api/v1/lists/"+listID+"/items:from-recipe", adminTok, fromRecipePayload)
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

	// Replay with same mutation_id -> 200 OK without duplicating items
	rec = doJSON(t, router, http.MethodPost, "/api/v1/lists/"+listID+"/items:from-recipe", adminTok, fromRecipePayload)
	if rec.Code != http.StatusOK {
		t.Fatalf("from-recipe replay expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}
