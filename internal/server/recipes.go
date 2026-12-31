package server

// Recipes backend: TheMealDB, free with its public demo key. GET /api/recipe
// ?q=X lists matching meals as cards; GET /api/recipe?id=Y returns one meal
// with ingredients and steps for the widget's detail view. Both are cached
// because recipes do not change per request.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/felixls/webai/config"
)

type recipeCacheEntry struct {
	at      time.Time
	payload map[string]json.RawMessage
}

var (
	recipeCacheMu sync.Mutex
	recipeCache   = map[string]recipeCacheEntry{}
)

const recipeTTL = 30 * time.Minute

// recipeCount caps how many meal cards one search returns.
const recipeCount = 8

// mealRow is one search hit: the card the widget lists.
type mealRow struct {
	MealID   string `json:"mealID"`
	Title    string `json:"title"`
	Thumb    string `json:"thumb"`
	Category string `json:"category"`
	Area     string `json:"area"`
}

// mealIngredient is one ingredient line of a detail view.
type mealIngredient struct {
	Name    string `json:"name"`
	Measure string `json:"measure"`
}

// mealDetail is the payload of GET /api/recipe?id=Y.
type mealDetail struct {
	MealID       string           `json:"mealID"`
	Title        string           `json:"title"`
	Thumb        string           `json:"thumb"`
	Category     string           `json:"category"`
	Area         string           `json:"area"`
	Ingredients  []mealIngredient `json:"ingredients"`
	Instructions string           `json:"instructions"`
	Source       string           `json:"source"`
}

// recipeData is the payload of GET /api/recipe?q=X.
type recipeData struct {
	Query string    `json:"query"`
	Meals []mealRow `json:"meals"`
	Web   []webRow  `json:"web"`
}

// webRow is one agent-search recipe hit, shown when TheMealDB — which only
// knows a few hundred dish names — has nothing for the query.
type webRow struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

type mealSearchResp struct {
	Meals []struct {
		IDMeal      string `json:"idMeal"`
		StrMeal     string `json:"strMeal"`
		StrThumb    string `json:"strMealThumb"`
		StrCategory string `json:"strCategory"`
		StrArea     string `json:"strArea"`
	} `json:"meals"`
}

type mealLookupResp struct {
	Meals []struct {
		IDMeal          string `json:"idMeal"`
		StrMeal         string `json:"strMeal"`
		StrThumb        string `json:"strMealThumb"`
		StrCategory     string `json:"strCategory"`
		StrArea         string `json:"strArea"`
		StrInstructions string `json:"strInstructions"`
		StrSource       string `json:"strSource"`
		StrIngredient1  string `json:"strIngredient1"`
		StrIngredient2  string `json:"strIngredient2"`
		StrIngredient3  string `json:"strIngredient3"`
		StrIngredient4  string `json:"strIngredient4"`
		StrIngredient5  string `json:"strIngredient5"`
		StrIngredient6  string `json:"strIngredient6"`
		StrIngredient7  string `json:"strIngredient7"`
		StrIngredient8  string `json:"strIngredient8"`
		StrIngredient9  string `json:"strIngredient9"`
		StrIngredient10 string `json:"strIngredient10"`
		StrIngredient11 string `json:"strIngredient11"`
		StrIngredient12 string `json:"strIngredient12"`
		StrIngredient13 string `json:"strIngredient13"`
		StrIngredient14 string `json:"strIngredient14"`
		StrIngredient15 string `json:"strIngredient15"`
		StrIngredient16 string `json:"strIngredient16"`
		StrIngredient17 string `json:"strIngredient17"`
		StrIngredient18 string `json:"strIngredient18"`
		StrIngredient19 string `json:"strIngredient19"`
		StrIngredient20 string `json:"strIngredient20"`
		StrMeasure1     string `json:"strMeasure1"`
		StrMeasure2     string `json:"strMeasure2"`
		StrMeasure3     string `json:"strMeasure3"`
		StrMeasure4     string `json:"strMeasure4"`
		StrMeasure5     string `json:"strMeasure5"`
		StrMeasure6     string `json:"strMeasure6"`
		StrMeasure7     string `json:"strMeasure7"`
		StrMeasure8     string `json:"strMeasure8"`
		StrMeasure9     string `json:"strMeasure9"`
		StrMeasure10    string `json:"strMeasure10"`
		StrMeasure11    string `json:"strMeasure11"`
		StrMeasure12    string `json:"strMeasure12"`
		StrMeasure13    string `json:"strMeasure13"`
		StrMeasure14    string `json:"strMeasure14"`
		StrMeasure15    string `json:"strMeasure15"`
		StrMeasure16    string `json:"strMeasure16"`
		StrMeasure17    string `json:"strMeasure17"`
		StrMeasure18    string `json:"strMeasure18"`
		StrMeasure19    string `json:"strMeasure19"`
		StrMeasure20    string `json:"strMeasure20"`
	} `json:"meals"`
}

