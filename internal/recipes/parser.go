package recipes

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/PuerkitoBio/goquery"
)

var unicodeFractions = map[rune]float64{
	'½': 0.5,
	'⅓': 1.0 / 3.0,
	'⅔': 2.0 / 3.0,
	'¼': 0.25,
	'¾': 0.75,
	'⅕': 0.2,
	'⅖': 0.4,
	'⅗': 0.6,
	'⅘': 0.8,
	'⅙': 1.0 / 6.0,
	'⅚': 5.0 / 6.0,
	'⅛': 0.125,
	'⅜': 0.375,
	'⅝': 0.625,
	'⅞': 0.875,
}

var knownUnits = map[string]struct{}{
	"g": {}, "kg": {}, "dag": {}, "dkg": {}, "mg": {},
	"ml": {}, "l": {}, "litr": {}, "litra": {}, "litry": {}, "litrów": {},
	"łyżka": {}, "łyżki": {}, "łyżek": {},
	"łyżeczka": {}, "łyżeczki": {}, "łyżeczek": {},
	"szklanka": {}, "szklanki": {}, "szklanek": {}, "szkl": {}, "szkl.": {},
	"szt": {}, "szt.": {}, "sztuka": {}, "sztuki": {}, "sztuk": {},
	"op": {}, "op.": {}, "opakowanie": {}, "opakowania": {}, "opakowań": {},
	"puszka": {}, "puszki": {}, "puszek": {},
	"słoik": {}, "słoiki": {}, "słoików": {},
	"ząbek": {}, "ząbki": {}, "ząbków": {},
	"pęczek": {}, "pęczki": {}, "pęczków": {},
	"garść": {}, "garście": {}, "garści": {},
	"plaster": {}, "plastry": {}, "plastrów": {}, "plasterek": {}, "plasterki": {}, "plasterków": {},
	"kawałek": {}, "kawałki": {}, "kawałków": {},
	"listek": {}, "listki": {}, "listków": {}, "liść": {}, "liście": {}, "liści": {},
	"kropla": {}, "krople": {}, "kropli": {},
	"szczypta": {}, "szczypty": {}, "szczypt": {},
	"kostka": {}, "kostki": {}, "kostek": {},
	"tabliczka": {}, "tabliczki": {}, "tabliczek": {},
	"główka": {}, "główki": {}, "główek": {},
	"gałązka": {}, "gałązki": {}, "gałązek": {},
	"laska": {}, "laski": {}, "lasek": {},
	"porcja": {}, "porcje": {}, "porcji": {},
	"kromka": {}, "kromki": {}, "kromek": {},
}

var (
	servingsHeadingRe = regexp.MustCompile(`(?i)składniki(?:\s+na\s+(?:ok\.\s*)?(\d+(?:[.,]\d+)?))?`)
	numberExtractRe   = regexp.MustCompile(`\d+(?:[.,]\d+)?`)
	optionalMarkerRe  = regexp.MustCompile(`(?i)(?:\(\s*opcjonalnie\s*\)|[,;\-–—]?\s*\bopcjonalnie\b[:\s]*)`)
	parenNoteRe       = regexp.MustCompile(`\s*\(([^)]+)\)\s*`)
	trailingNoteRe    = regexp.MustCompile(`(?i)\s*,\s*(do smaku|do podania|do posypania|do dekoracji|do smażenia|według uznania|wg uznania)\s*$`)
	rangePrefixRe     = regexp.MustCompile(`^(\d+(?:[.,]\d+)?(?:\s*[½⅓⅔¼¾⅕⅖⅗⅘⅙⅚⅛⅜⅝⅞])?|\d+\s+\d+/\d+|\d+/\d+|[½⅓⅔¼¾⅕⅖⅗⅘⅙⅚⅛⅜⅝⅞])\s*(?:[-–—]|do)\s*(\d+(?:[.,]\d+)?(?:\s*[½⅓⅔¼¾⅕⅖⅗⅘⅙⅚⅛⅜⅝⅞])?|\d+\s+\d+/\d+|\d+/\d+|[½⅓⅔¼¾⅕⅖⅗⅘⅙⅚⅛⅜⅝⅞])(?:\s+|$)(.*)$`)
	mixedUnicodeRe    = regexp.MustCompile(`^(\d+)\s*([½⅓⅔¼¾⅕⅖⅗⅘⅙⅚⅛⅜⅝⅞])(?:\s+|$)(.*)$`)
	pureUnicodeRe     = regexp.MustCompile(`^([½⅓⅔¼¾⅕⅖⅗⅘⅙⅚⅛⅜⅝⅞])(?:\s+|$)(.*)$`)
	mixedASCIIFracRe  = regexp.MustCompile(`^(\d+)\s+(\d+)/(\d+)(?:\s+|$)(.*)$`)
	pureASCIIFracRe   = regexp.MustCompile(`^(\d+)/(\d+)(?:\s+|$)(.*)$`)
	decimalPrefixRe     = regexp.MustCompile(`^(\d+(?:[.,]\d+)?)(?:\s+|$)(.*)$`)
	approxPrefixRe      = regexp.MustCompile(`(?i)^(?:ok\.?|około|mniej więcej)\s+`)
	rozkosznyStepRe      = regexp.MustCompile(`^\d+\.\s+`)
	rozkosznyServingsRe  = regexp.MustCompile(`(?i)(?:porcj|osób|osob|kawałk|sztuk|bułk|bułek|słoik|babeczk|naleśnik)`)
	rozkosznySkipBlockRe = regexp.MustCompile(`(?i)^(?:rady\s*/\s*porady|rady|porady|wskazówki|uwagi)\b`)
	rozkosznyPanDimRe    = regexp.MustCompile(`(?i)(?:\bcm\b|\bmm\b|średnic|tortownic|form|blach|keksówk)`)
)

