package recipes_test

import (
	"errors"
	"math"
	"strings"
	"testing"

	"shoplist-server/internal/recipes"
)

func floatPtr(v float64) *float64 { return &v }
func strPtr(s string) *string    { return &s }

func approxEqual(a, b *float64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return math.Abs(*a-*b) < 0.01
}

func strPtrEqual(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func TestValidateRecipeURL(t *testing.T) {
	tests := []struct {
		name     string
		url      string
		wantSite string
		wantErr  error
	}{
		{
			name:     "jadlonomia https",
			url:      "https://www.jadlonomia.com/przepisy/zupa-z-dyni/",
			wantSite: "jadlonomia.com",
		},
		{
			name:     "aniagotuje apex",
			url:      "https://aniagotuje.pl/przepis/nalesniki",
			wantSite: "aniagotuje.pl",
		},
		{
			name:    "ssrf loopback ip",
			url:     "http://127.0.0.1/admin",
			wantErr: recipes.ErrInvalidRecipeURL,
		},
		{
			name:    "ssrf file scheme",
			url:     "file:///etc/passwd",
			wantErr: recipes.ErrInvalidRecipeURL,
		},
		{
			name:    "unsupported external domain",
			url:     "https://example.com/recipe",
			wantErr: recipes.ErrUnsupportedRecipeSource,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, site, err := recipes.ValidateRecipeURL(tc.url)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected error %v, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if site != tc.wantSite {
				t.Fatalf("expected site %q, got %q", tc.wantSite, site)
			}
		})
	}
}

func TestParseIngredientLineTable(t *testing.T) {
	groupDoPodania := "Do podania"

	tests := []struct {
		name     string
		line     string
		inGroup  *string
		want     recipes.Ingredient
		wantHdr  bool
		wantGrp  *string
	}{
		{
			name: "standard weight and parenthetical note",
			line: "1 kg dyni hokkaido (pokrojonej w kostkę)",
			want: recipes.Ingredient{
				Qty: floatPtr(1), Unit: strPtr("kg"), Name: "dyni hokkaido", Note: strPtr("pokrojonej w kostkę"),
			},
		},
		{
			name: "unicode fraction half",
			line: "½ łyżeczki płatków chili",
			want: recipes.Ingredient{
				Qty: floatPtr(0.5), Unit: strPtr("łyżeczki"), Name: "płatków chili",
			},
		},
		{
			name: "mixed unicode fraction",
			line: "1½ szklanki mąki pszennej",
			want: recipes.Ingredient{
				Qty: floatPtr(1.5), Unit: strPtr("szklanki"), Name: "mąki pszennej",
			},
		},
		{
			name: "range of quantities",
			line: "2–3 ząbki czosnku",
			want: recipes.Ingredient{
				Qty: floatPtr(2), Unit: strPtr("ząbki"), Name: "czosnku", Note: strPtr("2–3 ząbki"),
			},
		},
		{
			name: "no numeric quantity do smaku",
			line: "sól i świeżo mielony pieprz do smaku",
			want: recipes.Ingredient{
				Qty: nil, Unit: nil, Name: "sól i świeżo mielony pieprz", Note: strPtr("do smaku"),
			},
		},
		{
			name: "szczypta without number",
			line: "szczypta gałki muszkatołowej",
			want: recipes.Ingredient{
				Qty: nil, Unit: nil, Name: "szczypta gałki muszkatołowej",
			},
		},
		{
			name: "optional flag marker",
			line: "2 łyżki prażonego sezamu (opcjonalnie)",
			want: recipes.Ingredient{
				Qty: floatPtr(2), Unit: strPtr("łyżki"), Name: "prażonego sezamu", Optional: true,
			},
		},
		{
			name:    "section header do podania",
			line:    "Do podania:",
			wantHdr: true,
			wantGrp: strPtr("Do podania"),
		},
		{
			name:    "item inside do podania group is optional",
			line:    "1 garść świeżej kolendry",
			inGroup: &groupDoPodania,
			want: recipes.Ingredient{
				Qty: floatPtr(1), Unit: strPtr("garść"), Name: "świeżej kolendry", Optional: true, Group: strPtr("Do podania"),
			},
			wantGrp: strPtr("Do podania"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, grp, isHdr := recipes.ParseIngredientLine(tc.line, tc.inGroup)
			if isHdr != tc.wantHdr {
				t.Fatalf("isHeader mismatch: got %v, want %v", isHdr, tc.wantHdr)
			}
			if !strPtrEqual(grp, tc.wantGrp) {
				t.Fatalf("group mismatch: got %v, want %v", grp, tc.wantGrp)
			}
			if isHdr {
				return
			}
			if !approxEqual(got.Qty, tc.want.Qty) {
				t.Fatalf("qty mismatch: got %v, want %v", got.Qty, tc.want.Qty)
			}
			if !strPtrEqual(got.Unit, tc.want.Unit) {
				t.Fatalf("unit mismatch: got %v, want %v", got.Unit, tc.want.Unit)
			}
			if got.Name != tc.want.Name {
				t.Fatalf("name mismatch: got %q, want %q", got.Name, tc.want.Name)
			}
			if !strPtrEqual(got.Note, tc.want.Note) {
				t.Fatalf("note mismatch: got %v, want %v", got.Note, tc.want.Note)
			}
			if got.Optional != tc.want.Optional {
				t.Fatalf("optional mismatch: got %v, want %v", got.Optional, tc.want.Optional)
			}
			if !strPtrEqual(got.Group, tc.want.Group) {
				t.Fatalf("item group mismatch: got %v, want %v", got.Group, tc.want.Group)
			}
		})
	}
}

