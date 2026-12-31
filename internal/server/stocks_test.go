package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/felixls/webai/config"
)

// fakeYahoo serves canned chart and news payloads, recording the paths it
// was asked for so tests can assert range->interval mapping.
func fakeYahoo(t *testing.T, paths *[]string) *httptest.Server {
	chart := `{"chart":{"result":[{"meta":{"symbol":"MSFT","longName":"Microsoft Corporation","currency":"USD","fullExchangeName":"NMS","regularMarketPrice":415.25,"chartPreviousClose":410.0},"timestamp":[1700000000,1700000300],"indicators":{"quote":[{"open":[410.1,414.0],"high":[412.0,416.5],"low":[409.0,413.2],"close":[411.5,415.25],"volume":[1000,2000]}]}}],"error":null}}`
	news := `{"news":[{"title":"MSFT beats estimates","publisher":"Reuters","link":"https://example.com/1","providerPublishTime":1700000100},{"title":"","publisher":"X"},{"title":"Second headline","clickThroughLink":"https://example.com/2"}]}`
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*paths = append(*paths, r.URL.Path+"?"+r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/v8/finance/chart/") {
			_, _ = w.Write([]byte(chart))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/finance/search") {
			_, _ = w.Write([]byte(news))
			return
		}
		http.NotFound(w, r)
	}))
}

func TestNormalizeStockRange(t *testing.T) {
	cases := map[string]string{
		"":      "1mo",
		"1D":    "1d",
		" 5d ":  "5d",
		"1w":    "1wk",
		"1WK":   "1wk",
		"ytd":   "ytd",
		"all":   "max",
		"MAX":   "max",
		"99yrs": "1mo",
	}
	for in, want := range cases {
		if got := normalizeStockRange(in); got != want {
			t.Errorf("normalizeStockRange(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStockHandler(t *testing.T) {
	var paths []string
	yahoo := fakeYahoo(t, &paths)
	defer yahoo.Close()
	srv := &server{cfg: config.Config{YahooURL: yahoo.URL}, client: newHTTPClient()}
	mux := srv.mux(os.DirFS("../../web"))

	// missing ticker
	rr := httptest.NewRequest("GET", "/api/stock", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, rr)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing ticker: got %d, want 400", w.Code)
	}

	// 1d maps to 5m candles; "1w" normalizes to 1wk, the W timeframe: a year
	// of weekly candles
	rr = httptest.NewRequest("GET", "/api/stock?ticker=msft&range=1d", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, rr)
	if w.Code != http.StatusOK {
		t.Fatalf("stock: got %d, want 200: %s", w.Code, w.Body.String())
	}
	var data map[string]any
	if err := decodeJSON(w.Body, &data); err != nil {
		t.Fatal(err)
	}
	if data["symbol"] != "MSFT" || data["price"].(float64) != 415.25 {
		t.Errorf("bad payload: %v", data)
	}
	if data["range"] != "1d" {
		t.Errorf("range = %v, want 1d", data["range"])
	}
	candles, _ := data["candles"].([]any)
	if len(candles) != 2 {
		t.Errorf("candles = %d, want 2", len(candles))
	}
	news, _ := data["news"].([]any)
	if len(news) != 2 { // the empty-title item is dropped
		t.Errorf("news = %d, want 2", len(news))
	}
	if !strings.Contains(strings.Join(paths, "\n"), "range=1d&interval=5m") {
		t.Errorf("1d should request 5m candles, got %v", paths)
	}

	paths = nil
	rr = httptest.NewRequest("GET", "/api/stock?ticker=msft&range=1w", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, rr)
	if w.Code != http.StatusOK {
		t.Fatalf("stock 1w: got %d, want 200", w.Code)
	}
	if !strings.Contains(strings.Join(paths, "\n"), "range=1y&interval=1wk") {
		t.Errorf("1w should normalize to the W timeframe (1y of weekly candles), got %v", paths)
	}
}

func TestStockTool(t *testing.T) {
	yahoo := fakeYahoo(t, new([]string))
	defer yahoo.Close()
	srv := &server{cfg: config.Config{YahooURL: yahoo.URL}, client: newHTTPClient()}

	out := srv.runTool(httptest.NewRequest("GET", "/", nil), "stock_chart", map[string]any{"ticker": "msft"})
	if !strings.Contains(out, "MSFT") || !strings.Contains(out, "Microsoft") {
		t.Errorf("tool output missing symbol/name: %q", out)
	}
	if !strings.Contains(out, "415.25") {
		t.Errorf("tool output missing price: %q", out)
	}
	if !strings.Contains(out, "MSFT beats estimates") {
		t.Errorf("tool output missing news: %q", out)
	}
	if strings.Contains(out, "error:") {
		t.Errorf("unexpected error in tool output: %q", out)
	}

	out = srv.runTool(httptest.NewRequest("GET", "/", nil), "stock_chart", map[string]any{})
	if !strings.Contains(out, "error: missing ticker") {
		t.Errorf("missing ticker should error, got %q", out)
	}
}

func decodeJSON(r interface{ Read([]byte) (int, error) }, v any) error {
	return json.NewDecoder(r).Decode(v)
}