const (
	MaxParsedIngredients = 150
	MaxTitleRunes        = 200
	MaxIngNameRunes      = 160
	MaxIngNoteRunes      = 200
	MaxIngUnitRunes      = 40
	MaxIngGroupRunes     = 80
)

// ParseHTML extracts RecipeImport from HTML using JSON-LD first, falling back to HTML selectors.
func ParseHTML(r io.Reader, sourceURL, sourceSite string) (*RecipeImport, error) {
	doc, err := goquery.NewDocumentFromReader(r)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid HTML: %v", ErrRecipeParseFailed, err)
	}

	switch sourceSite {
	case "kwestiasmaku.com":
		if rec := parseKwestiaSmaku(doc, sourceURL, sourceSite); rec != nil {
			return clampRecipeLimits(rec), nil
		}
	case "aniagotuje.pl":
		if rec := parseAniaGotuje(doc, sourceURL, sourceSite); rec != nil {
			return clampRecipeLimits(rec), nil
		}
	case "jadlonomia.com":
		if rec := parseJadlonomia(doc, sourceURL, sourceSite); rec != nil {
			return clampRecipeLimits(rec), nil
		}
	}
	if rec := parseFromJSONLD(doc, sourceURL, sourceSite); rec != nil {
		return clampRecipeLimits(rec), nil
	}
	if sourceSite == "rozkoszny.pl" {
		if rec := parseRozkoszny(doc, sourceURL, sourceSite); rec != nil {
			return clampRecipeLimits(rec), nil
		}
	}
	if rec := parseFromHTMLBlocks(doc, sourceURL, sourceSite); rec != nil {
		return clampRecipeLimits(rec), nil
	}
	return nil, fmt.Errorf("%w: could not locate recipe title or ingredients", ErrRecipeParseFailed)
}