func TestParseHTMLTableRealExamples(t *testing.T) {
	jsonLDHTML := `<!doctype html>
<html>
<head>
  <title>Kremowa zupa z dyni - Jadłonomia</title>
  <script type="application/ld+json">
  {
    "@context": "https://schema.org",
    "@graph": [
      {
        "@type": "Recipe",
        "name": "Kremowa zupa z pieczonej dyni",
        "recipeYield": ["4 porcje"],
        "recipeIngredient": [
          "1 kg dyni hokkaido (pokrojonej w kostkę)",
          "400 ml mleka kokosowego",
          "Do podania:",
          "½ łyżeczki płatków chili, opcjonalnie",
          "sól i pieprz do smaku"
        ]
      }
    ]
  }
  </script>
</head>
<body><h1>Kremowa zupa z pieczonej dyni</h1></body>
</html>`

	fallbackHTML := `<!doctype html>
<html>
<head><title>Naleśniki klasyczne</title></head>
<body>
  <article>
    <h1>Naleśniki klasyczne</h1>
    <h2>Składniki na 6 porcji</h2>
    <p>Ciasto:</p>
    <ul>
      <li>1½ szklanki mąki pszennej</li>
      <li>2 jajka</li>
      <li>250 ml mleka</li>
      <li>szczypta soli</li>
    </ul>
    <h4>Do podania:</h4>
    <ul>
      <li>2-3 łyżki dżemu truskawkowego (opcjonalnie)</li>
    </ul>
    <h2>Przygotowanie</h2>
    <p>Wymieszaj składniki.</p>
  </article>
</body>
</html>`

	aniagotujeClassHTML := `<!doctype html>
<html>
<head><title>Placki ziemniaczane</title></head>
<body>
  <h1>Placki ziemniaczane</h1>
  <div class="recipe-ing-list">
    <h3>Składniki na 4 porcje</h3>
    <ul>
      <li>1 kg ziemniaków</li>
      <li>1 cebula</li>
      <li>2 łyżki mąki pszennej</li>
    </ul>
    <p><strong>Do podania:</strong></p>
    <ul>
      <li>śmietana do smaku</li>
    </ul>
  </div>
</body>
</html>`

	tests := []struct {
		name         string
		html         string
		site         string
		wantTitle    string
		wantServings *float64
		wantCount    int
	}{
		{
			name:         "JSON-LD Recipe in @graph",
			html:         jsonLDHTML,
			site:         "jadlonomia.com",
			wantTitle:    "Kremowa zupa z pieczonej dyni",
			wantServings: floatPtr(4),
			wantCount:    4,
		},
		{
			name:         "HTML fallback with Składniki na N porcji",
			html:         fallbackHTML,
			site:         "aniagotuje.pl",
			wantTitle:    "Naleśniki klasyczne",
			wantServings: floatPtr(6),
			wantCount:    5,
		},
		{
			name:         "HTML fallback with .recipe-ing-list container",
			html:         aniagotujeClassHTML,
			site:         "aniagotuje.pl",
			wantTitle:    "Placki ziemniaczane",
			wantServings: floatPtr(4),
			wantCount:    4,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec, err := recipes.ParseHTML(strings.NewReader(tc.html), "https://"+tc.site+"/test", tc.site)
			if err != nil {
				t.Fatalf("ParseHTML error: %v", err)
			}
			if rec.Title != tc.wantTitle {
				t.Fatalf("title got %q, want %q", rec.Title, tc.wantTitle)
			}
			if !approxEqual(rec.Servings, tc.wantServings) {
				t.Fatalf("servings got %v, want %v", rec.Servings, tc.wantServings)
			}
			if len(rec.Ingredients) != tc.wantCount {
				t.Fatalf("ingredients count got %d, want %d: %+v", len(rec.Ingredients), tc.wantCount, rec.Ingredients)
			}
		})
	}
}
