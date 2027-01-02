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

// maxToolRoundsPybox is the cap when the code interpreter is enabled: data
// analysis needs more iterate-on-errors rounds than plain web search.
const maxToolRoundsPybox = 8

// toolRoundCap returns the round cap for the server configuration.
func (s *server) toolRoundCap() int {
	if strings.TrimSpace(s.cfg.PyBoxURL) != "" {
		return maxToolRoundsPybox
	}
	return maxToolRounds
}

// maxFetchChars truncates web_fetch results so one page cannot blow up the
// engine context.
const maxFetchChars = 12000

// Memento timeouts: the deterministic endpoints (search, get, add, update)
// answer fast — add and update only enqueue — so a short timeout suffices.
// memory_query is LLM-backed (it synthesizes an answer from full concept
// content) and can take minutes on slow inference, so it gets a long one.
const (
	mementoTimeout      = 30 * time.Second
	mementoQueryTimeout = 5 * time.Minute
)

// toolCall is a function call accumulated from streamed deltas.
type toolCall struct {
	id   string
	name string
	args string
}

// webToolDefs are the OpenAI-format tool definitions offered to the engine.
// withPybox appends the code interpreter tools when the sandbox is on.
func webToolDefs() []map[string]any {
	return webToolDefsFor(true)
}

