package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/felixls/webai/config"
)

func testServer(engineURL string) *server {
	return &server{cfg: config.Config{Engine: engineURL}, client: newHTTPClient()}
}

func TestHealthEndpoints(t *testing.T) {
	srv := testServer("http://engine:8080")
	mux := srv.mux(os.DirFS("../../web"))
	for _, path := range []string{"/live", "/ready"} {
		rr := httptest.NewRequest("GET", path, nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, rr)
		if w.Code != http.StatusOK {
			t.Errorf("%s: got %d, want %d", path, w.Code, http.StatusOK)
		}
	}
}

// TestPWAInstallAssets: browsers fetch the web app manifest in CORS mode
// without credentials unless the link carries crossorigin="use-credentials".
// Without it, proxies that require authentication bounce the manifest fetch
// to a login page and Chrome on Android reports "this app cannot be installed".
func TestPWAInstallAssets(t *testing.T) {
	srv := testServer("http://engine:8080")
	mux := srv.mux(os.DirFS("../../web"))

	idx := httptest.NewRecorder()
	mux.ServeHTTP(idx, httptest.NewRequest("GET", "/", nil))
	if idx.Code != http.StatusOK {
		t.Fatalf("index: got %d, want 200", idx.Code)
	}
	if !strings.Contains(idx.Body.String(), `href="/manifest.webmanifest" crossorigin="use-credentials"`) {
		t.Error(`manifest link must carry crossorigin="use-credentials" so the OIDC proxy lets it through`)
	}

	man := httptest.NewRecorder()
	mux.ServeHTTP(man, httptest.NewRequest("GET", "/manifest.webmanifest", nil))
	if man.Code != http.StatusOK {
		t.Fatalf("manifest: got %d, want 200", man.Code)
	}
	if ct := man.Header().Get("Content-Type"); ct != "application/manifest+json" {
		t.Errorf("manifest content-type = %q, want application/manifest+json", ct)
	}
	if !strings.Contains(man.Body.String(), `"display": "standalone"`) {
		t.Error("manifest must declare display standalone")
	}
}

func TestNormalizeEngine(t *testing.T) {
	cases := []struct{ in, want string }{
		{"http://h:8080", "http://h:8080/v1"},
		{"http://h:8080/", "http://h:8080/v1"},
		{"http://h:8080/v1", "http://h:8080/v1"},
		{"http://h:8080/v1/", "http://h:8080/v1"},
		{"https://api.openai.com", "https://api.openai.com/v1"},
		{"https://api.openai.com/v1/", "https://api.openai.com/v1"},
	}
	for _, c := range cases {
		got, err := normalizeEngine(c.in, "")
		if err != nil {
			t.Fatalf("%q: %v", c.in, err)
		}
		if got.base != c.want {
			t.Errorf("%q: got %q, want %q", c.in, got.base, c.want)
		}
	}
	if _, err := normalizeEngine("", ""); err == nil {
		t.Error("empty URL should fail")
	}
	if _, err := normalizeEngine("h:8080", ""); err == nil {
		t.Error("hostless URL should fail")
	}
}

func TestModelsList(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("path = %q, want /v1/models", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("auth = %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"alpha"},{"id":"beta"}]}`)
	}))
	defer engine.Close()

	s := testServer(engine.URL)
	s.cfg.APIKey = "secret"

	rec := httptest.NewRecorder()
	s.handleModels(rec, httptest.NewRequest(http.MethodGet, "/api/models", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Models []string `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.Models, ",") != "alpha,beta" {
		t.Errorf("models = %v", got.Models)
	}
}

// fakeEngine serves /v1/chat/completions and requires Authorization
// "Bearer <key>" when key is not empty.
func fakeEngine(t *testing.T, key string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %q, want /v1/chat/completions", r.URL.Path)
		}
		if key != "" && r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"missing API key"}}`)
			return
		}
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model != "m1" {
			t.Errorf("model = %q, want m1", body.Model)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"he\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"llo\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
}

