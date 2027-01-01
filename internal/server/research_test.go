package server

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/felixls/webai/config"
)

// researchTestServer wires a fake engine (plan + synthesize) and a fake
// agent-search (search + fetch).
func researchTestServer(t *testing.T, planReply, synthReply string, searchHits []map[string]any) *server {
	t.Helper()
	eng := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		system := ""
		if len(body.Messages) > 0 {
			system = body.Messages[0].Content
		}
		reply := synthReply
		if strings.Contains(system, "planning stage") {
			reply = planReply
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": reply}}},
		})
	}))
	t.Cleanup(eng.Close)

	search := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/search":
			writeJSON(w, http.StatusOK, map[string]any{"results": searchHits})
		case "/api/fetch":
			var body struct {
				URL string `json:"url"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			writeJSON(w, http.StatusOK, map[string]any{
				"title":   "Page for " + body.URL,
				"content": "content of " + body.URL,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(search.Close)

	return &server{
		cfg: config.Config{
			Engine:    eng.URL,
			SearchURL: search.URL,
		},
		client:   newHTTPClient(),
		files:    newFileStore(),
		research: newResearchStore(),
	}
}

func TestResearchJobFlow(t *testing.T) {
	hits := []map[string]any{
		{"title": "A", "url": "http://a.example/"},
		{"title": "B", "url": "http://b.example/"},
	}
	srv := researchTestServer(t, "q1\nq2\nq3", "## Summary\nAll good [1].", hits)
	mux := srv.mux(os.DirFS("../../web"))

	rr := httptest.NewRequest("POST", "/api/research", strings.NewReader(`{"query":"test question"}`))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, rr)
	if w.Code != http.StatusAccepted {
		t.Fatalf("start: got %d, want 202", w.Code)
	}
	var started struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &started); err != nil || started.ID == "" {
		t.Fatalf("bad start response: %s", w.Body.String())
	}

	// poll until done (the loop runs in a goroutine)
	var job map[string]any
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rr = httptest.NewRequest("GET", "/api/research/"+started.ID, nil)
		w = httptest.NewRecorder()
		mux.ServeHTTP(w, rr)
		if w.Code != http.StatusOK {
			t.Fatalf("get: got %d body=%s", w.Code, w.Body.String())
		}
		if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
			t.Fatal(err)
		}
		if job["status"] == "done" || job["status"] == "error" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if job["status"] != "done" {
		t.Fatalf("job status = %v (error: %v)", job["status"], job["error"])
	}
	report, _ := job["report"].(string)
	if !strings.Contains(report, "## Summary") || !strings.Contains(report, "## Sources") {
		t.Errorf("report malformed:\n%s", report)
	}
	sources, _ := job["sources"].([]any)
	if len(sources) != 2 {
		t.Errorf("sources = %d, want 2 (deduped)", len(sources))
	}
	steps, _ := job["steps"].([]any)
	if len(steps) < 3 {
		t.Errorf("steps = %d, want plan/search/fetch entries", len(steps))
	}
}

func TestResearchValidation(t *testing.T) {
	srv := researchTestServer(t, "q", "r", nil)
	mux := srv.mux(os.DirFS("../../web"))

	rr := httptest.NewRequest("POST", "/api/research", strings.NewReader(`{}`))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, rr)
	if w.Code != http.StatusBadRequest {
		t.Errorf("empty query: got %d, want 400", w.Code)
	}

	rr = httptest.NewRequest("GET", "/api/research/nope", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, rr)
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown job: got %d, want 404", w.Code)
	}
}

func TestResearchJobLRU(t *testing.T) {
	rs := newResearchStore()
	for i := 0; i < researchJobs+5; i++ {
		rs.add(&researchJob{ID: "job" + strings.Repeat("x", 0) + itoa(i)})
	}
	if len(rs.jobs) != researchJobs {
		t.Errorf("store holds %d jobs, want %d", len(rs.jobs), researchJobs)
	}
	if _, ok := rs.get("job0"); ok {
		t.Error("oldest job should have been evicted")
	}
	if _, ok := rs.get("job" + itoa(researchJobs+4)); !ok {
		t.Error("newest job missing")
	}
}

// TestResearchAttachmentGrounding checks that attached documents are read
// through the sandbox and become the first citation of the report.
func TestResearchAttachmentGrounding(t *testing.T) {
	var calls []string // user content of each engine call, in order
	eng := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Messages) > 1 {
			calls = append(calls, body.Messages[1].Content)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": "## Summary\nGrounded [1]."}}},
		})
	}))
	t.Cleanup(eng.Close)
	search := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/search" {
			writeJSON(w, http.StatusOK, map[string]any{"results": []map[string]any{{"title": "A", "url": "http://a.example/"}}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"title": "Page for " + r.URL.Path, "content": "web content"})
	}))
	t.Cleanup(search.Close)
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"stdout":    "=== report.pdf ===\nSAMPLE PDF TEXT\n",
			"stderr":    "",
			"exit_code": 0,
			"files":     []any{},
		})
	}))
	t.Cleanup(box.Close)

	srv := &server{
		cfg: config.Config{
			Engine:       eng.URL,
			SearchURL:    search.URL,
			PyBoxURL:     box.URL,
			PyBoxTimeout: 5 * time.Second,
		},
		client:   newHTTPClient(),
		files:    newFileStore(),
		research: newResearchStore(),
	}
	mux := srv.mux(os.DirFS("../../web"))

	req := httptest.NewRequest("POST", "/api/research", strings.NewReader(
		`{"query":"review","files":[{"name":"report.pdf","mime":"application/pdf","data_b64":"`+
			base64.StdEncoding.EncodeToString([]byte("pdf-bytes"))+`"}]}`))
	req.Header.Set("X-Session-Id", "attach-test")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("start: got %d body=%s", w.Code, w.Body.String())
	}
	var started struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}

	var job map[string]any
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		gr := httptest.NewRequest("GET", "/api/research/"+started.ID, nil)
		gw := httptest.NewRecorder()
		mux.ServeHTTP(gw, gr)
		if err := json.Unmarshal(gw.Body.Bytes(), &job); err != nil {
			t.Fatal(err)
		}
		if job["status"] == "done" || job["status"] == "error" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if job["status"] != "done" {
		t.Fatalf("job status = %v (error: %v)", job["status"], job["error"])
	}

	// the attachment is stored in the session file store
	if got := srv.files.list("attach-test"); len(got) != 1 || got[0].name != "report.pdf" {
		t.Errorf("session files = %+v, want one report.pdf", got)
	}
	// the attachment is the first source, without a URL
	sources, _ := job["sources"].([]any)
	if len(sources) != 2 {
		t.Fatalf("sources = %d, want 2 (attachment + web)", len(sources))
	}
	first, _ := sources[0].(map[string]any)
	if first["title"] != "report.pdf" {
		t.Errorf("first source = %+v, want the attachment", first)
	}
	// both engine calls saw the extracted document text
	if len(calls) < 2 {
		t.Fatalf("engine calls = %d, want plan + synthesize", len(calls))
	}
	for i, c := range calls[:2] {
		if !strings.Contains(c, "SAMPLE PDF TEXT") {
			t.Errorf("call %d missing attachment text:\n%s", i, c)
		}
	}
	// the report's source list names the attachment without a link
	report, _ := job["report"].(string)
	if !strings.Contains(report, "1. report.pdf") {
		t.Errorf("report missing attachment source line:\n%s", report)
	}
}

func itoa(i int) string {
	return strconv.Itoa(i)
}
