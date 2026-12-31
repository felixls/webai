package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/felixls/webai/config"
)

// fakeMeal stubs TheMealDB for the recipe widget.
func fakeMeal(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/search.php", func(w http.ResponseWriter, r *http.Request) {
		// TheMealDB matches meal names: "vegan risotto" finds nothing, but the
		// stopword-stripped query and the web fallback must still answer.
		q := strings.ToLower(r.URL.Query().Get("s"))
		meals := []map[string]any{}
		if strings.Contains(q, "risotto") {
			meals = []map[string]any{
				{"idMeal": "52772", "strMeal": "Terbiyo", "strMealThumb": "https://x/t.jpg", "strCategory": "Beef", "strArea": "Turkish"},
				{"idMeal": "52773", "strMeal": "Other", "strMealThumb": "https://x/o.jpg", "strCategory": "Vegan", "strArea": "Turkish"},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"meals": meals})
	})
	mux.HandleFunc("/api/search", func(w http.ResponseWriter, r *http.Request) {
		// agent-search fallback: web recipe links when TheMealDB lacks the dish.
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{
			{"title": "Vegan Stuffed Shells", "url": "https://blog.example/shells", "snippet": "Tofu ricotta and sun-dried tomatoes."},
			{"title": "Baked Shells", "url": "https://blog.example/baked", "snippet": "Cheesy baked shells."},
		}})
	})
	mux.HandleFunc("/lookup.php", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"meals": []map[string]any{
			{
				"idMeal": "52772", "strMeal": "Terbiyo", "strMealThumb": "https://x/t.jpg",
				"strCategory": "Beef", "strArea": "Turkish",
				"strIngredient1": "Beef", "strMeasure1": "500 g",
				"strIngredient2": "", "strMeasure2": "",
				"strIngredient3": "Onion", "strMeasure3": "1",
				"strInstructions": "Cook it.\r\nServe hot.",
				"strSource":       "https://src",
			},
		}})
	})
	return httptest.NewServer(mux)
}
func TestRecipeHandler(t *testing.T) {
	ts := fakeMeal(t)
	defer ts.Close()
	srv := &server{cfg: config.Config{MealURL: ts.URL, SearchURL: ts.URL}, client: newHTTPClient()}

	// missing q is a 400
	rec := httptest.NewRecorder()
	srv.mux(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/api/recipe", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing q: got %d want 400", rec.Code)
	}

	// search falls back to looser queries when the raw one finds nothing
	rec = httptest.NewRecorder()
	srv.mux(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/api/recipe?q=vegan+risotto", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("search: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	var data recipeData
	if err := decodeJSON(rec.Body, &data); err != nil {
		t.Fatalf("decode payload: %s", err)
	}
	if len(data.Meals) != 2 {
		t.Fatalf("search: got %d meals want 2 (fallback)", len(data.Meals))
	}
	if data.Meals[0].Title != "Terbiyo" || data.Meals[0].MealID != "52772" {
		t.Errorf("first meal: %+v", data.Meals[0])
	}

	// TheMealDB lacks the dish: the web fallback must answer with links
	// instead of unrelated cards
	rec = httptest.NewRecorder()
	srv.mux(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/api/recipe?q=vegan+roast", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("vegan search: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	var veganData recipeData
	if err := decodeJSON(rec.Body, &veganData); err != nil {
		t.Fatalf("decode vegan payload: %s", err)
	}
	if len(veganData.Web) != 2 || veganData.Web[0].Title != "Vegan Stuffed Shells" {
		t.Fatalf("vegan search: got %+v want web links", veganData.Web)
	}

	// detail drops empty ingredient slots and keeps instructions
	rec = httptest.NewRecorder()
	srv.mux(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/api/recipe?id=52772", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("detail: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	var det mealDetail
	if err := decodeJSON(rec.Body, &det); err != nil {
		t.Fatalf("decode detail: %s", err)
	}
	if len(det.Ingredients) != 2 {
		t.Fatalf("detail: got %d ingredients want 2 (empty slot dropped)", len(det.Ingredients))
	}
	if det.Ingredients[0].Name != "Beef" || det.Ingredients[0].Measure != "500 g" {
		t.Errorf("ingredient 0: %+v", det.Ingredients[0])
	}
	if det.Ingredients[1].Name != "Onion" {
		t.Errorf("ingredient 1: %+v", det.Ingredients[1])
	}
	if det.Instructions == "" {
		t.Error("instructions empty")
	}
}