func TestChatUnauthorizedPromptsForKey(t *testing.T) {
	engine := fakeEngine(t, "secret")
	defer engine.Close()

	s := testServer(engine.URL)
	body := `{"model":"m1","messages":[],"stream":true}`

	req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.handleChat(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	var errResp struct {
		Error struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
		t.Fatal(err)
	}
	if errResp.Error.Code != "api_key_required" {
		t.Errorf("code = %q, want api_key_required", errResp.Error.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(body))
	req.Header.Set("X-Engine-Key", "secret")
	rec = httptest.NewRecorder()
	s.handleChat(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	out := rec.Body.String()
	if !strings.Contains(out, `"content":"he"`) || !strings.Contains(out, `"content":"llo"`) {
		t.Errorf("streamed body = %q", out)
	}
}

func TestChatUsesConfiguredKey(t *testing.T) {
	engine := fakeEngine(t, "secret")
	defer engine.Close()

	s := testServer(engine.URL)
	s.cfg.APIKey = "secret"

	req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"model":"m1","messages":[],"stream":true}`))
	rec := httptest.NewRecorder()
	s.handleChat(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
	}
}

func TestCapsReasoningEffortLevels(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/props" {
			t.Errorf("path = %q, want /v1/props", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"chat_template_caps":{"reasoning_effort_levels":["low","medium","high"]},"n_ctx":4096}`)
	}))
	defer engine.Close()

	s := testServer(engine.URL)
	rec := httptest.NewRecorder()
	s.handleCaps(rec, httptest.NewRequest(http.MethodGet, "/api/caps", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var got struct {
		Levels []string `json:"reasoning_effort_levels"`
		Ctx    int      `json:"context_size"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.Levels, ",") != "low,medium,high" {
		t.Errorf("levels = %v", got.Levels)
	}
	if got.Ctx != 4096 {
		t.Errorf("context_size = %d, want 4096", got.Ctx)
	}
}

func TestCapsEngineWithoutProps(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer engine.Close()

	s := testServer(engine.URL)
	rec := httptest.NewRecorder()
	s.handleCaps(rec, httptest.NewRequest(http.MethodGet, "/api/caps", nil))
	var got struct {
		Levels []string `json:"reasoning_effort_levels"`
		Ctx    int      `json:"context_size"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Levels) != 0 {
		t.Errorf("levels = %v, want empty", got.Levels)
	}
	if got.Ctx != 0 {
		t.Errorf("context_size = %d, want 0", got.Ctx)
	}
}

// TestChatToolLoop: the engine answers with a web_search tool call, the
// proxy runs it against the search API, feeds the result back and streams
// the final answer.
func TestChatToolLoop(t *testing.T) {
	search := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/search" {
			t.Errorf("search path = %q, want /api/search", r.URL.Path)
		}
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if payload["query"] != "llama.cpp" {
			t.Errorf("search query = %v", payload["query"])
		}
		_, _ = io.WriteString(w, `{"results":[{"title":"llama.cpp","url":"https://github.com/ggml-org/llama.cpp","snippet":"LLM inference in C/C++"}]}`)
	}))
	defer search.Close()

	var engineCalls int
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		engineCalls++
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		if engineCalls == 1 {
			if body["tools"] == nil {
				t.Errorf("first request did not advertise tools")
			}
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"web_search\",\"arguments\":\"{\\\"query\\\": \\\"llama.cpp\\\"}\"}}]}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		msgs, _ := body["messages"].([]any)
		found := false
		for _, m := range msgs {
			msg, _ := m.(map[string]any)
			if msg["role"] == "tool" {
				content, _ := msg["content"].(string)
				if strings.Contains(content, "ggml-org/llama.cpp") {
					found = true
				}
			}
		}
		if !found {
			t.Errorf("tool result message missing from second request (%d messages)", len(msgs))
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"It is a C/C++ library.\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer engine.Close()

	s := testServer(engine.URL)
	s.cfg.SearchURL = search.URL

	req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"messages":[{"role":"user","content":"what is llama.cpp?"}]}`))
	req.Header.Set("X-Web-Tools", "1")
	rec := httptest.NewRecorder()
	s.handleChat(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	if !strings.Contains(out, "It is a C/C++ library.") {
		t.Errorf("final content missing from %q", out)
	}
	if !strings.Contains(out, `"phase":"start"`) || !strings.Contains(out, `"phase":"result"`) {
		t.Errorf("tool events missing from %q", out)
	}
	if engineCalls != 2 {
		t.Errorf("engine calls = %d, want 2", engineCalls)
	}
}

// TestChatJSONEngineToolLoop: engines that ignore stream:true answer with
// plain JSON. When such an engine needs tool rounds the proxy switches the
// response to event-stream, so the UI still receives the tool events and
// the final answer as deltas.
func TestChatJSONEngineToolLoop(t *testing.T) {
	search := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"results":[{"title":"llama.cpp","url":"https://github.com/ggml-org/llama.cpp","snippet":"LLM inference in C/C++"}]}`)
	}))
	defer search.Close()

	var engineCalls int
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		engineCalls++
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if engineCalls == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{
						"content": "",
						"tool_calls": []map[string]any{{
							"id":       "call_1",
							"type":     "function",
							"function": map[string]any{"name": "web_search", "arguments": `{"query": "llama.cpp"}`},
						}},
					},
				}},
			})
			return
		}
		msgs, _ := body["messages"].([]any)
		found := false
		for _, m := range msgs {
			msg, _ := m.(map[string]any)
			if msg["role"] == "tool" {
				content, _ := msg["content"].(string)
				if strings.Contains(content, "ggml-org/llama.cpp") {
					found = true
				}
			}
		}
		if !found {
			t.Errorf("tool result message missing from second request")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": "It is a C/C++ library."}}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5},
		})
	}))
	defer engine.Close()

	s := testServer(engine.URL)
	s.cfg.SearchURL = search.URL

	req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"messages":[{"role":"user","content":"what is llama.cpp?"}]}`))
	req.Header.Set("X-Web-Tools", "1")
	rec := httptest.NewRecorder()
	s.handleChat(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Errorf("content type = %q, want event-stream after tool rounds", rec.Header().Get("Content-Type"))
	}
	out := rec.Body.String()
	if !strings.Contains(out, "It is a C/C++ library.") {
		t.Errorf("final content missing from %q", out)
	}
	if !strings.Contains(out, `"phase":"start"`) || !strings.Contains(out, `"phase":"result"`) {
		t.Errorf("tool events missing from %q", out)
	}
	if !strings.Contains(out, "data: [DONE]") {
		t.Errorf("[DONE] missing from %q", out)
	}
	if engineCalls != 2 {
		t.Errorf("engine calls = %d, want 2", engineCalls)
	}
}

// TestDropBrokenCalls: engines occasionally stream a tool call with an empty
// or partial function payload; those must not be sent back to the engine.
func TestDropBrokenCalls(t *testing.T) {
	calls := []toolCall{
		{id: "call_1", name: "web_search", args: `{"query":"x"}`},
		{id: "", name: "", args: ""},
		{id: "call_3", name: "web_fetch", args: `{"url":"http://x"}`},
	}
	got := dropBrokenCalls(calls)
	if len(got) != 2 {
		t.Fatalf("got %d calls, want 2: %+v", len(got), got)
	}
	if got[0].id != "call_1" || got[1].id != "call_3" {
		t.Errorf("wrong calls kept: %+v", got)
	}
}

// TestTrimToolResult: overlong results are cut, and the cut never splits a
// multi-byte rune.
func TestTrimToolResult(t *testing.T) {
	if got := trimToolResult("short"); got != "short" {
		t.Errorf("short result changed: %q", got)
	}
	long := strings.Repeat("é", maxFetchChars+100) // 2-byte runes
	got := trimToolResult(long)
	if !strings.HasSuffix(got, "\n...[truncated]") {
		t.Error("truncation marker missing")
	}
	body := strings.TrimSuffix(got, "\n...[truncated]")
	if len(body) > maxFetchChars {
		t.Errorf("body = %d chars, want <= %d", len(body), maxFetchChars)
	}
	if !utf8.ValidString(body) {
		t.Error("truncated body is not valid UTF-8")
	}
}

func TestParseFollowups(t *testing.T) {
	got := parseFollowups("1. What is a GGUF file?\n- How do I quantize a model?\n* Tell me about RoPE\nextra line four\n")
	want := []string{"What is a GGUF file?", "How do I quantize a model?", "Tell me about RoPE"}
	if len(got) != len(want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("followup %d = %q, want %q", i, got[i], want[i])
		}
	}

	got = parseFollowups(`["Tell me about GGUF?","How does RoPE work?"]`)
	if len(got) != 2 || got[0] != "Tell me about GGUF?" {
		t.Errorf("json array parse = %q", got)
	}

	got = parseFollowups("```\n1. Fenced question?\n```")
	if len(got) != 1 || got[0] != "Fenced question?" {
		t.Errorf("fenced parse = %q", got)
	}
}

func TestFollowups(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %q, want /v1/chat/completions", r.URL.Path)
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		msgs, _ := body["messages"].([]any)
		if len(msgs) != 1 {
			t.Errorf("messages = %d, want 1 flattened prompt", len(msgs))
		}
		if body["stream"] != false {
			t.Errorf("stream = %v, want false", body["stream"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"1. Tell me more about GGUF?\n2. How does quantization work?"}}]}`)
	}))
	defer engine.Close()

	s := testServer(engine.URL)

	req := httptest.NewRequest(http.MethodPost, "/api/followups", strings.NewReader(`{"model":"m1","messages":[{"role":"user","content":"what is llama.cpp?"},{"role":"assistant","content":"A C/C++ library."}]}`))
	rec := httptest.NewRecorder()
	s.handleFollowups(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Followups []string `json:"followups"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Followups) != 2 || got.Followups[0] != "Tell me more about GGUF?" || got.Followups[1] != "How does quantization work?" {
		t.Errorf("followups = %q", got.Followups)
	}
}

func TestNarrate(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %q, want /v1/chat/completions", r.URL.Path)
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		msgs, _ := body["messages"].([]any)
		if len(msgs) != 1 {
			t.Errorf("messages = %d, want 1 flattened prompt", len(msgs))
		}
		if body["stream"] != false {
			t.Errorf("stream = %v, want false", body["stream"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"The server has three point five gigabytes of memory and supports read or write access."}}]}`)
	}))
	defer engine.Close()

	s := testServer(engine.URL)

	req := httptest.NewRequest(http.MethodPost, "/api/narrate", strings.NewReader(`{"model":"m1","text":"The server has 3.5GB of memory and supports read/write access."}`))
	rec := httptest.NewRecorder()
	s.handleNarrate(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Text     string `json:"text"`
		Narrated bool   `json:"narrated"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Text, "three point five") {
		t.Errorf("narrated text = %q, want it rewritten", got.Text)
	}
	if !got.Narrated {
		t.Errorf("narrated = false, want true on engine success")
	}

	// empty text answers with empty text, engine untouched
	req = httptest.NewRequest(http.MethodPost, "/api/narrate", strings.NewReader(`{"text":"  "}`))
	rec = httptest.NewRecorder()
	s.handleNarrate(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"text":""`) || !strings.Contains(rec.Body.String(), `"narrated":false`) {
		t.Errorf("body = %s, want empty text and narrated false", rec.Body.String())
	}

	// engine failure answers with the original text but narrated=false, so
	// the browser reads it aloud without caching it as a successful narration
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer down.Close()
	s.cfg.Engine = down.URL
	req = httptest.NewRequest(http.MethodPost, "/api/narrate", strings.NewReader(`{"text":"The server has 3.5GB of memory."}`))
	rec = httptest.NewRecorder()
	s.handleNarrate(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Text != "The server has 3.5GB of memory." || got.Narrated {
		t.Errorf("body = %+v, want original text with narrated false", got)
	}
}

