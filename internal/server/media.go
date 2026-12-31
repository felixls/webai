package server

// Media backend: books and series in one widget. Open Library supplies book
// metadata (covers included) and TVmaze supplies series metadata; both are
// keyless. The two searches run concurrently and each is best-effort: the
// request fails only when both sides fail.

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

type mediaCacheEntry struct {
	at      time.Time
	payload map[string]json.RawMessage
}

var (
	mediaCacheMu sync.Mutex
	mediaCache   = map[string]mediaCacheEntry{}
)

const mediaTTL = 10 * time.Minute

// mediaCount caps how many rows each side returns.
const mediaCount = 8

// bookRow is one Open Library hit.
type bookRow struct {
	Title   string   `json:"title"`
	Authors []string `json:"authors"`
	Year    int      `json:"year"`
	Cover   string   `json:"cover"`
	Rating  float64  `json:"rating"`
	URL     string   `json:"url"`
}

// showRow is one TVmaze hit.
type showRow struct {
	Title    string   `json:"title"`
	Genres   []string `json:"genres"`
	Language string   `json:"language"`
	Image    string   `json:"image"`
	URL      string   `json:"url"`
}

// mediaData is the payload of GET /api/media?q=X.
type mediaData struct {
	Query string    `json:"query"`
	Books []bookRow `json:"books"`
	Shows []showRow `json:"shows"`
}

type openLibraryResp struct {
	Docs []struct {
		Key              string   `json:"key"`
		Title            string   `json:"title"`
		AuthorName       []string `json:"author_name"`
		FirstPublishYear int      `json:"first_publish_year"`
		CoverI           int      `json:"cover_i"`
		RatingsAverage   *struct {
			Average float64 `json:"average"`
		} `json:"ratings_average"`
	} `json:"docs"`
}

type tvmazeRespItem struct {
	Show struct {
		Name     string   `json:"name"`
		Genres   []string `json:"genres"`
		Language string   `json:"language"`
		Image    *struct {
			Medium   string `json:"medium"`
			Original string `json:"original"`
		} `json:"image"`
		URL string `json:"url"`
	} `json:"show"`
}

// mediaSearch resolves books and series concurrently.
func (s *server) mediaSearch(r *http.Request, query string) (*mediaData, error) {
	key := strings.ToLower(strings.TrimSpace(query))
	mediaCacheMu.Lock()
	if e, ok := mediaCache[key]; ok && time.Since(e.at) < mediaTTL {
		mediaCacheMu.Unlock()
		var data mediaData
		if err := json.Unmarshal(e.payload["media"], &data); err == nil {
			return &data, nil
		}
	}
	mediaCacheMu.Unlock()

	data := &mediaData{Query: query}
	var mu sync.Mutex
	var wg sync.WaitGroup
	okBooks, okShows := false, false

	wg.Add(1)
	go func() {
		defer wg.Done()
		var resp openLibraryResp
		q := url.Values{"q": {query}, "limit": {fmt.Sprint(mediaCount)}}.Encode()
		base := orDefault(s.cfg.OpenLibraryURL, config.DefaultOpenLibraryURL)
		if err := s.fetchJSON(r, base, "/search.json?"+q, 15*time.Second, &resp); err != nil {
			return
		}
		var rows []bookRow
		for i, d := range resp.Docs {
			if i >= mediaCount {
				break
			}
			row := bookRow{Title: d.Title, Authors: d.AuthorName, Year: d.FirstPublishYear}
			if d.CoverI != 0 {
				row.Cover = fmt.Sprintf("%s/%d-M.jpg", orDefault(s.cfg.CoverURL, config.DefaultCoverURL), d.CoverI)
			}
			if d.RatingsAverage != nil {
				row.Rating = d.RatingsAverage.Average
			}
			if d.Key != "" {
				row.URL = orDefault(s.cfg.OpenLibraryURL, config.DefaultOpenLibraryURL) + d.Key
			}
			rows = append(rows, row)
		}
		mu.Lock()
		data.Books = rows
		okBooks = len(rows) > 0
		mu.Unlock()
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		var resp []tvmazeRespItem
		q := url.Values{"q": {query}}.Encode()
		base := orDefault(s.cfg.TvmazeURL, config.DefaultTvmazeURL)
		if err := s.fetchJSON(r, base, "/search/shows?"+q, 15*time.Second, &resp); err != nil {
			return
		}
		var rows []showRow
		for i, it := range resp {
			if i >= mediaCount {
				break
			}
			row := showRow{Title: it.Show.Name, Genres: it.Show.Genres, Language: it.Show.Language, URL: it.Show.URL}
			if it.Show.Image != nil {
				if it.Show.Image.Medium != "" {
					row.Image = it.Show.Image.Medium
				} else {
					row.Image = it.Show.Image.Original
				}
			}
			rows = append(rows, row)
		}
		mu.Lock()
		data.Shows = rows
		okShows = len(rows) > 0
		mu.Unlock()
	}()

	wg.Wait()
	if !okBooks && !okShows {
		return nil, fmt.Errorf("no books or series for %q", query)
	}
	mediaCacheMu.Lock()
	mediaCache[key] = mediaCacheEntry{at: time.Now(), payload: map[string]json.RawMessage{"media": mustMarshal(data)}}
	mediaCacheMu.Unlock()
	return data, nil
}

// handleMedia serves GET /api/media?q=X for the Books/Series widget.
func (s *server) handleMedia(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeError(w, http.StatusBadRequest, "q is required", "")
		return
	}
	data, err := s.mediaSearch(r, q)
	if err != nil {
		writeError(w, http.StatusBadGateway, "media: "+err.Error(), "")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(data)
}
