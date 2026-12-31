package server

// Yahoo Finance backed stock data: the stock_chart tool feeds the model a
// compact quote/summary, and GET /api/stock feeds the browser chart widget
// the candles and news it renders.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/felixls/webai/config"
)

const (
	yahooUserAgent = "Mozilla/5.0 (compatible; webai/1.0)"
	// newsCount is how many headlines ride along with every quote.
	newsCount = 8
)

// stockRangeIntervals maps a chart range to the Yahoo request serving it:
// the window (range) plus the candle interval. W and M are weekly and
// monthly timeframes, so they pick their own window and bar interval
// instead of slicing daily bars into one week or one month.
type yahooChartSpec struct {
	win      string
	interval string
}

var stockRangeIntervals = map[string]yahooChartSpec{
	"1d":  {"1d", "5m"},
	"5d":  {"5d", "60m"},
	"1wk": {"1y", "1wk"}, // W timeframe: a year of weekly candles
	"1mo": {"5y", "1mo"}, // M timeframe: five years of monthly candles
	"ytd": {"ytd", "1d"},
	"1y":  {"1y", "1d"},
	"5y":  {"5y", "1wk"},
	"max": {"max", "1mo"},
}

// normalizeStockRange maps whatever the model or browser sent onto one of the
// supported ranges; anything unknown becomes 1mo, the widget default.
func normalizeStockRange(rng string) string {
	rng = strings.ToLower(strings.TrimSpace(rng))
	switch rng {
	case "":
		return "1mo"
	case "1w":
		return "1wk"
	case "all":
		return "max"
	}
	if _, ok := stockRangeIntervals[rng]; ok {
		return rng
	}
	return "1mo"
}

// stock cache: quotes move slowly, and range switching should not hammer
// Yahoo. Short ranges get a shorter TTL than historical ones.
type stockCacheEntry struct {
	at      time.Time
	payload map[string]any
}

var (
	stockCacheMu sync.Mutex
	stockCache   = map[string]stockCacheEntry{}
)

func stockTTL(rng string) time.Duration {
	if rng == "1d" || rng == "5d" {
		return 60 * time.Second
	}
	return 10 * time.Minute
}

func metaFloat(m map[string]any, key string) float64 {
	if v, ok := m[key].(float64); ok {
		return v
	}
	return 0
}

func metaStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

type yahooChartResp struct {
	Chart struct {
		Result []struct {
			Meta       map[string]any `json:"meta"`
			Timestamp  []int64        `json:"timestamp"`
			Indicators struct {
				Quote []struct {
					Open   []float64 `json:"open"`
					High   []float64 `json:"high"`
					Low    []float64 `json:"low"`
					Close  []float64 `json:"close"`
					Volume []float64 `json:"volume"`
				} `json:"quote"`
			} `json:"indicators"`
		} `json:"result"`
		Error *struct {
			Description string `json:"description"`
		} `json:"error"`
	} `json:"chart"`
}

type yahooNewsItem struct {
	Title               string `json:"title"`
	Publisher           string `json:"publisher"`
	Link                string `json:"link"`
	ClickThroughLink    string `json:"clickThroughLink"`
	ProviderPublishTime int64  `json:"providerPublishTime"`
}

type yahooNewsResp struct {
	News []yahooNewsItem `json:"news"`
}