func clampRecipeLimits(rec *RecipeImport) *RecipeImport {
	rec.Title = truncateRunes(rec.Title, MaxTitleRunes)
	if len(rec.Ingredients) > MaxParsedIngredients {
		rec.Ingredients = rec.Ingredients[:MaxParsedIngredients]
	}
	for i := range rec.Ingredients {
		rec.Ingredients[i].Name = truncateRunes(rec.Ingredients[i].Name, MaxIngNameRunes)
		if rec.Ingredients[i].Note != nil {
			v := truncateRunes(*rec.Ingredients[i].Note, MaxIngNoteRunes)
			rec.Ingredients[i].Note = &v
		}
		if rec.Ingredients[i].Unit != nil {
			v := truncateRunes(*rec.Ingredients[i].Unit, MaxIngUnitRunes)
			rec.Ingredients[i].Unit = &v
		}
		if rec.Ingredients[i].Group != nil {
			v := truncateRunes(*rec.Ingredients[i].Group, MaxIngGroupRunes)
			rec.Ingredients[i].Group = &v
		}
	}
	return rec
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func parseFromJSONLDObject(doc *goquery.Document, cb func(obj map[string]any) bool) {
	doc.Find(`script[type="application/ld+json"]`).EachWithBreak(func(_ int, s *goquery.Selection) bool {
		raw := strings.TrimSpace(s.Text())
		if raw == "" {
			return true
		}
		var data any
		if err := json.Unmarshal([]byte(raw), &data); err != nil {
			return true
		}
		obj := findRecipeObject(data)
		if obj == nil {
			return true
		}
		return cb(obj)
	})
}

func extractJSONLDMetadata(doc *goquery.Document) (title string, servings *float64) {
	parseFromJSONLDObject(doc, func(obj map[string]any) bool {
		if title == "" {
			title = cleanText(extractString(obj["name"]))
		}
		if servings == nil {
			servings = parseServingsValue(obj["recipeYield"])
		}
		return title == "" || servings == nil
	})
	return title, servings
}

func parseFromJSONLD(doc *goquery.Document, sourceURL, sourceSite string) *RecipeImport {
	var found *RecipeImport
	parseFromJSONLDObject(doc, func(obj map[string]any) bool {
		rawIngs := extractStringSlice(obj["recipeIngredient"])
		if len(rawIngs) == 0 {
			rawIngs = extractStringSlice(obj["ingredients"])
		}
		if len(rawIngs) == 0 {
			return true
		}

		title := cleanText(extractString(obj["name"]))
		if title == "" {
			title = extractHTMLTitle(doc)
		}
		servings := parseServingsValue(obj["recipeYield"])
		if servings == nil {
			servings = extractServingsFromHTML(doc)
		}

		ingredients := normalizeIngredientLines(rawIngs)
		if len(ingredients) == 0 {
			return true
		}

		found = &RecipeImport{
			SourceURL:   sourceURL,
			SourceSite:  sourceSite,
			Title:       title,
			Servings:    servings,
			Ingredients: ingredients,
		}
		return false
	})
	return found
}

func findRecipeObject(v any) map[string]any {
	switch x := v.(type) {
	case map[string]any:
		if hasRecipeType(x["@type"]) {
			return x
		}
		if graph, ok := x["@graph"]; ok {
			if found := findRecipeObject(graph); found != nil {
				return found
			}
		}
	case []any:
		for _, elem := range x {
			if found := findRecipeObject(elem); found != nil {
				return found
			}
		}
	}
	return nil
}

func hasRecipeType(t any) bool {
	switch x := t.(type) {
	case string:
		return strings.EqualFold(x, "Recipe") || strings.HasSuffix(strings.ToLower(x), "/recipe")
	case []any:
		for _, elem := range x {
			if hasRecipeType(elem) {
				return true
			}
		}
	}
	return false
}

func extractString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		for _, e := range x {
			if s, ok := e.(string); ok && strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return ""
}

func extractStringSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, elem := range arr {
		if s, ok := elem.(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

func parseServingsValue(v any) *float64 {
	switch x := v.(type) {
	case float64:
		if x > 0 {
			val := roundFloat(x)
			return &val
		}
	case string:
		return parseServingsText(x)
	case []any:
		for _, elem := range x {
			if s := parseServingsValue(elem); s != nil {
				return s
			}
		}
	}
	return nil
}

func parseServingsText(s string) *float64 {
	m := numberExtractRe.FindString(s)
	if m == "" {
		return nil
	}
	m = strings.ReplaceAll(m, ",", ".")
	v, err := strconv.ParseFloat(m, 64)
	if err != nil || v <= 0 {
		return nil
	}
	v = roundFloat(v)
	return &v
}

func extractHTMLTitle(doc *goquery.Document) string {
	if h1 := cleanText(doc.Find("h1").First().Text()); h1 != "" {
		return h1
	}
	return cleanText(doc.Find("title").First().Text())
}

func extractServingsFromHTML(doc *goquery.Document) *float64 {
	var servings *float64
	doc.Find("h2, h3, h4, p, div, span").EachWithBreak(func(_ int, s *goquery.Selection) bool {
		txt := cleanText(s.Text())
		if len(txt) > 120 {
			return true
		}
		if m := servingsHeadingRe.FindStringSubmatch(txt); len(m) == 2 && m[1] != "" {
			servings = parseServingsText(m[1])
			return servings == nil
		}
		return true
	})
	return servings
}

func parseFromHTMLBlocks(doc *goquery.Document, sourceURL, sourceSite string) *RecipeImport {
	title := extractHTMLTitle(doc)
	if title == "" {
		return nil
	}

	var servings *float64
	var rawLines []string

	// Strategy A: Find specific ingredient container classes (aniagotuje.pl / jadlonomia.com / WPRM).
	containerSelectors := []string{
		".recipe-ing-list",
		".ingredients",
		".recipe-ingredients",
		".wprm-recipe-ingredients-container",
		"[itemprop='recipeIngredient']",
	}
	for _, sel := range containerSelectors {
		cont := doc.Find(sel)
		if cont.Length() == 0 {
			continue
		}
		if sel == "[itemprop='recipeIngredient']" {
			cont.Each(func(_ int, item *goquery.Selection) {
				if t := cleanText(item.Text()); t != "" {
					rawLines = append(rawLines, t)
				}
			})
		} else {
			rawLines = collectLinesFromContainer(cont.First(), &servings)
		}
		if len(rawLines) > 0 {
			break
		}
	}

	// Strategy B: Find a heading containing "Składniki" (e.g. "Składniki na 4 porcje") and walk siblings.
	if len(rawLines) == 0 {
		doc.Find("h2, h3, h4, p, strong").EachWithBreak(func(_ int, h *goquery.Selection) bool {
			txt := cleanText(h.Text())
			if len(txt) > 100 || !strings.Contains(strings.ToLower(txt), "składniki") {
				return true
			}
			if m := servingsHeadingRe.FindStringSubmatch(txt); len(m) == 2 && m[1] != "" {
				servings = parseServingsText(m[1])
			}
			// Walk sibling elements until next major heading.
			for sib := h.Next(); sib.Length() > 0; sib = sib.Next() {
				tag := goquery.NodeName(sib)
				sibText := cleanText(sib.Text())
				if sibText == "" {
					continue
				}
				lower := strings.ToLower(sibText)
				if (tag == "h2" || tag == "h3") && (strings.Contains(lower, "przygotowanie") ||
					strings.Contains(lower, "wykonanie") ||
					strings.Contains(lower, "sposób") ||
					strings.Contains(lower, "instrukcj")) {
					break
				}
				if tag == "ul" || tag == "ol" {
					sib.Find("li").Each(func(_ int, li *goquery.Selection) {
						if t := cleanText(li.Text()); t != "" {
							rawLines = append(rawLines, t)
						}
					})
				} else if tag == "p" || tag == "h3" || tag == "h4" || tag == "strong" || tag == "div" {
					if sib.Find("li").Length() > 0 {
						rawLines = append(rawLines, collectLinesFromContainer(sib, &servings)...)
					} else if strings.HasSuffix(sibText, ":") || isLikelyGroupHeading(sibText) {
						rawLines = append(rawLines, ensureColon(sibText))
					} else if tag == "p" && len(sibText) < 120 {
						// Some blogs put each ingredient in a <p> or separated by <br>
						htmlFrag, _ := sib.Html()
						for _, part := range splitBR(htmlFrag) {
							if p := cleanText(stripTags(part)); p != "" {
								rawLines = append(rawLines, p)
							}
						}
					}
				}
			}
			return len(rawLines) == 0
		})
	}

	if servings == nil {
		servings = extractServingsFromHTML(doc)
	}

	ingredients := normalizeIngredientLines(rawLines)
	if len(ingredients) == 0 {
		return nil
	}

	return &RecipeImport{
		SourceURL:   sourceURL,
		SourceSite:  sourceSite,
		Title:       title,
		Servings:    servings,
		Ingredients: ingredients,
	}
}

func parseJadlonomia(doc *goquery.Document, sourceURL, sourceSite string) *RecipeImport {
	card := doc.Find("#RecipeCard").First()
	if card.Length() == 0 {
		return nil
	}

	title, servings := extractJSONLDMetadata(doc)
	if title == "" {
		if h := cleanText(card.Find("h2, h1, .recipe-title").First().Text()); h != "" {
			title = h
		} else {
			title = extractHTMLTitle(doc)
		}
	}
	if title == "" {
		return nil
	}

	var rawLines []string
	if ingCont := card.Find(".ingredients, .recipe-ingredients").First(); ingCont.Length() > 0 {
		rawLines = collectLinesFromContainer(ingCont, &servings)
	} else {
		htmlTitle := extractHTMLTitle(doc)
		collecting := false
		collectJadlonomiaLines(card, title, htmlTitle, &servings, &rawLines, &collecting)
	}

	if servings == nil {
		servings = extractServingsFromHTML(doc)
	}

	ingredients := normalizeIngredientLines(rawLines)
	if len(ingredients) == 0 {
		return nil
	}

	return &RecipeImport{
		SourceURL:   sourceURL,
		SourceSite:  sourceSite,
		Title:       title,
		Servings:    servings,
		Ingredients: ingredients,
	}
}

func collectJadlonomiaLines(sel *goquery.Selection, title, htmlTitle string, servings **float64, lines *[]string, collecting *bool) bool {
	if sel.HasClass("instructions") || sel.HasClass("recipe-instructions") || sel.HasClass("directions") || sel.HasClass("steps") {
		return true
	}
	tag := goquery.NodeName(sel)
	txt := cleanText(sel.Text())
	lower := strings.ToLower(txt)
	isTitle := strings.EqualFold(txt, title) || (htmlTitle != "" && strings.EqualFold(txt, htmlTitle))

	if sel.HasClass("subtitle") {
		if strings.Contains(lower, "przygotowanie") ||
			strings.Contains(lower, "wykonanie") ||
			strings.Contains(lower, "sposób") ||
			strings.Contains(lower, "instrukcj") {
			return true
		}
		if strings.Contains(lower, "składniki") {
			*lines = (*lines)[:0]
			*collecting = true
			if m := servingsHeadingRe.FindStringSubmatch(txt); len(m) == 2 && m[1] != "" {
				if *servings == nil {
					*servings = parseServingsText(m[1])
				}
			}
			return false
		}
	}

	switch tag {
	case "hr":
		*collecting = true
		return false
	case "h2", "h3", "h4", "h5":
		if strings.Contains(lower, "przygotowanie") ||
			strings.Contains(lower, "wykonanie") ||
			strings.Contains(lower, "sposób") ||
			strings.Contains(lower, "instrukcj") {
			return true
		}
		if strings.Contains(lower, "składniki") {
			*lines = (*lines)[:0]
			*collecting = true
			if m := servingsHeadingRe.FindStringSubmatch(txt); len(m) == 2 && m[1] != "" {
				if *servings == nil {
					*servings = parseServingsText(m[1])
				}
			}
			return false
		}
		if txt != "" && !isTitle && len([]rune(txt)) <= 80 {
			*lines = append(*lines, ensureColon(txt))
		}
	case "ul", "ol":
		if sel.HasClass("list-unstyled") || strings.Contains(lower, "czas przygotowania") {
			if *servings == nil {
				sel.Find("li").EachWithBreak(func(_ int, li *goquery.Selection) bool {
					liTxt := cleanText(li.Text())
					if rozkosznyServingsRe.MatchString(liTxt) {
						if parsed := parseServingsText(liTxt); parsed != nil {
							*servings = parsed
							return false
						}
					}
					return true
				})
			}
			*collecting = true
			return false
		}
		sel.Find("li").Each(func(_ int, li *goquery.Selection) {
			if t := cleanText(li.Text()); t != "" {
				*lines = append(*lines, t)
			}
		})
	case "p":
		if txt == "" {
			return false
		}
		if (strings.Contains(lower, "przygotowanie") ||
			strings.Contains(lower, "wykonanie") ||
			strings.Contains(lower, "sposób") ||
			strings.Contains(lower, "instrukcj")) && !strings.Contains(lower, "czas przygotowania") && len([]rune(txt)) <= 60 {
			return true
		}
		if strings.Contains(lower, "czas przygotowania") {
			*collecting = true
			return false
		}
		if strings.Contains(lower, "składniki") && len([]rune(txt)) <= 60 {
			*lines = (*lines)[:0]
			*collecting = true
			if m := servingsHeadingRe.FindStringSubmatch(txt); len(m) == 2 && m[1] != "" {
				if *servings == nil {
					*servings = parseServingsText(m[1])
				}
			}
			return false
		}
		if rozkosznyServingsRe.MatchString(txt) && len([]rune(txt)) <= 40 {
			if parsed := parseServingsText(txt); parsed != nil {
				if *servings == nil {
					*servings = parsed
				}
				return false
			}
		}
		if strings.HasSuffix(txt, ":") || (sel.Find("strong, b").Length() > 0 && cleanText(sel.Find("strong, b").Text()) == txt) {
			if !isTitle {
				*lines = append(*lines, ensureColon(txt))
			}
			return false
		}
		if (*collecting || len(*lines) > 0) && len([]rune(txt)) < 160 {
			htmlFrag, _ := sel.Html()
			for _, part := range splitBR(htmlFrag) {
				if p := cleanText(stripTags(part)); p != "" {
					*lines = append(*lines, p)
				}
			}
		}
	default:
		stop := false
		sel.Children().EachWithBreak(func(_ int, child *goquery.Selection) bool {
			if collectJadlonomiaLines(child, title, htmlTitle, servings, lines, collecting) {
				stop = true
				return false
			}
			return true
		})
		return stop
	}
	return false
}

func parseAniaGotuje(doc *goquery.Document, sourceURL, sourceSite string) *RecipeImport {
	groups := doc.Find(".post-ingredients-group")
	allLists := doc.Find("ul.recipe-ing-list")
	if groups.Length() == 0 && allLists.Length() == 0 {
		return nil
	}

	title, servings := extractJSONLDMetadata(doc)
	if title == "" {
		title = extractHTMLTitle(doc)
	}
	if title == "" {
		return nil
	}
	if servings == nil {
		servings = extractServingsFromHTML(doc)
	}

	extractAniaItemText := func(li *goquery.Selection) string {
		target := li.Find("[itemprop='recipeIngredient']").First()
		if target.Length() == 0 {
			target = li
		}
		cloned := target.Clone()
		cloned.Find("a.ingredient-see-link").Remove()
		return cleanText(cloned.Text())
	}

	var rawLines []string
	if groups.Length() > 0 {
		groups.Each(func(_ int, grp *goquery.Selection) {
			var header string
			for _, sel := range []string{
				".post-ingredients-group-header strong",
				".ing-header strong",
				".post-ingredients-group-header",
				".ing-header",
			} {
				if h := cleanText(grp.Find(sel).First().Text()); h != "" {
					header = h
					break
				}
			}
			if header != "" {
				rawLines = append(rawLines, ensureColon(header))
			}
			grp.Find("ul.recipe-ing-list > li").Each(func(_ int, li *goquery.Selection) {
				if t := extractAniaItemText(li); t != "" {
					rawLines = append(rawLines, t)
				}
			})
		})
	} else {
		allLists.Each(func(_ int, ul *goquery.Selection) {
			ul.ChildrenFiltered("li").Each(func(_ int, li *goquery.Selection) {
				if t := extractAniaItemText(li); t != "" {
					rawLines = append(rawLines, t)
				}
			})
		})
	}

	ingredients := normalizeIngredientLines(rawLines)
	if len(ingredients) == 0 {
		return nil
	}

	return &RecipeImport{
		SourceURL:   sourceURL,
		SourceSite:  sourceSite,
		Title:       title,
		Servings:    servings,
		Ingredients: ingredients,
	}
}

func parseKwestiaSmaku(doc *goquery.Document, sourceURL, sourceSite string) *RecipeImport {
	title := extractHTMLTitle(doc)
	if title == "" {
		return nil
	}

	cont := doc.Find(".field-name-field-skladniki").First()
	if cont.Length() == 0 {
		return nil
	}

	var servings *float64
	if porcje := doc.Find(".field-name-field-ilosc-porcji").First(); porcje.Length() > 0 {
		servings = parseServingsText(cleanText(porcje.Text()))
	}
	if servings == nil {
		servings = extractServingsFromHTML(doc)
	}

	var rawLines []string
	collectKwestiaSmakuLines(cont, &rawLines)

	ingredients := normalizeIngredientLines(rawLines)
	if len(ingredients) == 0 {
		return nil
	}

	return &RecipeImport{
		SourceURL:   sourceURL,
		SourceSite:  sourceSite,
		Title:       title,
		Servings:    servings,
		Ingredients: ingredients,
	}
}

func collectKwestiaSmakuLines(sel *goquery.Selection, lines *[]string) {
	if sel.HasClass("field-label") {
		return
	}
	if sel.HasClass("wyroznione") {
		if txt := cleanText(sel.Text()); txt != "" {
			*lines = append(*lines, ensureColon(txt))
		}
		return
	}

	tag := goquery.NodeName(sel)
	switch tag {
	case "ul", "ol":
		sel.Find("li").Each(func(_ int, li *goquery.Selection) {
			if t := cleanText(li.Text()); t != "" {
				*lines = append(*lines, t)
			}
		})
	case "h2", "h3", "h4", "h5":
		if txt := cleanText(sel.Text()); txt != "" && !strings.HasPrefix(strings.ToLower(txt), "składniki") {
			*lines = append(*lines, ensureColon(txt))
		}
	case "p":
		txt := cleanText(sel.Text())
		if txt == "" {
			return
		}
		if strings.HasSuffix(txt, ":") || (sel.Find("strong, b").Length() > 0 && cleanText(sel.Find("strong, b").Text()) == txt) {
			*lines = append(*lines, ensureColon(txt))
			return
		}
		htmlFrag, _ := sel.Html()
		for _, part := range splitBR(htmlFrag) {
			if p := cleanText(stripTags(part)); p != "" {
				*lines = append(*lines, p)
			}
		}
	default:
		sel.Children().Each(func(_ int, child *goquery.Selection) {
			collectKwestiaSmakuLines(child, lines)
		})
	}
}

func parseRozkoszny(doc *goquery.Document, sourceURL, sourceSite string) *RecipeImport {
	title := extractHTMLTitle(doc)
	if title == "" {
		return nil
	}

	var servings *float64
	var rawLines []string
	blockIdx := 0

	doc.Find("p.has-background").EachWithBreak(func(_ int, p *goquery.Selection) bool {
		if p.HasClass("has-drop-cap") {
			return true
		}
		htmlFrag, _ := p.Html()
		parts := splitBR(htmlFrag)
		if len(parts) <= 1 {
			return true
		}

		// Skip advice/tips blocks and stop once we reach the numbered preparation steps block.
		var firstClean string
		for _, rawPart := range parts {
			if c := cleanText(stripTags(rawPart)); c != "" {
				firstClean = c
				break
			}
		}
		if firstClean == "" || rozkosznySkipBlockRe.MatchString(firstClean) {
			return true
		}
		if rozkosznyStepRe.MatchString(firstClean) {
			return len(rawLines) == 0
		}

		var blockLines []string
		isFirstBlock := blockIdx == 0
		blockIdx++

		for i, rawPart := range parts {
			line := cleanText(stripTags(rawPart))
			if line == "" {
				continue
			}
			trimmedPart := strings.TrimSpace(rawPart)
			isStrong := strings.HasPrefix(strings.ToLower(trimmedPart), "<strong") || strings.HasPrefix(strings.ToLower(trimmedPart), "<b")
			isEm := strings.HasPrefix(strings.ToLower(trimmedPart), "<em")

			if isFirstBlock && len(blockLines) == 0 && i == 0 && isStrong && len(parts) > 1 {
				// First block often starts with <strong>Recipe Title</strong><br><em>N porcji</em>
				nextClean := cleanText(stripTags(parts[1]))
				if strings.EqualFold(line, title) || rozkosznyServingsRe.MatchString(nextClean) || strings.HasPrefix(strings.ToLower(strings.TrimSpace(parts[1])), "<em") {
					continue
				}
			}

			if isFirstBlock && isEm {
				if !rozkosznyPanDimRe.MatchString(line) {
					if parsed := parseServingsText(line); parsed != nil && servings == nil {
						servings = parsed
					}
				}
				continue
			}

			if isFirstBlock && rozkosznyServingsRe.MatchString(line) && !rozkosznyPanDimRe.MatchString(line) {
				if parsed := parseServingsText(line); parsed != nil {
					if servings == nil {
						servings = parsed
					}
					continue
				}
			}

			if len(blockLines) == 0 && isRozkosznyGroupHeading(line) {
				blockLines = append(blockLines, ensureColon(line))
			} else {
				blockLines = append(blockLines, line)
			}
		}

		rawLines = append(rawLines, blockLines...)
		return true
	})

	if servings == nil {
		servings = extractServingsFromHTML(doc)
	}

	ingredients := normalizeIngredientLines(rawLines)
	if len(ingredients) == 0 {
		return nil
	}

	return &RecipeImport{
		SourceURL:   sourceURL,
		SourceSite:  sourceSite,
		Title:       title,
		Servings:    servings,
		Ingredients: ingredients,
	}
}

func isRozkosznyGroupHeading(line string) bool {
	if strings.HasSuffix(line, ":") {
		return true
	}
	if len([]rune(line)) > 60 {
		return false
	}
	if _, _, ok := parseLeadingQuantity(line); ok {
		return false
	}
	lower := strings.ToLower(line)
	if strings.Contains(lower, "do smaku") ||
		strings.Contains(lower, "według uznania") ||
		strings.Contains(lower, "wg uznania") ||
		strings.Contains(lower, "opcjonalnie") ||
		strings.Contains(lower, "szczypta") ||
		strings.Contains(line, ",") {
		return false
	}
	fields := strings.Fields(lower)
	if len(fields) > 0 {
		if _, isUnit := knownUnits[fields[0]]; isUnit {
			return false
		}
	}
	return true
}

func collectLinesFromContainer(cont *goquery.Selection, servings **float64) []string {
	var lines []string
	cont.Children().Each(func(_ int, child *goquery.Selection) {
		tag := goquery.NodeName(child)
		txt := cleanText(child.Text())
		if txt == "" {
			return
		}
		if *servings == nil {
			if m := servingsHeadingRe.FindStringSubmatch(txt); len(m) == 2 && m[1] != "" {
				*servings = parseServingsText(m[1])
			}
		}
		if strings.HasPrefix(strings.ToLower(txt), "składniki") && !strings.HasSuffix(txt, ":") {
			return
		}
		switch tag {
		case "h2", "h3", "h4", "h5":
			if !strings.HasPrefix(strings.ToLower(txt), "składniki") {
				lines = append(lines, ensureColon(txt))
			}
		case "ul", "ol":
			child.Find("li").Each(func(_ int, li *goquery.Selection) {
				if t := cleanText(li.Text()); t != "" {
					lines = append(lines, t)
				}
			})
		case "p":
			if strings.HasSuffix(txt, ":") || (child.Find("strong, b").Length() > 0 && cleanText(child.Find("strong, b").Text()) == txt) {
				lines = append(lines, ensureColon(txt))
			} else {
				htmlFrag, _ := child.Html()
				for _, part := range splitBR(htmlFrag) {
					if p := cleanText(stripTags(part)); p != "" {
						lines = append(lines, p)
					}
				}
			}
		case "div":
			lines = append(lines, collectLinesFromContainer(child, servings)...)
		}
	})
	if len(lines) == 0 {
		cont.Find("li").Each(func(_ int, li *goquery.Selection) {
			if t := cleanText(li.Text()); t != "" {
				lines = append(lines, t)
			}
		})
	}
	return lines
}

func isLikelyGroupHeading(s string) bool {
	lower := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), ":"))
	switch lower {
	case "do podania", "do dekoracji", "do posypania", "sos", "ciasto", "nadzienie", "marynata", "na sos", "na ciasto", "na wierzch":
		return true
	}
	return false
}

