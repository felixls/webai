package server

// Knowledge-card backend: the Wikipedia REST summary endpoint, keyless. The
// widget shows title, thumbnail, a short extract and a read-more link instead
// of an article-sized wall of text.

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/felixls/webai/config"
)

type wikiCacheEntry struct {
	at      time.Time
	payload map[string]json.RawMessage
}

var (
	wikiCacheMu sync.Mutex
	wikiCache   = map[string]wikiCacheEntry{}
)

const wikiTTL = 30 * time.Minute

// wikiData is the payload of GET /api/wiki?q=X.
type wikiData struct {
	Query   string `json:"query"`
	Title   string `json:"title"`
	Extract string `json:"extract"`
	Thumb   string `json:"thumb"`
	URL     string `json:"url"`
}

type wikiSummaryResp struct {
	Title     string `json:"title"`
	Extract   string `json:"extract"`
	Thumbnail *struct {
		Source string `json:"source"`
	} `json:"thumbnail"`
	ContentURLs *struct {
		Desktop *struct {
			Page string `json:"page"`
		} `json:"desktop"`
	} `json:"content_urls"`
}

// wikiSummary resolves one article summary, cached.
func (s *server) wikiSummary(r *http.Request, query string) (*wikiData, error) {
	key := strings.ToLower(strings.TrimSpace(query))
	wikiCacheMu.Lock()
	if e, ok := wikiCache[key]; ok && time.Since(e.at) < wikiTTL {
		wikiCacheMu.Unlock()
		var data wikiData
		if err := json.Unmarshal(e.payload["summary"], &data); err == nil {
			return &data, nil
		}
	}
	wikiCacheMu.Unlock()

	var resp wikiSummaryResp
	path := "/page/summary/" + url.PathEscape(strings.ReplaceAll(query, " ", "_"))
	base := orDefault(s.cfg.WikiURL, config.DefaultWikiURL)
	if err := s.fetchJSON(r, base, path, 15*time.Second, &resp); err != nil {
		return nil, err
	}
	data := &wikiData{
		Query:   query,
		Title:   resp.Title,
		Extract: resp.Extract,
	}
	if resp.Thumbnail != nil {
		data.Thumb = resp.Thumbnail.Source
	}
	if resp.ContentURLs != nil && resp.ContentURLs.Desktop != nil {
		data.URL = resp.ContentURLs.Desktop.Page
	}
	wikiCacheMu.Lock()
	wikiCache[key] = wikiCacheEntry{at: time.Now(), payload: map[string]json.RawMessage{"summary": mustMarshal(data)}}
	wikiCacheMu.Unlock()
	return data, nil
}

// handleWiki serves GET /api/wiki?q=X; an unknown title becomes a clean 404
// so the widget can show "no article" instead of an upstream error.
func (s *server) handleWiki(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeError(w, http.StatusBadRequest, "q is required", "")
		return
	}
	data, err := s.wikiSummary(r, q)
	if err != nil {
		if strings.Contains(err.Error(), "404") {
			writeError(w, http.StatusNotFound, "no article for "+q, "")
			return
		}
		writeError(w, http.StatusBadGateway, "wikipedia: "+err.Error(), "")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(data)
}