func TestChatImageForward(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		msgs, _ := body["messages"].([]any)
		if len(msgs) != 1 {
			t.Fatalf("messages = %d, want 1", len(msgs))
		}
		m, _ := msgs[0].(map[string]any)
		parts, ok := m["content"].([]any)
		if !ok || len(parts) != 2 {
			t.Fatalf("content = %v, want two parts", m["content"])
		}
		part, _ := parts[1].(map[string]any)
		if part["type"] != "image_url" {
			t.Errorf("second part = %v, want image_url", part)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"a cat\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer engine.Close()

	s := testServer(engine.URL)
	body := `{"model":"m1","messages":[{"role":"user","content":[{"type":"text","text":"what is this?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAA"}}]}],"stream":true}`
	rec := httptest.NewRecorder()
	s.handleChat(rec, httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "a cat") {
		t.Errorf("body = %q, want streamed content", rec.Body.String())
	}
}

func TestChatEngineUnreachable(t *testing.T) {
	s := testServer("http://127.0.0.1:1")

	req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"model":"m1"}`))
	rec := httptest.NewRecorder()
	s.handleChat(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
}

// TestChatCommandBackend: with WEBAI_CMD set, /api/chat runs the command
// instead of the engine and re-streams its markdown as SSE delta events.
func TestChatCommandBackend(t *testing.T) {
	s := testServer("http://engine:8080")
	s.cfg.Cmd = `printf 'hi from harness\nsecond line\n'`

	req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"model":"harness","messages":[{"role":"user","content":"x"}]}`))
	rec := httptest.NewRecorder()
	s.handleChat(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Errorf("content-type = %q, want text/event-stream", ct)
	}
	out := rec.Body.String()
	if !strings.Contains(out, "hi from harness") || !strings.Contains(out, "second line") {
		t.Errorf("harness output missing from %q", out)
	}
	if !strings.Contains(out, "[DONE]") {
		t.Errorf("stream not terminated in %q", out)
	}
}

