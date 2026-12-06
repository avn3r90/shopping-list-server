package recipes_test

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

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

func TestValidateRecipeURLAndSSRF(t *testing.T) {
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
			name:     "aniagotuje apex https",
			url:      "https://aniagotuje.pl/przepis/nalesniki",
			wantSite: "aniagotuje.pl",
		},
		{
			name:     "kwestiasmaku https",
			url:      "https://www.kwestiasmaku.com/przepis/tarta-z-jablkami",
			wantSite: "kwestiasmaku.com",
		},
		{
			name:     "rozkoszny https",
			url:      "https://www.rozkoszny.pl/makaron-z-dynia/",
			wantSite: "rozkoszny.pl",
		},
		{
			name:    "http rejected (https only)",
			url:     "http://www.jadlonomia.com/przepisy/zupa-z-dyni/",
			wantErr: recipes.ErrInvalidRecipeURL,
		},
		{
			name:    "ssrf loopback ipv4",
			url:     "https://127.0.0.1/admin",
			wantErr: recipes.ErrInvalidRecipeURL,
		},
		{
			name:    "ssrf metadata ip",
			url:     "https://169.254.169.254/latest/meta-data/",
			wantErr: recipes.ErrInvalidRecipeURL,
		},
		{
			name:    "ssrf tailnet cgnat ip",
			url:     "https://100.64.0.1/",
			wantErr: recipes.ErrInvalidRecipeURL,
		},
		{
			name:    "ssrf loopback ipv6",
			url:     "https://[::1]/",
			wantErr: recipes.ErrInvalidRecipeURL,
		},
		{
			name:    "ssrf file scheme",
			url:     "file:///etc/passwd",
			wantErr: recipes.ErrInvalidRecipeURL,
		},
		{
			name:    "ssrf domain suffix bypass attempt",
			url:     "https://jadlonomia.com.evil.tld/przepisy/foo",
			wantErr: recipes.ErrUnsupportedRecipeSource,
		},
		{
			name:    "ssrf evil subdomain attempt",
			url:     "https://evil.jadlonomia.com/przepisy/foo",
			wantErr: recipes.ErrUnsupportedRecipeSource,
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

func TestIsForbiddenIP(t *testing.T) {
	forbidden := []string{
		"127.0.0.1",
		"169.254.169.254",
		"100.64.0.1",
		"100.100.100.100",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.1",
		"0.0.0.0",
		"::1",
		"fe80::1",
		"fc00::1",
		"::ffff:127.0.0.1",
	}
	for _, s := range forbidden {
		ip := net.ParseIP(s)
		if ip == nil || !recipes.IsForbiddenIP(ip) {
			t.Fatalf("expected IP %s to be forbidden", s)
		}
	}
	if recipes.IsForbiddenIP(net.ParseIP("93.184.216.34")) {
		t.Fatalf("expected public IP 93.184.216.34 to be allowed")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestFetcherSSRFRedirectLimitsAndCache(t *testing.T) {
	// 1. DNS resolution returning internal IP (127.0.0.1 / 169.254.169.254 / 100.64.0.1 / ::1) is blocked by DialContext.
	for _, badIP := range []string{"127.0.0.1", "169.254.169.254", "100.64.0.1", "::1"} {
		f := recipes.NewFetcherWithConfig(recipes.FetcherConfig{
			LookupIP: func(_ context.Context, _ string) ([]net.IPAddr, error) {
				return []net.IPAddr{{IP: net.ParseIP(badIP)}}, nil
			},
		})
		_, err := f.Fetch(context.Background(), "https://www.jadlonomia.com/przepisy/test/")
		if !errors.Is(err, recipes.ErrInvalidRecipeURL) {
			t.Fatalf("expected ErrInvalidRecipeURL when DNS returns %s, got %v", badIP, err)
		}
	}

	// 2. Redirect to internal IP or external domain is rejected.
	redirFetcher := recipes.NewFetcherWithConfig(recipes.FetcherConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"http://127.0.0.1/secret"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    r,
			}, nil
		}),
	})
	if _, err := redirFetcher.Fetch(context.Background(), "https://www.jadlonomia.com/przepisy/test/"); !errors.Is(err, recipes.ErrInvalidRecipeURL) {
		t.Fatalf("expected ErrInvalidRecipeURL on redirect to 127.0.0.1, got %v", err)
	}

	// 3. Non-HTML Content-Type is rejected.
	ctFetcher := recipes.NewFetcherWithConfig(recipes.FetcherConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"hello":"world"}`)),
				Request:    r,
			}, nil
		}),
	})
	if _, err := ctFetcher.Fetch(context.Background(), "https://www.jadlonomia.com/przepisy/test/"); !errors.Is(err, recipes.ErrRecipeParseFailed) {
		t.Fatalf("expected ErrRecipeParseFailed on non-HTML Content-Type, got %v", err)
	}

	// 4. Response exceeding 2 MB limit is rejected.
	bigBody := strings.Repeat("a", recipes.MaxRecipeBodyBytes+100)
	bigFetcher := recipes.NewFetcherWithConfig(recipes.FetcherConfig{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
				Body:       io.NopCloser(strings.NewReader(bigBody)),
				Request:    r,
			}, nil
		}),
	})
	if _, err := bigFetcher.Fetch(context.Background(), "https://www.jadlonomia.com/przepisy/test/"); !errors.Is(err, recipes.ErrRecipeFetchFailed) {
		t.Fatalf("expected ErrRecipeFetchFailed on >2MB response, got %v", err)
	}

	// 5. Cache serves second Fetch without hitting Transport again.
	calls := 0
	htmlDoc := `<html><body><h1>Zupa</h1><h2>Składniki na 2 porcje</h2><ul><li>1 kg dyni</li></ul></body></html>`
	cacheFetcher := recipes.NewFetcherWithConfig(recipes.FetcherConfig{
		CacheTTL: time.Minute,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/html"}},
				Body:       io.NopCloser(strings.NewReader(htmlDoc)),
				Request:    r,
			}, nil
		}),
	})
	for i := 0; i < 2; i++ {
		rec, err := cacheFetcher.Fetch(context.Background(), "https://www.jadlonomia.com/przepisy/zupa/")
		if err != nil || rec.Title != "Zupa" {
			t.Fatalf("fetch #%d failed: %v", i+1, err)
		}
	}
	if calls != 1 {
		t.Fatalf("expected cache hit (1 transport call), got %d", calls)
	}
}

func TestParseIngredientLineTable(t *testing.T) {
	groupDoPodania := "Do podania"

	tests := []struct {
		name    string
		line    string
		inGroup *string
		want    recipes.Ingredient
		wantHdr bool
		wantGrp *string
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

func TestParseKwestiaSmakuAndRozkoszny(t *testing.T) {
	kwestiaSmakuHTML := `<!doctype html>
