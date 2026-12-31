package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/felixls/webai/config"
)

// fakeSearch serves the agent-search /api/search endpoint: youtube.com hits
// become video results, any other site hit becomes shop listings, walmart.com
// fails so the drop-on-error path is covered, and plain queries become
// review articles.
func fakeSearch(t *testing.T, productShops string) *server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		site, _ := p["site"].(string)
		if site == "walmart.com" {
			http.Error(w, "shop down", http.StatusBadGateway)
			return
		}
		results := []any{}
		switch {
		case site == "youtube.com":
			results = append(results, map[string]any{
				"title":   "Testing the thing on YouTube",
				"url":     "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
				"snippet": "Hands on video review",
			})
		case site != "":
			results = append(results, map[string]any{
				"title":   "Thing on " + site,
				"url":     "https://" + site + "/item/1",
				"snippet": "€99,00 · free delivery",
			})
		default:
			results = append(results, map[string]any{
				"title":   "Thing review — The Gadget Lab",
				"url":     "https://gadgetlab.example/things/review",
				"snippet": "Build quality is excellent",
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	t.Cleanup(ts.Close)
	return &server{
		cfg:    config.Config{SearchURL: ts.URL, ProductShops: productShops},
		client: newHTTPClient(),
	}
}

func TestShopLabel(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"amazon.de":     "Amazon",
		"ebay.ie":       "Ebay",
		"idealo.eu":     "Idealo",
		"amazon.de/":    "Amazon",
		"amazon.de/x/y": "Amazon",
		"":              "",
	}
	for in, want := range cases {
		if got := shopLabel(in); got != want {
			t.Errorf("shopLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProductHandler(t *testing.T) {
	t.Parallel()
	srv := fakeSearch(t, "amazon.de,ebay.ie,walmart.com")

	req := httptest.NewRequest(http.MethodGet, "/api/product", nil)
	rec := httptest.NewRecorder()
	srv.handleProduct(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing query: got %d, want 400", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/product?q=thing", nil)
	rec = httptest.NewRecorder()
	srv.handleProduct(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var data map[string]any
	if err := decodeJSON(rec.Body, &data); err != nil {
		t.Fatalf("decode payload: %s", err)
	}

	offers, _ := data["offers"].([]any)
	if len(offers) != 2 {
		t.Fatalf("offers = %d, want 2 (walmart dropped on error)", len(offers))
	}
	first, _ := offers[0].(map[string]any)
	if first["shop"] != "Amazon" {
		t.Errorf("offer shop = %v, want Amazon", first["shop"])
	}
	second, _ := offers[1].(map[string]any)
	if second["shop"] != "Ebay" {
		t.Errorf("offer shop = %v, want Ebay", second["shop"])
	}
	if len(offers) > 0 && !strings.Contains(first["url"].(string), "amazon.de") {
		t.Errorf("offer url = %v", first["url"])
	}
	reviews, _ := data["reviews"].([]any)
	if len(reviews) != 1 {
		t.Errorf("reviews = %d, want 1", len(reviews))
	}
	videos, _ := data["videos"].([]any)
	if len(videos) != 1 {
		t.Errorf("videos = %d, want 1", len(videos))
	}
	shops, _ := data["shops"].([]any)
	if len(shops) != 3 {
		t.Errorf("shops = %d, want 3", len(shops))
	}
}

func TestProductTool(t *testing.T) {
	t.Parallel()
	srv := fakeSearch(t, "amazon.de,ebay.ie,walmart.com")

	req := httptest.NewRequest(http.MethodGet, "/api/product", nil)
	out := srv.productTool(req, map[string]any{"query": "thing tool"})
	for _, want := range []string{"Amazon:", "Thing on amazon.de", "The Gadget Lab", "Testing the thing on YouTube", "comparison table"} {
		if !strings.Contains(out, want) {
			t.Errorf("tool output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Walmart:") {
		t.Errorf("tool output kept the failing shop:\n%s", out)
	}

	if got := srv.productTool(req, map[string]any{}); got != "error: missing query" {
		t.Errorf("empty query = %q", got)
	}
}
