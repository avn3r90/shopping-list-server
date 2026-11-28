package recipes

import "errors"

var (
	ErrInvalidRecipeURL        = errors.New("invalid recipe url")
	ErrUnsupportedRecipeSource = errors.New("unsupported recipe source")
	ErrRecipeFetchFailed       = errors.New("recipe fetch failed")
	ErrRecipeParseFailed       = errors.New("recipe parse failed")
)

// Ingredient represents a structured recipe ingredient suitable for client-side scaling.
type Ingredient struct {
	Qty      *float64 `json:"qty"`
	Unit     *string  `json:"unit"`
	Name     string   `json:"name"`
	Note     *string  `json:"note"`
	Optional bool     `json:"optional"`
	Group    *string  `json:"group"`
}

// RecipeImport is the response returned by POST /api/v1/recipes/import.
type RecipeImport struct {
	SourceURL   string       `json:"source_url"`
	SourceSite  string       `json:"source_site"`
	Title       string       `json:"title"`
	Servings    *float64     `json:"servings"`
	Ingredients []Ingredient `json:"ingredients"`
}