<html>
<head><meta property="og:image" content="https://www.kwestiasmaku.com/sites/default/files/tarta.jpg"></head>
<body>
  <h1>Tarta z jabłkami</h1>
  <div class="field-name-field-zdjecie"><img src="https://www.kwestiasmaku.com/tarta.jpg"></div>
  <div class="field-name-field-ilosc-porcji">6 porcji</div>
  <div class="field-name-field-skladniki">
    <div class="field-label">Składniki</div>
    <div class="field-items">
      <div class="field-item">
        <div class="wyroznione">Ciasto</div>
        <ul>
          <li>250 g mąki pszennej</li>
          <li>150 g masła</li>
        </ul>
        <div class="wyroznione">Nadzienie:</div>
        <ul>
          <li>4 jabłka</li>
        </ul>
        <p>szczypta cynamonu</p>
      </div>
    </div>
  </div>
  <div class="field-name-field-przygotowanie">
    <p>1. Zagnieść ciasto z 50 g cukru.</p>
  </div>
</body>
</html>`

	recKS, err := recipes.ParseHTML(strings.NewReader(kwestiaSmakuHTML), "https://www.kwestiasmaku.com/przepis/tarta", "kwestiasmaku.com")
	if err != nil {
		t.Fatalf("kwestiasmaku ParseHTML error: %v", err)
	}
	if recKS.SourceSite != "kwestiasmaku.com" || recKS.Title != "Tarta z jabłkami" {
		t.Fatalf("unexpected header: %+v", recKS)
	}
	if !approxEqual(recKS.Servings, floatPtr(6)) {
		t.Fatalf("expected 6 servings, got %v", recKS.Servings)
	}
	if len(recKS.Ingredients) != 4 {
		t.Fatalf("expected 4 ingredients (excluding steps), got %d: %+v", len(recKS.Ingredients), recKS.Ingredients)
	}
	if !strPtrEqual(recKS.Ingredients[0].Group, strPtr("Ciasto")) || !strPtrEqual(recKS.Ingredients[2].Group, strPtr("Nadzienie")) {
		t.Fatalf("unexpected groups: %+v", recKS.Ingredients)
	}

	rozkosznyHTML := `<!doctype html>
