package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/felixls/webai/config"
)

// fakeWiki stubs the Wikipedia REST summary endpoint.
func fakeWiki(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/page/summary/", func(w http.ResponseWriter, r *http.Request) {
		title := strings.TrimPrefix(r.URL.Path, "/page/summary/")
		if strings.EqualFold(title, "Dublin") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"title":   "Dublin",
				"extract": "Dublin is the capital of Ireland.",
				"thumbnail": map[string]any{
					"source": "https://upload.wikimedia.org/dublin.jpg",
				},
				"content_urls": map[string]any{
					"desktop": map[string]any{"page": "https://en.wikipedia.org/wiki/Dublin"},
				},
			})
			return
		}
		http.NotFound(w, r)
	})
	return httptest.NewServer(mux)
}

func TestWikiHandler(t *testing.T) {
	ts := fakeWiki(t)
	defer ts.Close()
	srv := &server{cfg: config.Config{WikiURL: ts.URL}, client: newHTTPClient()}

	// missing q is a 400
	rec := httptest.NewRecorder()
	srv.mux(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/api/wiki", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing q: got %d want 400", rec.Code)
	}

	// known title returns the summary
	rec = httptest.NewRecorder()
	srv.mux(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/api/wiki?q=dublin", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("wiki: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	var data wikiData
	if err := decodeJSON(rec.Body, &data); err != nil {
		t.Fatalf("decode payload: %s", err)
	}
	if data.Title != "Dublin" {
		t.Errorf("title: %q", data.Title)
	}
	if !strings.Contains(data.Extract, "capital of Ireland") {
		t.Errorf("extract: %q", data.Extract)
	}
	if data.Thumb == "" || data.URL == "" {
		t.Errorf("missing thumb/url: %+v", data)
	}

	// unknown title is a clean 404
	rec = httptest.NewRecorder()
	srv.mux(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/api/wiki?q=Zzzz", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown: got %d want 404", rec.Code)
	}
}
