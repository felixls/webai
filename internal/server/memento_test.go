package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/felixls/webai/config"
)

// fakeMemento stubs the Memento memory API (/api/v1/memory/*), asserting the
// API key on every call.
func fakeMemento(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/memory/query", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			http.Error(w, "bad key", http.StatusUnauthorized)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		q, _ := body["question"].(string)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answer": "answer about " + q,
			"stored": []string{"/profiles/felixls.md"},
		})
	})
	mux.HandleFunc("/api/v1/memory/search", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"path": "/profiles/felixls.md", "title": "felixls", "score": 0.01},
		})
	})
	mux.HandleFunc("/api/v1/memory/get", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		p, _ := body["path"].(string)
		if p != "/profiles/felixls.md" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"path": p, "content": "---\nTitle: felixls\n---\nbody"})
	})
	mux.HandleFunc("/api/v1/memory/add", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"queued": true, "queue_id": "q1", "pending": 2})
	})
	mux.HandleFunc("/api/v1/memory/update", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"queued": true, "queue_id": "q2", "pending": 1})
	})
	return httptest.NewServer(mux)
}

// newMementoServer builds a server pointed at the fake Memento API. The key
// is not part of the server config: the request carries it via
// X-Memento-Key — see mementoRequest.
func newMementoServer(url string) *server {
	return &server{cfg: config.Config{MementoURL: url}, client: newHTTPClient()}
}

// mementoRequest is a tool-loop request carrying the API key the way the
// browser sends it.
func mementoRequest(key string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/chat", nil)
	if key != "" {
		r.Header.Set("X-Memento-Key", key)
	}
	return r
}

// TestMemoryToolDefs: the five memory tools are advertised with required
// fields that mirror pi-memento-extension.
func TestMemoryToolDefs(t *testing.T) {
	defs := mementoToolDefs()
	if len(defs) != 5 {
		t.Fatalf("got %d tool defs, want 5", len(defs))
	}
	want := map[string][]string{
		"memory_query":  {"question"},
		"memory_search": {},
		"memory_get":    {"path"},
		"memory_add":    {"content"},
		"memory_update": {"instruction"},
	}
	seen := map[string]bool{}
	for _, d := range defs {
		fn, _ := d["function"].(map[string]any)
		name, _ := fn["name"].(string)
		seen[name] = true
		req, _ := fn["parameters"].(map[string]any)["required"].([]string)
		w := want[name]
		if len(req) != len(w) {
			t.Errorf("%s: required = %v, want %v", name, req, w)
			continue
		}
		for i := range req {
			if req[i] != w[i] {
				t.Errorf("%s: required = %v, want %v", name, req, w)
				break
			}
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("tool %s missing", name)
		}
	}
}

// TestMemoryTools: every tool maps to its REST endpoint and formats the
// response envelope the way the UI-facing tool text expects it.
func TestMemoryTools(t *testing.T) {
	ts := fakeMemento(t)
	defer ts.Close()
	srv := newMementoServer(ts.URL)
	r := mementoRequest("test-key")

	if got := srv.runTool(r, "memory_query", map[string]any{"question": "who is felixls"}); !strings.Contains(got, "answer about who is felixls") || !strings.Contains(got, "/profiles/felixls.md") {
		t.Errorf("memory_query result: %q", got)
	}
	if got := srv.runTool(r, "memory_query", map[string]any{}); got != "error: missing question" {
		t.Errorf("memory_query missing question: %q", got)
	}
	if got := srv.runTool(r, "memory_search", map[string]any{"query": "felixls"}); !strings.Contains(got, "/profiles/felixls.md") {
		t.Errorf("memory_search result: %q", got)
	}
	if got := srv.runTool(r, "memory_get", map[string]any{"path": "/profiles/felixls.md"}); !strings.Contains(got, "body") {
		t.Errorf("memory_get result: %q", got)
	}
	if got := srv.runTool(r, "memory_get", map[string]any{"path": "/nope.md"}); !strings.HasPrefix(got, "error: memento get") {
		t.Errorf("memory_get missing concept: %q", got)
	}
	add := srv.runTool(r, "memory_add", map[string]any{"content": "fact", "suggested_path": "/decisions/x.md"})
	if !strings.Contains(add, "Queued") || !strings.Contains(add, "q1") {
		t.Errorf("memory_add result: %q", add)
	}
	upd := srv.runTool(r, "memory_update", map[string]any{"instruction": "patch it"})
	if !strings.Contains(upd, "Queued") || !strings.Contains(upd, "q2") {
		t.Errorf("memory_update result: %q", upd)
	}
}

// TestChatMemoryToolsGating: the engine sees the memory tools only when the
// server has a Memento URL AND the browser sent an API key
// (X-Memento-Key) — the public build defaults the URL to empty, so without
// either side the tools stay hidden.
func TestChatMemoryToolsGating(t *testing.T) {
	var tools []map[string]any
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		tl, _ := body["tools"].([]any)
		for _, item := range tl {
			tool, _ := item.(map[string]any)
			tools = append(tools, tool)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": "done"}}},
		})
	}))
	defer engine.Close()

	advertisesMemoryQuery := func() bool {
		for _, tool := range tools {
			fn, _ := tool["function"].(map[string]any)
			if name, _ := fn["name"].(string); name == "memory_query" {
				return true
			}
		}
		return false
	}
	chatWith := func(headers map[string]string, mementoURL string) {
		tools = nil
		s := testServer(engine.URL)
		s.cfg.SearchURL = "http://unused"
		s.cfg.MementoURL = mementoURL
		req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("X-Web-Tools", "1")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		s.handleChat(httptest.NewRecorder(), req)
	}

	// no key anywhere (URL default alone does not enable the tools)
	chatWith(nil, "https://memento.example")
	if advertisesMemoryQuery() {
		t.Error("memory_query advertised without any API key")
	}

	// key but no URL (the public build's empty default)
	chatWith(map[string]string{"X-Memento-Key": "browser-key"}, "")
	if advertisesMemoryQuery() {
		t.Error("memory_query advertised without a Memento URL")
	}

	// URL + browser-side key via header
	chatWith(map[string]string{"X-Memento-Key": "browser-key"}, "https://memento.example")
	if !advertisesMemoryQuery() {
		t.Error("memory_query not advertised with URL and X-Memento-Key header")
	}
}

// TestMementoKeyHeader: the X-Memento-Key header drives memory tool calls;
// without it the tool explains itself instead of failing with a 401.
func TestMementoKeyHeader(t *testing.T) {
	ts := fakeMemento(t)
	defer ts.Close()
	srv := newMementoServer(ts.URL)
	r := mementoRequest("test-key")

	if got := srv.runTool(r, "memory_query", map[string]any{"question": "who"}); !strings.Contains(got, "answer about who") {
		t.Errorf("memory_query via header: %q", got)
	}
	r2 := mementoRequest("")
	if got := srv.runTool(r2, "memory_search", map[string]any{"query": "x"}); !strings.Contains(got, "API key not configured") {
		t.Errorf("memory_search without key: %q", got)
	}
}