<html>
<body>
  <h1>Makaron z pieczoną dynią</h1>
  <p class="has-background"><strong>Makaron z pieczoną dynią</strong><br><em>4 porcje</em><br>Sos<br>500 g dyni piżmowej<br>2 łyżki oliwy</p>
  <p class="has-background">Do podania<br>1 garść pestek dyni<br>sól i pieprz do smaku</p>
  <p class="has-background">1. Upiecz dynię w 200 stopniach.<br>2. Wymieszaj z makaronem.</p>
</body>
</html>`

	recRoz, err := recipes.ParseHTML(strings.NewReader(rozkosznyHTML), "https://www.rozkoszny.pl/makaron-z-dynia/", "rozkoszny.pl")
	if err != nil {
		t.Fatalf("rozkoszny ParseHTML error: %v", err)
	}
	if recRoz.SourceSite != "rozkoszny.pl" || recRoz.Title != "Makaron z pieczoną dynią" {
		t.Fatalf("unexpected header: %+v", recRoz)
	}
	if !approxEqual(recRoz.Servings, floatPtr(4)) {
		t.Fatalf("expected 4 servings, got %v", recRoz.Servings)
	}
	if len(recRoz.Ingredients) != 4 {
		t.Fatalf("expected 4 ingredients (steps ignored), got %d: %+v", len(recRoz.Ingredients), recRoz.Ingredients)
	}
	if !strPtrEqual(recRoz.Ingredients[0].Group, strPtr("Sos")) {
		t.Fatalf("expected group Sos on first item, got %+v", recRoz.Ingredients[0])
	}
	if !strPtrEqual(recRoz.Ingredients[2].Group, strPtr("Do podania")) || !recRoz.Ingredients[2].Optional {
		t.Fatalf("expected optional Do podania item, got %+v", recRoz.Ingredients[2])
	}

	rozkosznyJSONLDHTML := `<!doctype html>
<html>
<head>
<script type="application/ld+json">
{"@context":"https://schema.org","@type":"Recipe","name":"Tosty francuskie","recipeYield":"2 porcje","recipeIngredient":["4 kromki chałki","2 jajka"]}
</script>
</head>
<body><h1>Tosty francuskie</h1></body>
</html>`

	recRozLD, err := recipes.ParseHTML(strings.NewReader(rozkosznyJSONLDHTML), "https://rozkoszny.pl/tosty/", "rozkoszny.pl")
	if err != nil {
		t.Fatalf("rozkoszny JSON-LD fallback error: %v", err)
	}
	if len(recRozLD.Ingredients) != 2 || !approxEqual(recRozLD.Servings, floatPtr(2)) {
		t.Fatalf("unexpected rozkoszny JSON-LD result: %+v", recRozLD)
	}

	rozkosznyRegressionHTML := `<!doctype html>