func ensureColon(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasSuffix(s, ":") {
		return s + ":"
	}
	return s
}

func normalizeIngredientLines(lines []string) []Ingredient {
	out := make([]Ingredient, 0, len(lines))
	var currentGroup *string
	for _, raw := range lines {
		ing, newGroup, isHeader := ParseIngredientLine(raw, currentGroup)
		if isHeader {
			currentGroup = newGroup
			continue
		}
		if ing.Name == "" {
			continue
		}
		out = append(out, ing)
	}
	return out
}

// ParseIngredientLine parses and normalizes a single Polish recipe ingredient line.
func ParseIngredientLine(raw string, currentGroup *string) (ing Ingredient, nextGroup *string, isHeader bool) {
	line := cleanText(raw)
	line = strings.TrimLeft(line, "-•* \t")
	line = strings.TrimSpace(line)
	if line == "" {
		return Ingredient{}, currentGroup, true
	}

	// Check if line is a section header like "Do podania:" or "Sos:"
	if strings.HasSuffix(line, ":") && len([]rune(line)) <= 60 {
		grp := normalizeGroupName(strings.TrimSuffix(line, ":"))
		if grp != "" {
			return Ingredient{}, &grp, true
		}
	}

	var groupCopy *string
	if currentGroup != nil {
		g := *currentGroup
		groupCopy = &g
	}

	optional := false
	if groupCopy != nil && strings.EqualFold(*groupCopy, "do podania") {
		optional = true
	}

	// Handle "opcjonalnie" marker
	if optionalMarkerRe.MatchString(line) {
		optional = true
		line = optionalMarkerRe.ReplaceAllString(line, " ")
		line = cleanText(line)
	}

	// Strip approximate prefix like "ok. "
	line = approxPrefixRe.ReplaceAllString(line, "")
	line = strings.TrimSpace(line)

	var qty *float64
	var rangeNote string
	rest := line

	// 1. Range prefix: "2–3 ząbki czosnku" or "1,5-2 łyżki"
	if m := rangePrefixRe.FindStringSubmatch(line); len(m) == 4 {
		low, ok1 := parseQuantityToken(m[1])
		high, ok2 := parseQuantityToken(m[2])
		if ok1 && ok2 {
			val := roundFloat(low)
			qty = &val
			rangeNote = fmt.Sprintf("%s–%s", formatNum(low), formatNum(high))
			rest = strings.TrimSpace(m[3])
		}
	}

	// 2. Single quantity prefix (mixed unicode, pure unicode, ASCII fraction, decimal)
	if qty == nil {
		if val, rem, ok := parseLeadingQuantity(line); ok {
			r := roundFloat(val)
			qty = &r
			rest = rem
		}
	}

	// Extract unit if qty is present
	var unit *string
	if qty != nil && rest != "" {
		fields := strings.Fields(rest)
		if len(fields) > 1 {
			cand := strings.TrimRight(fields[0], ",")
			if _, ok := knownUnits[strings.ToLower(cand)]; ok {
				u := cand
				unit = &u
				rest = strings.TrimSpace(strings.TrimPrefix(rest, fields[0]))
			}
		}
	}

	// Extract notes (parentheses and trailing "do smaku", etc.)
	var notes []string
	if rangeNote != "" {
		if unit != nil {
			notes = append(notes, rangeNote+" "+*unit)
		} else {
			notes = append(notes, rangeNote)
		}
	}

	if m := parenNoteRe.FindAllStringSubmatch(rest, -1); len(m) > 0 {
		for _, sub := range m {
			if n := cleanText(sub[1]); n != "" {
				notes = append(notes, n)
			}
		}
		rest = parenNoteRe.ReplaceAllString(rest, " ")
	}

	if m := trailingNoteRe.FindStringSubmatch(rest); len(m) == 2 {
		notes = append(notes, strings.ToLower(cleanText(m[1])))
		rest = trailingNoteRe.ReplaceAllString(rest, "")
	} else if qty == nil {
		// Also catch un-comma'd trailing "do smaku" when qty is nil, e.g. "sól i pieprz do smaku"
		lowerRest := strings.ToLower(rest)
		for _, phrase := range []string{" do smaku", " do podania", " do posypania", " według uznania", " wg uznania"} {
			if strings.HasSuffix(lowerRest, phrase) {
				notes = append(notes, strings.TrimSpace(phrase))
				rest = strings.TrimSpace(rest[:len(rest)-len(phrase)])
				break
			}
		}
	}

	// Clean trailing/leading punctuation on name
	name := strings.TrimSpace(rest)
	name = strings.Trim(name, ",-–—;:")
	name = cleanText(name)
	if name == "" && len(notes) > 0 {
		name = notes[0]
		notes = notes[1:]
	}

	var notePtr *string
	if len(notes) > 0 {
		joined := strings.Join(notes, ", ")
		notePtr = &joined
	}

	return Ingredient{
		Qty:      qty,
		Unit:     unit,
		Name:     name,
		Note:     notePtr,
		Optional: optional,
		Group:    groupCopy,
	}, currentGroup, false
}

