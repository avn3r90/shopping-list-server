package api

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"

	"shoplist-server/internal/recipes"
	"shoplist-server/internal/store"
	"shoplist-server/internal/sync"
)

type RecipeFetcher interface {
	Fetch(ctx context.Context, rawURL string) (*recipes.RecipeImport, error)
}

type RecipeHandler struct {
	fetcher RecipeFetcher
	syncSvc *sync.Service
}

func NewRecipeHandler(fetcher RecipeFetcher, syncSvc *sync.Service) *RecipeHandler {
	return &RecipeHandler{fetcher: fetcher, syncSvc: syncSvc}
}

type importRecipeRequest struct {
	URL string `json:"url"`
}

func (h *RecipeHandler) ImportRecipe(w http.ResponseWriter, r *http.Request) {
	var req importRecipeRequest
	if err := decodeJSONLoose(r, &req); err != nil {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid JSON request body.", nil)
		return
	}
	if strings.TrimSpace(req.URL) == "" {
		WriteError(w, r, http.StatusBadRequest, "INVALID_RECIPE_URL", "Field 'url' is required.", nil)
		return
	}

	res, err := h.fetcher.Fetch(r.Context(), req.URL)
	if err != nil {
		switch {
		case errors.Is(err, recipes.ErrInvalidRecipeURL):
			WriteError(w, r, http.StatusBadRequest, "INVALID_RECIPE_URL", err.Error(), nil)
		case errors.Is(err, recipes.ErrUnsupportedRecipeSource):
			WriteError(w, r, http.StatusUnprocessableEntity, "UNSUPPORTED_RECIPE_SOURCE", err.Error(), nil)
		case errors.Is(err, recipes.ErrRecipeParseFailed):
			WriteError(w, r, http.StatusUnprocessableEntity, "RECIPE_PARSE_FAILED", err.Error(), nil)
		case errors.Is(err, recipes.ErrRecipeFetchFailed):
			WriteError(w, r, http.StatusBadGateway, "RECIPE_FETCH_FAILED", err.Error(), nil)
		default:
			WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Recipe import failed.", nil)
		}
		return
	}

	WriteJSON(w, http.StatusOK, res)
}

type fromRecipeRequest struct {
	MutationID string `json:"mutation_id"`
	Scale      float64 `json:"scale"`
	Recipe     struct {
		Title       string               `json:"title"`
		Servings    *float64             `json:"servings"`
		Ingredients []recipes.Ingredient `json:"ingredients"`
	} `json:"recipe"`
}

func (h *RecipeHandler) AddItemsFromRecipe(w http.ResponseWriter, r *http.Request) {
	auth, _ := AuthFromContext(r.Context())
	listID := r.PathValue("id")
	if !store.IsValidUUID(listID) {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "List id must be a valid UUID.", nil)
		return
	}

	var req fromRecipeRequest
	if err := decodeJSONLoose(r, &req); err != nil {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid JSON request body.", nil)
		return
	}

	if req.MutationID != "" && !store.IsValidUUID(req.MutationID) {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "mutation_id must be a valid UUID.", nil)
		return
	}
	if math.IsNaN(req.Scale) || math.IsInf(req.Scale, 0) || req.Scale < 0.05 || req.Scale > 100 {
		WriteError(w, r, http.StatusBadRequest, "INVALID_SCALE", "scale must be between 0.05 and 100.", nil)
		return
	}
	if len(req.Recipe.Ingredients) == 0 {
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "recipe.ingredients must be non-empty.", nil)
		return
	}

	items := make([]store.RecipeItemInput, 0, len(req.Recipe.Ingredients))
	for _, ing := range req.Recipe.Ingredients {
		name := strings.TrimSpace(ing.Name)
		if n := len([]rune(name)); n < 1 || n > 160 {
			WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "ingredient name must be 1..160 characters.", nil)
			return
		}
		qtyStr := formatScaledQuantity(ing, req.Scale)
		items = append(items, store.RecipeItemInput{
			Name:     name,
			Quantity: qtyStr,
		})
	}

	out, err := h.syncSvc.AddItemsFromRecipe(r.Context(), listID, auth.User.ID, auth.Device.ID, req.MutationID, items)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrListNotFound):
			WriteError(w, r, http.StatusNotFound, "NOT_FOUND", "Target shopping list does not exist.", nil)
		case errors.Is(err, store.ErrListDeleted):
			WriteError(w, r, http.StatusConflict, "LIST_DELETED", "Target shopping list has been deleted.", nil)
		default:
			WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to add items from recipe.", nil)
		}
		return
	}

	status := http.StatusCreated
	if out.Replayed {
		status = http.StatusOK
	}
	WriteJSON(w, status, out)
}

func formatScaledQuantity(ing recipes.Ingredient, scale float64) *string {
	if ing.Qty == nil {
		if ing.Note != nil {
			n := strings.TrimSpace(*ing.Note)
			if n != "" {
				return &n
			}
		}
		return nil
	}
	scaled := math.Round((*ing.Qty*scale)*100) / 100
	numStr := strconv.FormatFloat(scaled, 'f', -1, 64)
	if ing.Unit != nil && strings.TrimSpace(*ing.Unit) != "" {
		s := numStr + " " + strings.TrimSpace(*ing.Unit)
		return &s
	}
	return &numStr
}
