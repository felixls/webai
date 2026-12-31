package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// maxToolRounds caps how many tool-call rounds one chat request may run.
const maxToolRounds = 5

// maxFetchChars truncates web_fetch results so one page cannot blow up the
// engine context.
const maxFetchChars = 12000

// toolCall is a function call accumulated from streamed deltas.
type toolCall struct {
	id   string
	name string
	args string
}

// webToolDefs are the OpenAI-format tool definitions offered to the engine.
func webToolDefs() []map[string]any {
	return []map[string]any{
		{
			"type": "function",
			"function": map[string]any{
				"name":        "web_search",
				"description": "Search the public web. Returns numbered results with title, URL and snippet.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query": map[string]any{"type": "string", "description": "Search query"},
						"count": map[string]any{"type": "integer", "description": "Number of results (default 3, max 10)"},
					},
					"required": []string{"query"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":        "stock_chart",
				"description": "Fetch the quote, price history and recent news for a stock ticker from Yahoo Finance (e.g. AAPL, TSLA, MSFT, ^GSPC, BTC-USD, EURUSD=X). Call this whenever the user asks about a stock's price, performance, history or chart. In the answer, place a fenced block whose language is stock-chart and whose first line is the ticker (optionally followed by an initial range, e.g. 'stock-chart\nDELL\n1y') where the chart should appear: the UI replaces it with an interactive candlestick/line chart with range switching (1D..MAX) and a measure tool.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"ticker": map[string]any{"type": "string", "description": "Yahoo Finance ticker symbol, e.g. AAPL or BTC-USD"},
						"range": map[string]any{
							"type":        "string",
							"description": "Initial chart range (the user can switch it in the UI)",
							"enum":        []string{"1d", "5d", "1wk", "1mo", "ytd", "1y", "5y", "max"},
						},
					},
					"required": []string{"ticker"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":        "weather_forecast",
				"description": "Fetch the current conditions and a multi-day forecast for a place (city or town worldwide, e.g. Dublin, Tokyo, New York) from Open-Meteo: temperature, humidity, wind, pressure, visibility, precipitation, sun position, air quality and space weather. Call this whenever the user asks about the weather. In the answer, place a fenced block whose language is weather and whose first line is the place name, e.g. 'weather\nDublin', where the forecast should appear: the UI replaces it with an interactive widget offering today, this week and next-10-days views.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"place": map[string]any{"type": "string", "description": "Place name to geocode, e.g. Dublin or Tokyo"},
					},
					"required": []string{"place"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":        "product_search",
				"description": "Search shopping sites (amazon, ebay, idealo, ...), review articles and YouTube video reviews for a product. Returns one offer list per shop plus review and video headlines. Call this whenever the user asks about a product, its price, reviews or comparisons, even if you already know the candidates from memory: the fenced block it enables is what renders the interactive widget. In the answer, place a fenced block whose language is product and whose first line is the product query, e.g. 'product\nmechanical keyboard', and write a short markdown comparison table for the best candidates plus a recommendation.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query": map[string]any{"type": "string", "description": "Product name or query, e.g. mechanical keyboard or Sony WH-1000XM5"},
					},
					"required": []string{"query"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":        "web_fetch",
				"description": "Fetch a public web page and return its readable content as markdown.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"url": map[string]any{"type": "string", "description": "URL to fetch"},
					},
					"required": []string{"url"},
				},
			},
		},
	}
}

// normalizeToolCallIDs fills in ids the engine left empty, so the assistant
// message and the tool results agree.
func normalizeToolCallIDs(calls []toolCall) {
	for i := range calls {
		if calls[i].id == "" {
			calls[i].id = fmt.Sprintf("call_%s_%d", calls[i].name, i)
		}
	}
}

// dropBrokenCalls removes tool calls the engine streamed without a proper
// function payload (no name, no id): sending those back verbatim can make
// some engines stall after the tool results.
func dropBrokenCalls(calls []toolCall) []toolCall {
	var ok []toolCall
	for _, c := range calls {
		if c.name != "" || c.id != "" {
			ok = append(ok, c)
		}
	}
	return ok
}

// trimToolResult cuts an overlong tool result so the follow-up prompt fits
// the engine context. maxFetchChars bytes can split a UTF-8 sequence, so the
// cut is rounded back to a rune boundary.
func trimToolResult(s string) string {
	if len(s) <= maxFetchChars {
		return s
	}
	cut := maxFetchChars
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n...[truncated]"
}

func assistantToolMessage(content string, calls []toolCall) map[string]any {
	tcs := make([]map[string]any, 0, len(calls))
	for _, c := range calls {
		tcs = append(tcs, map[string]any{
			"id":       c.id,
			"type":     "function",
			"function": map[string]any{"name": c.name, "arguments": c.args},
		})
	}
	msg := map[string]any{"role": "assistant", "tool_calls": tcs}
	if content != "" {
		msg["content"] = content
	}
	return msg
}

func toolArgs(c toolCall) map[string]any {
	args := map[string]any{}
	if c.args != "" {
		_ = json.Unmarshal([]byte(c.args), &args)
	}
	return args
}