func parseLeadingQuantity(s string) (float64, string, bool) {
	if m := mixedUnicodeRe.FindStringSubmatch(s); len(m) == 4 {
		whole, err := strconv.ParseFloat(m[1], 64)
		frac, ok := unicodeFractions[[]rune(m[2])[0]]
		if err == nil && ok {
			return whole + frac, strings.TrimSpace(m[3]), true
		}
	}
	if m := pureUnicodeRe.FindStringSubmatch(s); len(m) == 3 {
		frac, ok := unicodeFractions[[]rune(m[1])[0]]
		if ok {
			return frac, strings.TrimSpace(m[2]), true
		}
	}
	if m := mixedASCIIFracRe.FindStringSubmatch(s); len(m) == 5 {
		w, e1 := strconv.ParseFloat(m[1], 64)
		num, e2 := strconv.ParseFloat(m[2], 64)
		den, e3 := strconv.ParseFloat(m[3], 64)
		if e1 == nil && e2 == nil && e3 == nil && den != 0 {
			return w + num/den, strings.TrimSpace(m[4]), true
		}
	}
	if m := pureASCIIFracRe.FindStringSubmatch(s); len(m) == 4 {
		num, e1 := strconv.ParseFloat(m[1], 64)
		den, e2 := strconv.ParseFloat(m[2], 64)
		if e1 == nil && e2 == nil && den != 0 {
			return num / den, strings.TrimSpace(m[3]), true
		}
	}
	if m := decimalPrefixRe.FindStringSubmatch(s); len(m) == 3 {
		val, err := strconv.ParseFloat(strings.ReplaceAll(m[1], ",", "."), 64)
		if err == nil {
			return val, strings.TrimSpace(m[2]), true
		}
	}
	return 0, s, false
}

func parseQuantityToken(tok string) (float64, bool) {
	v, rem, ok := parseLeadingQuantity(strings.TrimSpace(tok))
	if !ok || rem != "" {
		return 0, false
	}
	return v, true
}

func normalizeGroupName(s string) string {
	s = cleanText(s)
	if s == "" {
		return ""
	}
	runes := []rune(strings.ToLower(s))
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

func roundFloat(v float64) float64 {
	return math.Round(v*1000) / 1000
}

func formatNum(v float64) string {
	return strconv.FormatFloat(roundFloat(v), 'f', -1, 64)
}

func cleanText(s string) string {
	s = html.UnescapeString(s)
	s = strings.ReplaceAll(s, "\u00a0", " ")
	return strings.Join(strings.Fields(s), " ")
}

var brRe = regexp.MustCompile(`(?i)<br\s*/?>`)
var tagRe = regexp.MustCompile(`<[^>]+>`)

func splitBR(rawHTML string) []string {
	return brRe.Split(rawHTML, -1)
}

func stripTags(s string) string {
	return tagRe.ReplaceAllString(s, " ")
}