<html>
<body>
  <h1>Tarta mango (słońce)</h1>
  <p class="has-background has-drop-cap">To jest wstęp artykułu o słonecznej tarcie.<br>Druga linijka wstępu.</p>
  <p class="has-background">Krótki akapit opisowy bez tagu br.</p>
  <p class="has-background"><strong>Tarta mango (słońce)</strong><br><em>tortownica 23 cm</em><br>Spód<br>200 g herbatników<br>80 g masła</p>
  <p class="has-background">Masa<br>2 dojrzałe mango<br>400 ml mleczka kokosowego</p>
  <p class="has-background">Rady/porady<br>Wybierz bardzo dojrzałe mango.<br>Tartę można przechowywać w lodówce.</p>
  <p class="has-background">1. Pokrusz herbatniki.<br>2. Wyłóż tortownicę 23 cm.</p>
</body>
</html>`

	recReg, err := recipes.ParseHTML(strings.NewReader(rozkosznyRegressionHTML), "https://www.rozkoszny.pl/tarta-mango/", "rozkoszny.pl")
	if err != nil {
		t.Fatalf("rozkoszny regression ParseHTML error: %v", err)
	}
	if recReg.Servings != nil {
		t.Fatalf("expected nil servings when <em> contains pan dimension (23 cm), got %v", *recReg.Servings)
	}
	if len(recReg.Ingredients) != 4 {
		t.Fatalf("expected exactly 4 ingredients (no intro, no pan dim, no tips, no steps), got %d: %+v", len(recReg.Ingredients), recReg.Ingredients)
	}
	if !strPtrEqual(recReg.Ingredients[0].Group, strPtr("Spód")) || !strPtrEqual(recReg.Ingredients[1].Group, strPtr("Spód")) {
		t.Fatalf("expected Spód group on first 2 items, got %+v", recReg.Ingredients[:2])
	}
	if !strPtrEqual(recReg.Ingredients[2].Group, strPtr("Masa")) || !strPtrEqual(recReg.Ingredients[3].Group, strPtr("Masa")) {
		t.Fatalf("expected Masa group on last 2 items, got %+v", recReg.Ingredients[2:])
	}
}

func TestParseAniaGotujeMultiGroupAndSeeLink(t *testing.T) {
	kapsalonHTML := `<!doctype html>
<html>
<head>
<script type="application/ld+json">
{"@context":"https://schema.org","@type":"Recipe","name":"Kapsalon domowy","recipeYield":"2 porcje","recipeIngredient":["500 g ziemniaków","400 g piersi z kurczaka","150 g sera gouda","3 łyżki majonezu"]}
</script>
</head>
<body>
  <h1>Kapsalon</h1>
  <div class="post-ingredients-group">
    <div class="post-ingredients-group-header"><strong>Frytki</strong></div>
    <ul class="recipe-ing-list">
      <li><span itemprop="recipeIngredient">500 g ziemniaków <a class="ingredient-see-link" href="#frytki">zobacz</a></span></li>
      <li><span itemprop="recipeIngredient">2 łyżki oleju</span></li>
    </ul>
  </div>
  <div class="post-ingredients-group">
    <div class="ing-header"><strong>Mięso i ser</strong></div>
    <ul class="recipe-ing-list">
      <li><span itemprop="recipeIngredient">400 g piersi z kurczaka</span></li>
      <li><span itemprop="recipeIngredient">150 g sera gouda</span></li>
    </ul>
  </div>
  <div class="post-ingredients-group">
    <div class="post-ingredients-group-header">Sos czosnkowy</div>
    <ul class="recipe-ing-list">
      <li><span itemprop="recipeIngredient">3 łyżki majonezu <a class="ingredient-see-link" href="#sos">zobacz</a></span></li>
      <li><span itemprop="recipeIngredient">2 ząbki czosnku</span></li>
    </ul>
  </div>