// TestChatCommandBackendPayload: the command receives the browser's
// {model, messages} request as JSON on stdin.
func TestChatCommandBackendPayload(t *testing.T) {
	s := testServer("http://engine:8080")
	s.cfg.Cmd = `read req; printf '%s' "$req"` // echo the payload back as the answer

	req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"model":"harness","messages":[{"role":"user","content":"x"}]}`))
	rec := httptest.NewRecorder()
	s.handleChat(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	// the echoed payload arrives JSON-escaped inside the delta content
	if out := rec.Body.String(); !strings.Contains(out, `\"role\":\"user\"`) || !strings.Contains(out, `\"model\":\"harness\"`) {
		t.Errorf("payload missing from %q", out)
	}
}

// TestChatCommandBackendFailure: a command that fails before printing
// anything answers like an unreachable engine (502); its stderr is kept for
// the error message.
func TestChatCommandBackendFailure(t *testing.T) {
	s := testServer("http://engine:8080")
	s.cfg.Cmd = `echo boom >&2; exit 3`

	req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"model":"harness","messages":[]}`))
	rec := httptest.NewRecorder()
	s.handleChat(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "boom") {
		t.Errorf("error = %q, want it to carry the command's stderr", rec.Body.String())
	}
}

// TestModelsCommandBackend: with the command backend the picker offers the
// single "harness" entry instead of querying the engine.
func TestModelsCommandBackend(t *testing.T) {
	s := testServer("http://engine:8080")
	s.cfg.Cmd = "true"

	rec := httptest.NewRecorder()
	s.handleModels(rec, httptest.NewRequest(http.MethodGet, "/api/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var got struct {
		Models []string `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.Models, ",") != "harness" {
		t.Errorf("models = %v, want [harness]", got.Models)
	}
}

