package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Product search: one web search per shop plus review and YouTube video
// review searches, all served by the agent-search service. Everything is
// best-effort: a shop whose search fails or comes back empty is simply
// dropped from the payload, and the request only fails when every search
// fails.

// product cache: listings move slowly enough for repeat lookups of the same
// query to be served from memory for a while.
type productCacheEntry struct {
	at      time.Time
	payload map[string]any
}

var (
	productCacheMu sync.Mutex
	productCache   = map[string]productCacheEntry{}
)

const productTTL = 10 * time.Minute

// defaultProductShops is the fallback shop list for WEBAI_PRODUCT_SHOPS.
const defaultProductShops = "amazon.de,amazon.it,ebay.ie,idealo.eu"

const (
	productShopTimeout = 8 * time.Second
	productFeedTimeout = 12 * time.Second
)

// productRow is one search result line, tagged with the shop or feed it
// came from.
type productRow struct {
	Shop    string `json:"shop"`
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

// productShops parses the configured shop list, falling back to the default
// when it is empty.
func (s *server) productShops() []string {
	list := strings.TrimSpace(s.cfg.productShops)
	if list == "" {
		list = defaultProductShops
	}
	var shops []string
	seen := map[string]bool{}
	for _, part := range strings.Split(list, ",") {
		shop := strings.ToLower(strings.TrimSpace(part))
		if shop == "" || seen[shop] {
			continue
		}
		seen[shop] = true
		shops = append(shops, shop)
		if len(shops) == 6 {
			break
		}
	}
	if len(shops) == 0 {
		shops = strings.Split(defaultProductShops, ",")
	}
	return shops
}

// shopLabel turns a shop domain into a display label: amazon.de -> Amazon,
// idealo.eu -> Idealo.
func shopLabel(shop string) string {
	host := shop
	if i := strings.Index(host, "/"); i >= 0 {
		host = host[:i]
	}
	if i := strings.Index(host, "."); i > 0 {
		host = host[:i]
	}
	if host == "" {
		return shop
	}
	return strings.ToUpper(host[:1]) + host[1:]
}

// searchRows runs one agent-search query and maps the results to rows.
func (s *server) searchRows(r *http.Request, payload map[string]any, timeout time.Duration) ([]productRow, error) {
	out, err := s.postSearchAPI(r, "/api/search", payload, timeout)
	if err != nil {
		return nil, err
	}
	results, _ := out["results"].([]any)
	var rows []productRow
	seen := map[string]bool{}
	for _, item := range results {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		url, _ := m["url"].(string)
		title, _ := m["title"].(string)
		if strings.TrimSpace(url) == "" || seen[url] {
			continue
		}
		seen[url] = true
		snippet, _ := m["snippet"].(string)
		rows = append(rows, productRow{Title: title, URL: url, Snippet: snippet})
	}
	return rows, nil
}

// productData runs the shop, review and video searches concurrently and
// assembles the widget payload.
func (s *server) productData(r *http.Request, query string) (map[string]any, error) {
	key := strings.ToLower(strings.TrimSpace(query))
	productCacheMu.Lock()
	if e, ok := productCache[key]; ok && time.Since(e.at) < productTTL {
		productCacheMu.Unlock()
		return e.payload, nil
	}
	productCacheMu.Unlock()

	shops := s.productShops()
	type job struct {
		shop    string // empty for the review and video feeds
		payload map[string]any
		timeout time.Duration
	}
	jobs := make([]job, 0, len(shops)+2)
	for _, shop := range shops {
		jobs = append(jobs, job{
			shop:    shop,
			payload: map[string]any{"query": query, "site": shop, "count": 4},
			timeout: productShopTimeout,
		})
	}
	jobs = append(jobs,
		job{payload: map[string]any{"query": query + " review", "count": 6}, timeout: productFeedTimeout},
		job{payload: map[string]any{"query": query + " review", "site": "youtube.com", "count": 4}, timeout: productFeedTimeout},
	)

	rows := make([][]productRow, len(jobs))
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []string
	for i, j := range jobs {
		wg.Add(1)
		go func(i int, j job) {
			defer wg.Done()
			got, err := s.searchRows(r, j.payload, j.timeout)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err.Error())
				return
			}
			rows[i] = got
			if j.shop != "" {
				label := shopLabel(j.shop)
				for k := range rows[i] {
					rows[i][k].Shop = label
				}
			}
		}(i, j)
	}
	wg.Wait()
	if len(errs) == len(jobs) {
		return nil, fmt.Errorf("%s", strings.Join(errs, "; "))
	}

	offers := make([]productRow, 0)
	for i := range shops {
		offers = append(offers, rows[i]...)
	}
	reviews := rows[len(shops)]
	videos := rows[len(shops)+1]
	if reviews == nil {
		reviews = []productRow{}
	}
	if videos == nil {
		videos = []productRow{}
	}
	payload := map[string]any{
		"query":   strings.TrimSpace(query),
		"shops":   shops,
		"offers":  offers,
		"reviews": reviews,
		"videos":  videos,
	}

	productCacheMu.Lock()
	productCache[key] = productCacheEntry{at: time.Now(), payload: payload}
	productCacheMu.Unlock()
	return payload, nil
}

// handleProduct serves GET /api/product?q=X for the product widget.
func (s *server) handleProduct(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		writeError(w, http.StatusBadRequest, "query is required", "")
		return
	}
	data, err := s.productData(r, query)
	if err != nil {
		writeError(w, http.StatusBadGateway, "search unreachable: "+err.Error(), "")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(data)
}

// productTool is the model-facing summary of a product search.
func (s *server) productTool(r *http.Request, args map[string]any) string {
	query, _ := args["query"].(string)
	if strings.TrimSpace(query) == "" {
		return "error: missing query"
	}
	data, err := s.productData(r, query)
	if err != nil {
		return "error: " + err.Error()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Product search for %q.\n", query)
	if offers, ok := data["offers"].([]productRow); ok && len(offers) > 0 {
		b.WriteString("Offers:\n")
		for _, o := range offers {
			fmt.Fprintf(&b, "- %s: %s — %s (%s)\n", o.Shop, o.Title, trunc(o.Snippet, 140), o.URL)
		}
	} else {
		b.WriteString("Offers: none found.\n")
	}
	if reviews, ok := data["reviews"].([]productRow); ok && len(reviews) > 0 {
		b.WriteString("Reviews:\n")
		for _, o := range reviews {
			fmt.Fprintf(&b, "- %s — %s (%s)\n", o.Title, trunc(o.Snippet, 140), o.URL)
		}
	}
	if videos, ok := data["videos"].([]productRow); ok && len(videos) > 0 {
		b.WriteString("Video reviews:\n")
		for _, o := range videos {
			fmt.Fprintf(&b, "- %s (%s)\n", o.Title, o.URL)
		}
	}
	b.WriteString("Write a short markdown comparison table for the best candidates and a recommendation in the answer.\n")
	return b.String()
}

// trunc shortens s to at most n runes, adding an ellipsis.
func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	out := []rune(s)
	if len(out) <= n {
		return s
	}
	return string(out[:n]) + "…"
}