// recipeQueries derives progressively looser search terms from the user's
// query. TheMealDB matches meal names, so "vegan risotto" finds nothing
// while "risotto" does: drop generic words ("recipe", "easy", ...).
// Queries still without a match fall back to web recipe links in
// recipeSearch, so bare single words are not needed here.
var recipeStopwords = map[string]bool{
	"recipe": true, "recipes": true, "dish": true, "dishes": true,
	"meal": true, "meals": true, "easy": true, "quick": true,
	"classic": true, "homemade": true, "simple": true,
}

func recipeQueries(query string) []string {
	out := []string{query}
	var kept []string
	for _, w := range strings.Fields(query) {
		if !recipeStopwords[strings.ToLower(w)] {
			kept = append(kept, w)
		}
	}
	if len(kept) > 0 {
		if joined := strings.Join(kept, " "); joined != query {
			out = append(out, joined)
		}
	}
	seen := map[string]bool{}
	var uniq []string
	for _, q := range out {
		if !seen[q] {
			seen[q] = true
			uniq = append(uniq, q)
		}
	}
	return uniq
}

// recipeSearch resolves the meal list for a query, best-effort cached.
func (s *server) recipeSearch(r *http.Request, query string) (*recipeData, error) {
	key := "q:" + strings.ToLower(strings.TrimSpace(query))
	recipeCacheMu.Lock()
	if e, ok := recipeCache[key]; ok && time.Since(e.at) < recipeTTL {
		recipeCacheMu.Unlock()
		var data recipeData
		if err := json.Unmarshal(e.payload["search"], &data); err == nil {
			return &data, nil
		}
	}
	recipeCacheMu.Unlock()

	var resp mealSearchResp
	base := orDefault(s.cfg.MealURL, config.DefaultMealURL)
	var lastErr error
	for _, cand := range recipeQueries(query) {
		resp = mealSearchResp{}
		path := "/search.php?s=" + url.QueryEscape(cand)
		if err := s.fetchJSON(r, base, path, 15*time.Second, &resp); err != nil {
			lastErr = err
			continue
		}
		if len(resp.Meals) > 0 {
			break
		}
	}
	data := &recipeData{Query: query}
	for i, m := range resp.Meals {
		if i >= recipeCount {
			break
		}
		data.Meals = append(data.Meals, mealRow{
			MealID:   m.IDMeal,
			Title:    m.StrMeal,
			Thumb:    m.StrThumb,
			Category: m.StrCategory,
			Area:     m.StrArea,
		})
	}
	if len(data.Meals) == 0 {
		// TheMealDB only knows a few hundred dish names: for descriptive
		// queries (a diet plus a dish it lacks) fall back to web recipe
		// links so the widget still answers the query instead of showing
		// unrelated cards. Best effort: a search outage just leaves the
		// widget with "no recipes found".
		rows, err := s.searchRows(r, map[string]any{
			"query": strings.TrimSpace(query) + " recipe",
			"count": 6,
		}, 15*time.Second)
		if err == nil {
			for _, row := range rows {
				if len(data.Web) >= recipeCount {
					break
				}
				data.Web = append(data.Web, webRow{Title: row.Title, URL: row.URL, Snippet: row.Snippet})
			}
		}
	}
	if len(data.Meals) == 0 && len(data.Web) == 0 && lastErr != nil {
		return nil, lastErr
	}
	recipeCacheMu.Lock()
	recipeCache[key] = recipeCacheEntry{at: time.Now(), payload: map[string]json.RawMessage{"search": mustMarshal(data)}}
	recipeCacheMu.Unlock()
	return data, nil
}

