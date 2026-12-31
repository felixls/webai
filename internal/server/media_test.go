package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/felixls/webai/config"
)

// fakeMedia stubs Open Library and TVmaze for the media widget.
func fakeMedia(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/search.json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"docs": []map[string]any{
			{
				"key": "/works/OL1W", "title": "Good Omens",
				"author_name": []string{"Terry Pratchett"}, "first_publish_year": 1990,
				"cover_i":         12345,
				"ratings_average": map[string]any{"average": 4.3},
			},
			{"key": "/works/OL2W", "title": "Small Gods"},
		}})
	})
	mux.HandleFunc("/search/shows", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"show": map[string]any{
				"name": "Good Omens", "genres": []string{"Comedy"}, "language": "English",
				"image": map[string]any{"medium": "https://tvmaze/m.jpg"},
				"url":   "https://www.tvmaze.com/shows/1",
			}},
			{"show": map[string]any{
				"name": "Other", "genres": []string{"Drama"}, "language": "English",
				"image": map[string]any{},
				"url":   "https://www.tvmaze.com/shows/2",
			}},
		})
	})
	return httptest.NewServer(mux)
}

func TestMediaHandler(t *testing.T) {
	ts := fakeMedia(t)
	defer ts.Close()
	srv := &server{cfg: config.Config{
		OpenLibraryURL: ts.URL,
		TvmazeURL:      ts.URL,
	}, client: newHTTPClient()}

	// missing q is a 400
	rec := httptest.NewRecorder()
	srv.mux(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/api/media", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing q: got %d want 400", rec.Code)
	}

	// both sides succeed
	rec = httptest.NewRecorder()
	srv.mux(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/api/media?q=good+omens", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("media: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	var data mediaData
	if err := decodeJSON(rec.Body, &data); err != nil {
		t.Fatalf("decode payload: %s", err)
	}
	if len(data.Books) != 2 {
		t.Fatalf("books: got %d want 2", len(data.Books))
	}
	if data.Books[0].Title != "Good Omens" || data.Books[0].Year != 1990 {
		t.Errorf("book 0: %+v", data.Books[0])
	}
	if !strings.Contains(data.Books[0].Cover, "covers.openlibrary.org") {
		t.Errorf("cover url: %q", data.Books[0].Cover)
	}
	if data.Books[0].Rating != 4.3 {
		t.Errorf("rating: %v", data.Books[0].Rating)
	}
	if len(data.Shows) != 2 {
		t.Fatalf("shows: got %d want 2", len(data.Shows))
	}
	if data.Shows[0].Title != "Good Omens" || data.Shows[0].Image != "https://tvmaze/m.jpg" {
		t.Errorf("show 0: %+v", data.Shows[0])
	}

	// one side failing still returns the other
	oneSided := &server{cfg: config.Config{
		OpenLibraryURL: "http://127.0.0.1:1", // refused
		TvmazeURL:      ts.URL,
	}, client: newHTTPClient()}
	rec = httptest.NewRecorder()
	oneSided.mux(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/api/media?q=x", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("one-sided: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	if err := decodeJSON(rec.Body, &data); err != nil {
		t.Fatalf("decode one-sided payload: %s", err)
	}
	if len(data.Books) != 0 || len(data.Shows) != 2 {
		t.Errorf("one-sided: books=%d shows=%d", len(data.Books), len(data.Shows))
	}

	// both sides failing is a 502
	bothBad := &server{cfg: config.Config{
		OpenLibraryURL: "http://127.0.0.1:1",
		TvmazeURL:      "http://127.0.0.1:1",
	}, client: newHTTPClient()}
	rec = httptest.NewRecorder()
	bothBad.mux(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/api/media?q=y", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("both bad: got %d want 502", rec.Code)
	}
}