// getJSON does one GET against the Yahoo base and decodes the body into v.
func (s *server) getJSON(r *http.Request, path string, timeout time.Duration, v any) error {
	base := strings.TrimRight(strings.TrimSpace(s.cfg.YahooURL), "/")
	if base == "" {
		base = config.DefaultYahooURL
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", yahooUserAgent)
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("yahoo %s: %s", path, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(v)
}

// stockData fetches (or serves from cache) the full payload for one ticker
// and range: quote header, OHLCV candles and related news.
func (s *server) stockData(r *http.Request, ticker, rng string) (map[string]any, error) {
	key := strings.ToUpper(ticker) + ":" + rng
	stockCacheMu.Lock()
	if e, ok := stockCache[key]; ok && time.Since(e.at) < stockTTL(rng) {
		stockCacheMu.Unlock()
		return e.payload, nil
	}
	stockCacheMu.Unlock()

	spec := stockRangeIntervals[rng]
	var chart yahooChartResp
	path := fmt.Sprintf("/v8/finance/chart/%s?range=%s&interval=%s&includePrePost=false",
		url.PathEscape(ticker), spec.win, spec.interval)
	if err := s.getJSON(r, path, 20*time.Second, &chart); err != nil {
		return nil, err
	}
	if chart.Chart.Error != nil && chart.Chart.Error.Description != "" {
		return nil, fmt.Errorf("yahoo chart: %s", chart.Chart.Error.Description)
	}
	if len(chart.Chart.Result) == 0 {
		return nil, fmt.Errorf("yahoo chart: no data for %q", ticker)
	}
	res := chart.Chart.Result[0]
	meta := res.Meta

	// candles as [ts, open, high, low, close, volume]; slots Yahoo leaves
	// null (missing bars) are dropped.
	var candles [][]float64
	if len(res.Indicators.Quote) > 0 {
		q := res.Indicators.Quote[0]
		for i, ts := range res.Timestamp {
			if i >= len(q.Close) || q.Close[i] == 0 {
				continue
			}
			at := func(a []float64, fallback float64) float64 {
				if i < len(a) && a[i] != 0 {
					return a[i]
				}
				return fallback
			}
			c := q.Close[i]
			o := at(q.Open, c)
			h := at(q.High, c)
			l := at(q.Low, c)
			vol := at(q.Volume, 0)
			candles = append(candles, []float64{float64(ts), o, h, l, c, vol})
		}
	}

	price := metaFloat(meta, "regularMarketPrice")
	prevClose := metaFloat(meta, "chartPreviousClose")
	if prevClose == 0 {
		prevClose = metaFloat(meta, "previousClose")
	}
	change := price - prevClose
	changePct := 0.0
	if prevClose != 0 {
		changePct = change / prevClose * 100
	}

	// news is best effort: a failing search endpoint just means no headlines
	var news []map[string]any
	var nresp yahooNewsResp
	if err := s.getJSON(r, fmt.Sprintf("/v1/finance/search?q=%s&quotesCount=0&newsCount=%d",
		url.QueryEscape(ticker), newsCount), 10*time.Second, &nresp); err == nil {
		for _, item := range nresp.News {
			link := item.Link
			if link == "" {
				link = item.ClickThroughLink
			}
			if strings.TrimSpace(item.Title) == "" {
				continue
			}
			n := map[string]any{"title": item.Title, "publisher": item.Publisher, "link": link}
			if item.ProviderPublishTime > 0 {
				n["time"] = item.ProviderPublishTime
			}
			news = append(news, n)
		}
	}

	payload := map[string]any{
		"symbol":    metaStr(meta, "symbol"),
		"name":      metaStr(meta, "longName", "shortName"),
		"currency":  metaStr(meta, "currency"),
		"exchange":  metaStr(meta, "fullExchangeName", "exchangeName"),
		"price":     price,
		"prevClose": prevClose,
		"change":    change,
		"changePct": changePct,
		"candles":   candles,
		"news":      news,
	}
	stockCacheMu.Lock()
	stockCache[key] = stockCacheEntry{at: time.Now(), payload: payload}
	stockCacheMu.Unlock()
	return payload, nil
}

// handleStock serves GET /api/stock?ticker=X&range=Y for the chart widget.
func (s *server) handleStock(w http.ResponseWriter, r *http.Request) {
	ticker := strings.TrimSpace(r.URL.Query().Get("ticker"))
	if ticker == "" {
		writeError(w, http.StatusBadRequest, "ticker is required", "")
		return
	}
	rng := normalizeStockRange(r.URL.Query().Get("range"))
	data, err := s.stockData(r, strings.ToUpper(ticker), rng)
	if err != nil {
		writeError(w, http.StatusBadGateway, "yahoo unreachable: "+err.Error(), "")
		return
	}
	data["range"] = rng
	writeJSON(w, http.StatusOK, data)
}

// stockTool is the stock_chart tool result: a compact text summary the model
// answers from, while the browser renders the interactive widget from the
// same cached payload via /api/stock.
func (s *server) stockTool(r *http.Request, args map[string]any) string {
	ticker, _ := args["ticker"].(string)
	ticker = strings.TrimSpace(ticker)
	if ticker == "" {
		return "error: missing ticker"
	}
	rng := normalizeStockRange(func() string {
		v, _ := args["range"].(string)
		return v
	}())
	data, err := s.stockData(r, strings.ToUpper(ticker), rng)
	if err != nil {
		return "error: " + err.Error()
	}

	var b strings.Builder
	name, _ := data["name"].(string)
	sym, _ := data["symbol"].(string)
	if sym == "" {
		sym = strings.ToUpper(ticker)
	}
	cur, _ := data["currency"].(string)
	exch, _ := data["exchange"].(string)
	if name != "" {
		fmt.Fprintf(&b, "%s (%s", sym, name)
		if exch != "" {
			fmt.Fprintf(&b, ", %s", exch)
		}
		b.WriteString(")\n")
	} else {
		fmt.Fprintf(&b, "%s\n", sym)
	}
	price, _ := data["price"].(float64)
	prev, _ := data["prevClose"].(float64)
	change, _ := data["change"].(float64)
	pct, _ := data["changePct"].(float64)
	sign := "+"
	if change < 0 {
		sign = "-"
	}
	fmt.Fprintf(&b, "Last %.2f %s (prev close %.2f): %s%.2f (%s%.2f%%)\n",
		price, cur, prev, sign, absF(change), sign, absF(pct))
	if candles, _ := data["candles"].([][]float64); len(candles) > 0 {
		high, low := candles[0][2], candles[0][3]
		for _, c := range candles {
			if c[2] > high {
				high = c[2]
			}
			if c[3] < low {
				low = c[3]
			}
		}
		fmt.Fprintf(&b, "Range high/low over %s: %.2f / %.2f (%d candles)\n", rng, high, low, len(candles))
	}
	fmt.Fprintf(&b, "An interactive chart of this data is shown to the user with range switching (1D..MAX), line/candlestick view and a measure tool; discuss the numbers, do not draw the chart.\n")
	if news, _ := data["news"].([]map[string]any); len(news) > 0 {
		b.WriteString("Recent news:\n")
		for i, n := range news {
			title, _ := n["title"].(string)
			pub, _ := n["publisher"].(string)
			if pub != "" {
				fmt.Fprintf(&b, "- %s (%s)\n", title, pub)
			} else {
				fmt.Fprintf(&b, "- %s\n", title)
			}
			if i == newsCount-1 {
				break
			}
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func absF(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}