// recipeDetail resolves one meal with its ingredients and steps.
func (s *server) recipeDetail(r *http.Request, mealID string) (*mealDetail, error) {
	key := "id:" + strings.ToLower(strings.TrimSpace(mealID))
	recipeCacheMu.Lock()
	if e, ok := recipeCache[key]; ok && time.Since(e.at) < recipeTTL {
		recipeCacheMu.Unlock()
		var det mealDetail
		if err := json.Unmarshal(e.payload["detail"], &det); err == nil {
			return &det, nil
		}
	}
	recipeCacheMu.Unlock()

	var resp mealLookupResp
	path := "/lookup.php?i=" + url.QueryEscape(mealID)
	base := orDefault(s.cfg.MealURL, config.DefaultMealURL)
	if err := s.fetchJSON(r, base, path, 15*time.Second, &resp); err != nil {
		return nil, err
	}
	if len(resp.Meals) == 0 {
		return nil, fmt.Errorf("unknown meal %q", mealID)
	}
	m := resp.Meals[0]
	det := &mealDetail{
		MealID:       m.IDMeal,
		Title:        m.StrMeal,
		Thumb:        m.StrThumb,
		Category:     m.StrCategory,
		Area:         m.StrArea,
		Instructions: strings.TrimSpace(m.StrInstructions),
		Source:       m.StrSource,
	}
	// TheMealDB spreads ingredients over fixed strIngredientN / strMeasureN
	// columns; empty slots are dropped, which is why the struct is that wide.
	names := []string{
		m.StrIngredient1, m.StrIngredient2, m.StrIngredient3, m.StrIngredient4,
		m.StrIngredient5, m.StrIngredient6, m.StrIngredient7, m.StrIngredient8,
		m.StrIngredient9, m.StrIngredient10, m.StrIngredient11, m.StrIngredient12,
		m.StrIngredient13, m.StrIngredient14, m.StrIngredient15, m.StrIngredient16,
		m.StrIngredient17, m.StrIngredient18, m.StrIngredient19, m.StrIngredient20,
	}
	measures := []string{
		m.StrMeasure1, m.StrMeasure2, m.StrMeasure3, m.StrMeasure4,
		m.StrMeasure5, m.StrMeasure6, m.StrMeasure7, m.StrMeasure8,
		m.StrMeasure9, m.StrMeasure10, m.StrMeasure11, m.StrMeasure12,
		m.StrMeasure13, m.StrMeasure14, m.StrMeasure15, m.StrMeasure16,
		m.StrMeasure17, m.StrMeasure18, m.StrMeasure19, m.StrMeasure20,
	}
	for i := range names {
		name := strings.TrimSpace(names[i])
		if name == "" {
			continue
		}
		det.Ingredients = append(det.Ingredients, mealIngredient{
			Name:    name,
			Measure: strings.TrimSpace(measures[i]),
		})
	}
	recipeCacheMu.Lock()
	recipeCache[key] = recipeCacheEntry{at: time.Now(), payload: map[string]json.RawMessage{"detail": mustMarshal(det)}}
	recipeCacheMu.Unlock()
	return det, nil
}

// mustMarshal encodes v for the cache; the payload is server-built, so a
// failure here is not worth propagating (the cache entry just misses).
func mustMarshal(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

// handleRecipe serves GET /api/recipe, switching on q= (search) vs id=
// (detail) so the widget can lazily load one recipe after a search.
func (s *server) handleRecipe(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	w.Header().Set("Content-Type", "application/json")
	if id != "" {
		det, err := s.recipeDetail(r, id)
		if err != nil {
			writeError(w, http.StatusBadGateway, "themealdb: "+err.Error(), "")
			return
		}
		_ = json.NewEncoder(w).Encode(det)
		return
	}
	if q == "" {
		writeError(w, http.StatusBadRequest, "q is required", "")
		return
	}
	data, err := s.recipeSearch(r, q)
	if err != nil {
		writeError(w, http.StatusBadGateway, "themealdb: "+err.Error(), "")
		return
	}
	_ = json.NewEncoder(w).Encode(data)
}