</body>
</html>`

	rec, err := recipes.ParseHTML(strings.NewReader(kapsalonHTML), "https://aniagotuje.pl/przepis/kapsalon", "aniagotuje.pl")
	if err != nil {
		t.Fatalf("ParseHTML error: %v", err)
	}
	if rec.Title != "Kapsalon domowy" || !approxEqual(rec.Servings, floatPtr(2)) {
		t.Fatalf("expected JSON-LD metadata (Kapsalon domowy, 2 servings), got %+v", rec)
	}
	if len(rec.Ingredients) != 6 {
		t.Fatalf("expected 6 ingredients across 3 groups, got %d: %+v", len(rec.Ingredients), rec.Ingredients)
	}
	if !strPtrEqual(rec.Ingredients[0].Group, strPtr("Frytki")) || rec.Ingredients[0].Name != "ziemniaków" {
		t.Fatalf("expected Frytki item without 'zobacz' link, got %+v", rec.Ingredients[0])
	}
	if !strPtrEqual(rec.Ingredients[2].Group, strPtr("Mięso i ser")) {
		t.Fatalf("expected Mięso i ser group, got %+v", rec.Ingredients[2])
	}
	if !strPtrEqual(rec.Ingredients[4].Group, strPtr("Sos czosnkowy")) || rec.Ingredients[4].Name != "majonezu" {
		t.Fatalf("expected Sos czosnkowy item without 'zobacz' link, got %+v", rec.Ingredients[4])
	}
}

func TestParseJadlonomiaRecipeCardAndJSONLDFallback(t *testing.T) {
	recipeCardHTML := `<!doctype html>
<html>
<head>
<script type="application/ld+json">
{"@context":"https://schema.org","@type":"Recipe","name":"Tarta czekoladowa z JSON-LD","recipeYield":"8 porcji","recipeIngredient":["200 g herbatników","400 ml mleczka kokosowego"]}
</script>
</head>
<body>
  <h1>Tarta czekoladowa</h1>
  <div id="RecipeCard">
    <h2>Tarta czekoladowa</h2>
    <p>Składniki na 8 porcji</p>
    <p><strong>Spód:</strong></p>
    <ul>
      <li>200 g herbatników (pokruszonych)</li>
      <li>60 g oleju kokosowego</li>
    </ul>
    <p><strong>Krem:</strong></p>
    <ul>
      <li>400 ml mleczka kokosowego</li>
      <li>200 g gorzkiej czekolady</li>
    </ul>
    <h3>Przygotowanie</h3>
    <p>1. Wymieszaj 100 g cukru z kremem.</p>
  </div>
</body>
</html>`

	rec, err := recipes.ParseHTML(strings.NewReader(recipeCardHTML), "https://www.jadlonomia.com/przepisy/tarta-czekoladowa/", "jadlonomia.com")
	if err != nil {
		t.Fatalf("ParseHTML RecipeCard error: %v", err)
	}
	if !approxEqual(rec.Servings, floatPtr(8)) {
		t.Fatalf("expected 8 servings, got %v", rec.Servings)
	}
	if len(rec.Ingredients) != 4 {
		t.Fatalf("expected 4 ingredients (excluding steps), got %d: %+v", len(rec.Ingredients), rec.Ingredients)
	}
	if !strPtrEqual(rec.Ingredients[0].Group, strPtr("Spód")) || !strPtrEqual(rec.Ingredients[0].Note, strPtr("pokruszonych")) {
		t.Fatalf("expected Spód group with note preserved from #RecipeCard, got %+v", rec.Ingredients[0])
	}
	if !strPtrEqual(rec.Ingredients[2].Group, strPtr("Krem")) {
		t.Fatalf("expected Krem group from #RecipeCard, got %+v", rec.Ingredients[2])
	}

	// When #RecipeCard is absent, jadlonomia.com falls back to flat JSON-LD.
	noCardHTML := `<!doctype html>