// runToolCalls executes the calls and returns the extended message list. On
// the streaming path it also emits synthetic "tool" SSE events so the UI can
// show what the model is doing.
func (s *server) runToolCalls(w http.ResponseWriter, r *http.Request, calls []toolCall, messages []any) []any {
	rc := http.NewResponseController(w)
	emit := func(tool map[string]any) {
		b, err := json.Marshal(map[string]any{"tool": tool})
		if err != nil {
			return
		}
		_, _ = w.Write(append(b, '\n', '\n'))
		_ = rc.Flush()
	}
	for _, c := range calls {
		args := toolArgs(c)
		emit(map[string]any{"id": c.id, "name": c.name, "args": args, "phase": "start"})
		result := s.runTool(r, c.name, args)
		emit(map[string]any{"id": c.id, "name": c.name, "phase": "result", "result": result})
		messages = append(messages, map[string]any{
			"role":         "tool",
			"tool_call_id": c.id,
			"content":      trimToolResult(result),
		})
	}
	return messages
}

// appendToolResults is runToolCalls without the UI events, for engines that
// answer with plain JSON.
func (s *server) appendToolResults(r *http.Request, calls []toolCall, messages []any) []any {
	for _, c := range calls {
		messages = append(messages, map[string]any{
			"role":         "tool",
			"tool_call_id": c.id,
			"content":      trimToolResult(s.runTool(r, c.name, toolArgs(c))),
		})
	}
	return messages
}

func (s *server) runTool(r *http.Request, name string, args map[string]any) string {
	switch name {
	case "web_search":
		return s.webSearch(r, args)
	case "web_fetch":
		return s.webFetch(r, args)
	case "stock_chart":
		return s.stockTool(r, args)
	case "weather_forecast":
		return s.weatherTool(r, args)
	case "product_search":
		return s.productTool(r, args)
	default:
		return "error: unknown tool " + name
	}
}

// postSearchAPI calls the agent-search service, the same backend the pi
// web-search and web-fetch tools use.
func (s *server) postSearchAPI(r *http.Request, path string, payload map[string]any, timeout time.Duration) (map[string]any, error) {
	base := strings.TrimRight(strings.TrimSpace(s.cfg.SearchURL), "/")
	if base == "" {
		return nil, fmt.Errorf("search API not configured")
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("search API %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *server) webSearch(r *http.Request, args map[string]any) string {
	query, _ := args["query"].(string)
	if strings.TrimSpace(query) == "" {
		return "error: missing query"
	}
	payload := map[string]any{"query": query}
	if n, ok := args["count"].(float64); ok && n > 0 {
		payload["count"] = int(n)
	}
	out, err := s.postSearchAPI(r, "/api/search", payload, 20*time.Second)
	if err != nil {
		return "error: " + err.Error()
	}
	results, _ := out["results"].([]any)
	if len(results) == 0 {
		return "no results"
	}
	var b strings.Builder
	for i, item := range results {
		res, _ := item.(map[string]any)
		title, _ := res["title"].(string)
		u, _ := res["url"].(string)
		snippet, _ := res["snippet"].(string)
		fmt.Fprintf(&b, "%d. %s\n   %s\n   %s\n\n", i+1, title, u, snippet)
	}
	return strings.TrimRight(b.String(), "\n")
}

func (s *server) webFetch(r *http.Request, args map[string]any) string {
	u, _ := args["url"].(string)
	if strings.TrimSpace(u) == "" {
		return "error: missing url"
	}
	out, err := s.postSearchAPI(r, "/api/fetch", map[string]any{"url": u}, 40*time.Second)
	if err != nil {
		return "error: " + err.Error()
	}
	title, _ := out["title"].(string)
	content, _ := out["content"].(string)
	content = trimToolResult(content)
	if title != "" {
		return "# " + title + "\n\n" + content
	}
	return content
}

func choiceFromData(data map[string]any) map[string]any {
	arr, _ := data["choices"].([]any)
	if len(arr) == 0 {
		return nil
	}
	c, _ := arr[0].(map[string]any)
	return c
}

func toolCallsFromChoice(choice map[string]any) []toolCall {
	if choice == nil {
		return nil
	}
	msg, _ := choice["message"].(map[string]any)
	if msg == nil {
		return nil
	}
	arr, _ := msg["tool_calls"].([]any)
	var calls []toolCall
	for _, item := range arr {
		tc, _ := item.(map[string]any)
		if tc == nil {
			continue
		}
		fn, _ := tc["function"].(map[string]any)
		name, _ := fn["name"].(string)
		args, _ := fn["arguments"].(string)
		id, _ := tc["id"].(string)
		calls = append(calls, toolCall{id: id, name: name, args: args})
	}
	return calls
}

func choiceContent(choice map[string]any) string {
	if choice == nil {
		return ""
	}
	msg, _ := choice["message"].(map[string]any)
	if msg == nil {
		return ""
	}
	s, _ := msg["content"].(string)
	return s
}