// TestNarrateCommandBackend: /api/narrate routes through the command backend
// too, and a command failure falls back to the original text.
func TestNarrateCommandBackend(t *testing.T) {
	s := testServer("http://engine:8080")

	s.cfg.Cmd = `printf 'The server has three point five gigabytes of memory.'`
	rec := httptest.NewRecorder()
	s.handleNarrate(rec, httptest.NewRequest(http.MethodPost, "/api/narrate", strings.NewReader(`{"model":"harness","text":"The server has 3.5GB of memory."}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "three point five") || !strings.Contains(rec.Body.String(), `"narrated":true`) {
		t.Errorf("body = %s, want the rewritten text", rec.Body.String())
	}

	s.cfg.Cmd = `exit 1`
	rec = httptest.NewRecorder()
	s.handleNarrate(rec, httptest.NewRequest(http.MethodPost, "/api/narrate", strings.NewReader(`{"model":"harness","text":"The server has 3.5GB of memory."}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"narrated":false`) {
		t.Errorf("body = %s, want the original text with narrated false", rec.Body.String())
	}
}

// TestTTSProxy: /api/tts forwards the text to kokoro's /audio/speech and
// streams the audio back; the key comes from the server config or the
// X-Web-Tts-Key header override.
func TestTTSProxy(t *testing.T) {
	var gotKey string
	var gotBody map[string]any
	kokoro := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/speech" {
			t.Errorf("path = %q, want /v1/audio/speech", r.URL.Path)
		}
		gotKey = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = io.WriteString(w, "mp3-bytes")
	}))
	defer kokoro.Close()

	s := testServer(kokoro.URL)
	s.cfg.TTSURL = kokoro.URL
	s.cfg.TTSKey = "srv-key"

	rec := httptest.NewRecorder()
	s.handleTTS(rec, httptest.NewRequest(http.MethodPost, "/api/tts", strings.NewReader(`{"text":"hello there"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if gotKey != "Bearer srv-key" {
		t.Errorf("auth = %q, want Bearer srv-key", gotKey)
	}
	if gotBody["model"] != "kokoro" || gotBody["input"] != "hello there" || gotBody["voice"] != "af_heart" || gotBody["response_format"] != "mp3" {
		t.Errorf("payload = %v", gotBody)
	}
	if rec.Body.String() != "mp3-bytes" {
		t.Errorf("body = %q, want the upstream audio", rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "audio/mpeg" {
		t.Errorf("content-type = %q, want audio/mpeg", ct)
	}

	// header key overrides the server key
	req := httptest.NewRequest(http.MethodPost, "/api/tts", strings.NewReader(`{"text":"hi"}`))
	req.Header.Set("X-Web-Tts-Key", "hdr-key")
	rec = httptest.NewRecorder()
	s.handleTTS(rec, req)
	if gotKey != "Bearer hdr-key" {
		t.Errorf("auth = %q, want Bearer hdr-key", gotKey)
	}

	// empty text is a bad request
	rec = httptest.NewRecorder()
	s.handleTTS(rec, httptest.NewRequest(http.MethodPost, "/api/tts", strings.NewReader(`{"text":"  "}`)))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("empty text status = %d, want 400", rec.Code)
	}
}

// TestTTSVoices: /api/tts/voices proxies kokoro's /audio/voices and
// normalizes both plain-string and {id, name} object forms; failures answer
// with an empty list so the browser keeps its fallback options.
func TestTTSVoices(t *testing.T) {
	var mode string
	var gotKey string
	kokoro := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mode != "empty" && r.URL.Path != "/v1/audio/voices" {
			t.Errorf("path = %q, want /v1/audio/voices", r.URL.Path)
		}
		gotKey = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		switch mode {
		case "objects":
			_, _ = io.WriteString(w, `{"voices":[{"id":"af_heart","name":"af_heart"},{"id":"bf_emma","name":"British female"}]}`)
		case "empty":
			_, _ = io.WriteString(w, `{"voices":[]}`)
		default: // strings
			_, _ = io.WriteString(w, `{"voices":["af_heart","af_bella"]}`)
		}
	}))
	defer kokoro.Close()

	s := testServer(kokoro.URL)
	s.cfg.TTSURL = kokoro.URL
	s.cfg.TTSKey = "srv-key"

	get := func() map[string]any {
		rec := httptest.NewRecorder()
		s.handleTTSVoices(rec, httptest.NewRequest(http.MethodGet, "/api/tts/voices", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		voices, _ := out["voices"].([]any)
		ids := make([]string, 0, len(voices))
		for _, v := range voices {
			sv, _ := v.(string)
			ids = append(ids, sv)
		}
		return map[string]any{"ids": ids}
	}

	out := get()
	if gotKey != "Bearer srv-key" {
		t.Errorf("auth = %q, want Bearer srv-key", gotKey)
	}
	if fmt.Sprint(out["ids"]) != "[af_heart af_bella]" {
		t.Errorf("voices = %v, want [af_heart af_bella]", out["ids"])
	}

	mode = "objects"
	out = get()
	if fmt.Sprint(out["ids"]) != "[af_heart bf_emma]" {
		t.Errorf("voices = %v, want [af_heart bf_emma]", out["ids"])
	}

	// upstream failure keeps the browser fallback
	mode = "empty"
	s.cfg.TTSURL = kokoro.URL + "/missing"
	out = get()
	if fmt.Sprint(out["ids"]) != "[]" {
		t.Errorf("voices = %v, want [] on failure", out["ids"])
	}
}