<html>
<head>
<script type="application/ld+json">
{"@context":"https://schema.org","@type":"Recipe","name":"Zupa krem","recipeYield":"4 porcje","recipeIngredient":["1 kg dyni","500 ml bulionu"]}
</script>
</head>
<body><h1>Zupa krem</h1></body>
</html>`

	recFallback, err := recipes.ParseHTML(strings.NewReader(noCardHTML), "https://www.jadlonomia.com/przepisy/zupa-krem/", "jadlonomia.com")
	if err != nil {
		t.Fatalf("ParseHTML JSON-LD fallback error: %v", err)
	}
	if recFallback.Title != "Zupa krem" || len(recFallback.Ingredients) != 2 {
		t.Fatalf("unexpected JSON-LD fallback result: %+v", recFallback)
	}

	// #RecipeCard without explicit "Składniki:" heading (ul.list-unstyled + Czas przygotowania + <hr> before <p> ingredients).
	noHeadingCardHTML := `<!doctype html>
<html>
<body>
  <h1>Fasolka po meksykańsku</h1>
  <div id="RecipeCard">
    <h2>Fasolka po meksykańsku</h2>
    <ul class="list-unstyled">
      <li>Czas przygotowania: 30 minut</li>
      <li>Porcje: 4 porcje</li>
    </ul>
    <hr>
    <p>2 puszki czerwonej fasoli<br>1 puszka krojonych pomidorów<br>1 łyżeczka wędzonej papryki</p>
    <p><strong>Przygotowanie:</strong></p>
    <p>1. Podsmaż cebulę i dodaj 100 ml wody.</p>
  </div>
</body>
</html>`

	recNoHdr, err := recipes.ParseHTML(strings.NewReader(noHeadingCardHTML), "https://jadlonomia.com/przepisy/fasolka-po-meksykansku/", "jadlonomia.com")
	if err != nil {
		t.Fatalf("ParseHTML RecipeCard without Składniki heading error: %v", err)
	}
	if !approxEqual(recNoHdr.Servings, floatPtr(4)) {
		t.Fatalf("expected 4 servings from ul.list-unstyled, got %v", recNoHdr.Servings)
	}
	if len(recNoHdr.Ingredients) != 3 {
		t.Fatalf("expected 3 ingredients (excluding prep time and steps), got %d: %+v", len(recNoHdr.Ingredients), recNoHdr.Ingredients)
	}
	if recNoHdr.Ingredients[0].Name != "czerwonej fasoli" || recNoHdr.Ingredients[2].Name != "wędzonej papryki" {
		t.Fatalf("unexpected ingredients: %+v", recNoHdr.Ingredients)
	}

	// When an explicit .subtitle with "składniki" appears later, earlier lines are cleared.
	subtitleResetHTML := `<!doctype html>
<html>
<body>
  <h1>Krem z batatów</h1>
  <div id="RecipeCard">
    <ul class="list-unstyled"><li>Czas przygotowania: 25 min</li></ul>
    <hr>
    <p>Krótki opis przed właściwymi składnikami</p>
    <p class="subtitle">Składniki:</p>
    <ul>
      <li>500 g batatów</li>
      <li>400 ml mleka kokosowego</li>
    </ul>
    <p class="subtitle">Wykonanie:</p>
    <p>1. Ugotuj bataty.</p>
  </div>
</body>
</html>`

	recSub, err := recipes.ParseHTML(strings.NewReader(subtitleResetHTML), "https://jadlonomia.com/przepisy/krem-z-batatow/", "jadlonomia.com")
	if err != nil {
		t.Fatalf("ParseHTML .subtitle reset error: %v", err)
	}
	if len(recSub.Ingredients) != 2 || recSub.Ingredients[0].Name != "batatów" {
		t.Fatalf("expected earlier description cleared at .subtitle Składniki, got %+v", recSub.Ingredients)
	}
}