// webToolDefsFor builds the tool list; withPybox toggles the code
// interpreter tools, which only make sense when pybox is configured.
func webToolDefsFor(withPybox bool) []map[string]any {
	defs := []map[string]any{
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
	if withPybox {
		defs = append(defs, pyboxToolDefs()...)
	}
	return defs
}

// pyboxToolDefs are the code interpreter tools: run_python executes code in
// the sandbox with the conversation files mounted, list_files inspects them.
func pyboxToolDefs() []map[string]any {
	return []map[string]any{
		{
			"type": "function",
			"function": map[string]any{
				"name":        "run_python",
				"description": "Execute Python code in a sandbox (pandas, matplotlib, openpyxl, pdfplumber, reportlab, fpdf2, weasyprint available). All files attached to the conversation are mounted in the working directory — use list_files first to see them. Save charts as PNG (plt.savefig) and results as CSV/XLSX so the user gets downloadable files; the produced files appear as download cards under the answer. For document PDFs (reports, text, tables) write an HTML string and render it with weasyprint — weasyprint.HTML(string=html).write_pdf('doc.pdf') — so tables wrap and entities decode; add a small CSS block for styling. reportlab/fpdf2 only for simple one-offs. Never hand-roll raw PDF syntax and never draw text character-by-character with manual spacing; matplotlib PdfPages is for chart pages only. stdout is returned truncated. For pure SVG artwork, write a fenced svg block in the answer instead of running code.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"code":  map[string]any{"type": "string", "description": "Python code to run; the working directory holds the attached files"},
						"files": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional subset of file IDs to mount; omit to mount all conversation files"},
					},
					"required": []string{"code"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":        "list_files",
				"description": "List the files attached to this conversation (name, type, size) with a schema/preview for the tabular ones, so you can plan run_python calls without executing code.",
				"parameters": map[string]any{
					"type":       "object",
					"properties": map[string]any{},
				},
			},
		},
	}
}

// chatHint is the trailing system message of a tool-loop request: the fence
// conventions plus, when the sandbox is on and files are attached, the list
// of conversation files the code interpreter can use.
func (s *server) chatHint(r *http.Request) string {
	hint := widgetHint
	if strings.TrimSpace(s.cfg.PyBoxURL) != "" {
		if files := sessionFilesText(s.files.list(r.Header.Get("X-Session-Id"))); files != "" {
			hint += "\n\n" + files + "Use the run_python tool for cleaning, statistics and charts on these files when the user asks for analysis."
		}
	}
	return hint
}

// mementoToolDefs are the OpenAI-format definitions of the five Memento
// memory tools, offered alongside the web tools only when MEMENTO_URL is
// configured. They mirror pi-memento-extension: one small tool per
// /api/v1/memory endpoint, with genuinely required fields.
func mementoToolDefs() []map[string]any {
	return []map[string]any{
		{
			"type": "function",
			"function": map[string]any{
				"name":        "memory_query",
				"description": "Ask the Memento knowledge base a question and get an LLM-synthesized answer that reads full concept content. This is the default tool for retrieving, reading or summarizing stored knowledge; it may take a while. For raw keyword hits use memory_search.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"question": map[string]any{"type": "string", "description": "The question to answer from stored knowledge"},
					},
					"required": []string{"question"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":        "memory_search",
				"description": "Fast deterministic search over the Memento knowledge base (no LLM). Returns ranked concept hits (title/path/snippet) as JSON, not full content. Use it for cheap discovery or locating concept paths, then pass a hit's path to memory_get. An empty query lists all concepts.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query": map[string]any{"type": "string", "description": "Keyword query; empty for browse mode"},
						"type":  map[string]any{"type": "string", "description": "Filter by concept type (case-insensitive)"},
						"tag":   map[string]any{"type": "string", "description": "Comma-separated tag filter, e.g. 'config,go'"},
						"limit": map[string]any{"type": "integer", "description": "Maximum hits to return (default 20)"},
					},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":        "memory_get",
				"description": "Read the full content of one Memento concept by its bundle path — the 'path' value in memory_search hits (e.g. /profiles/felixls.md). Returns the concept's markdown including frontmatter. Deterministic, no LLM: use memory_search to find a path first.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{"type": "string", "description": "Bundle-relative concept path, e.g. '/profiles/felixls.md'"},
					},
					"required": []string{"path"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":        "memory_add",
				"description": "Persist new knowledge to the Memento KB — a fact, decision, preference or documentation. Stored asynchronously: queued and applied by a background worker after the queue idles (~10 minutes), so the response confirms only queuing — do not re-query or verify right after.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"content":        map[string]any{"type": "string", "description": "The knowledge to persist"},
						"suggested_path": map[string]any{"type": "string", "description": "Optional suggested bundle-relative path, e.g. '/decisions/deploy-on-fridays.md'"},
					},
					"required": []string{"content"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":        "memory_update",
				"description": "Update existing knowledge in the Memento KB when facts change or need correction. Stored asynchronously: queued and applied by a background worker (~10 minutes), so the response confirms only queuing — do not re-query or verify right after.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"instruction": map[string]any{"type": "string", "description": "What to update and how"},
					},
					"required": []string{"instruction"},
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

// runToolCalls executes the calls and returns the extended message list.
// It emits synthetic "tool" SSE events (the response is an event stream by
// the time the loop runs tool rounds) so the UI can show what the model is
// doing.
func (s *server) runToolCalls(w http.ResponseWriter, r *http.Request, calls []toolCall, messages []any) []any {
	rc := http.NewResponseController(w)
	emit := func(tool map[string]any) {
		b, err := json.Marshal(map[string]any{"tool": tool})
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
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

func (s *server) runTool(r *http.Request, name string, args map[string]any) string {
	switch name {
	case "web_search":
		return s.webSearch(r, args)
	case "web_fetch":
		return s.webFetch(r, args)
	case "run_python":
		return s.runPythonTool(r, args)
	case "list_files":
		return s.listFilesTool(r, args)
	case "stock_chart":
		return s.stockTool(r, args)
	case "weather_forecast":
		return s.weatherTool(r, args)
	case "product_search":
		return s.productTool(r, args)
	case "memory_query", "memory_search", "memory_get", "memory_add", "memory_update":
		return s.memoryTool(r, name, args)
	default:
		return "error: unknown tool " + name
	}
}

// postMemento calls a Memento memory endpoint (/api/v1/memory/<op>) on the
// resolved target and returns the decoded JSON response (an object or,
// for /search, an array of hits).
func (s *server) postMemento(r *http.Request, t mementoTarget, op string, payload map[string]any, timeout time.Duration) (any, error) {
	base := strings.TrimRight(strings.TrimSpace(t.base), "/")
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v1/memory/"+op, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	setAuth(req, t.apiKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("memento %s: %s: %s", op, resp.Status, strings.TrimSpace(string(b)))
	}
	var out any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// memoryTool executes one of the five memory tools. memory_query is the
// LLM-backed endpoint and may take minutes; the rest are deterministic and
// fast (add/update only enqueue). The URL is backend config; the key comes
// only from the browser's X-Memento-Key header.
func (s *server) memoryTool(r *http.Request, name string, args map[string]any) string {
	mem := s.resolveMemento(r)
	if mem.apiKey == "" {
		return "error: memento API key not configured — set it in Settings (the browser sends X-Memento-Key)"
	}
	if strings.TrimSpace(mem.base) == "" {
		return "error: memento URL not configured — set -memento / MEMENTO_URL on the server"
	}
	switch name {
	case "memory_query":
		q, _ := args["question"].(string)
		if strings.TrimSpace(q) == "" {
			return "error: missing question"
		}
		res, err := s.postMemento(r, mem, "query", map[string]any{"question": q}, mementoQueryTimeout)
		if err != nil {
			return "error: " + err.Error()
		}
		return formatMementoQuery(res)
	case "memory_search":
		payload := map[string]any{"query": ""}
		if q, _ := args["query"].(string); q != "" {
			payload["query"] = q
		}
		if t, _ := args["type"].(string); t != "" {
			payload["type"] = t
		}
		if tag, _ := args["tag"].(string); tag != "" {
			payload["tag"] = tag
		}
		if n, ok := args["limit"].(float64); ok && n > 0 {
			payload["limit"] = int(n)
		}
		res, err := s.postMemento(r, mem, "search", payload, mementoTimeout)
		if err != nil {
			return "error: " + err.Error()
		}
		b, err := json.Marshal(res)
		if err != nil {
			return "error: " + err.Error()
		}
		return string(b)
	case "memory_get":
		path, _ := args["path"].(string)
		if strings.TrimSpace(path) == "" {
			return "error: missing path"
		}
		res, err := s.postMemento(r, mem, "get", map[string]any{"path": path}, mementoTimeout)
		if err != nil {
			return "error: " + err.Error()
		}
		m, _ := res.(map[string]any)
		if content, _ := m["content"].(string); content != "" {
			return content
		}
		return "(empty concept)"
	case "memory_add":
		content, _ := args["content"].(string)
		if strings.TrimSpace(content) == "" {
			return "error: missing content"
		}
		payload := map[string]any{"content": content}
		if p, _ := args["suggested_path"].(string); p != "" {
			payload["suggested_path"] = p
		}
		res, err := s.postMemento(r, mem, "add", payload, mementoTimeout)
		if err != nil {
			return "error: " + err.Error()
		}
		return formatMementoMutation(res)
	case "memory_update":
		instruction, _ := args["instruction"].(string)
		if strings.TrimSpace(instruction) == "" {
			return "error: missing instruction"
		}
		res, err := s.postMemento(r, mem, "update", map[string]any{"instruction": instruction}, mementoTimeout)
		if err != nil {
			return "error: " + err.Error()
		}
		return formatMementoMutation(res)
	}
	return "error: unknown tool " + name
}

// formatMementoQuery formats the /query envelope (answer + optional stored
// concept paths).
func formatMementoQuery(res any) string {
	m, _ := res.(map[string]any)
	answer, _ := m["answer"].(string)
	parts := []string{answer}
	if stored, ok := m["stored"].([]any); ok && len(stored) > 0 {
		lines := make([]string, 0, len(stored))
		for _, p := range stored {
			lines = append(lines, fmt.Sprint(p))
		}
		parts = append(parts, "Stored:\n"+strings.Join(lines, "\n"))
	}
	return strings.Join(parts, "\n\n")
}

// formatMementoMutation formats the /add and /update envelopes. Mutations
// are async: the server queues them and returns {queued, queue_id, pending},
// so the tool text says so explicitly — the model must not re-query right
// after.
func formatMementoMutation(res any) string {
	m, _ := res.(map[string]any)
	if queued, _ := m["queued"].(bool); queued {
		id, _ := m["queue_id"].(string)
		pending := 1
		if p, ok := m["pending"].(float64); ok && p > 0 {
			pending = int(p)
		}
		return fmt.Sprintf("Queued. The memory will be stored by a background worker after the queue idles (~10 minutes) — "+
			"it is NOT visible yet (queue id: %s, %d pending). "+
			"Do not re-query or verify it; mention to the user that it will be stored soon.", id, pending)
	}
	summary, _ := m["summary"].(string)
	if files, ok := m["files_changed"].([]any); ok && len(files) > 0 {
		lines := make([]string, 0, len(files))
		for _, f := range files {
			lines = append(lines, fmt.Sprint(f))
		}
		return summary + "\n\nChanged:\n" + strings.Join(lines, "\n")
	}
	return summary
}

// postSearchAPI calls the agent-search service, the same backend the pi
// web-search and web-fetch tools use. The Ctx variant lets the research
// goroutine (detached from any request) share the same code.
func (s *server) postSearchAPI(r *http.Request, path string, payload map[string]any, timeout time.Duration) (map[string]any, error) {
	return s.postSearchAPICtx(r.Context(), path, payload, timeout)
}

func (s *server) postSearchAPICtx(ctx context.Context, path string, payload map[string]any, timeout time.Duration) (map[string]any, error) {
	base := strings.TrimRight(strings.TrimSpace(s.cfg.SearchURL), "/")
	if base == "" {
		return nil, fmt.Errorf("search API not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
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
