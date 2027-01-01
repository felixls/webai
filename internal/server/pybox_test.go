package server

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/felixls/webai/config"
)

// pyboxTestServer builds a server with a fake sandbox answering /exec.
func pyboxTestServer(t *testing.T, exec func(w http.ResponseWriter, r *http.Request)) (*server, *httptest.Server) {
	t.Helper()
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/live":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		case r.Method == http.MethodPost && r.URL.Path == "/exec":
			exec(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(box.Close)
	srv := &server{
		cfg:      config.Config{Engine: "http://engine:8080", PyBoxURL: box.URL, PyBoxTimeout: 5 * time.Second},
		client:   newHTTPClient(),
		files:    newFileStore(),
		previews: map[string]string{},
	}
	return srv, box
}

// TestPutUploadDedupes checks that re-sending an identical upload (retry,
// regenerate) reuses the stored file instead of duplicating it.
func TestPutUploadDedupes(t *testing.T) {
	fs := newFileStore()
	id1 := fs.putUpload("s", "image_1.jpg", "image/jpeg", []byte("aaaa"))
	if id1 == "" {
		t.Fatal("putUpload returned no id")
	}
	id2 := fs.putUpload("s", "image_1.jpg", "image/jpeg", []byte("aaaa"))
	if id2 != id1 {
		t.Errorf("re-send got id %q, want reuse %q", id2, id1)
	}
	if got := fs.list("s"); len(got) != 1 {
		t.Errorf("session holds %d files, want 1", len(got))
	}
	// same name but different content is a new file
	id3 := fs.putUpload("s", "image_1.jpg", "image/jpeg", []byte("bbbb"))
	if id3 == id1 || id3 == "" {
		t.Errorf("changed upload got id %q, want a new id", id3)
	}
	if got := fs.list("s"); len(got) != 2 {
		t.Errorf("session holds %d files, want 2", len(got))
	}
}

func TestPyboxToolDefsGating(t *testing.T) {
	for _, def := range webToolDefsFor(false) {
		fn, _ := def["function"].(map[string]any)
		name, _ := fn["name"].(string)
		if name == "run_python" || name == "list_files" {
			t.Errorf("%s must not appear without pybox", name)
		}
	}
	var names []string
	for _, def := range webToolDefsFor(true) {
		fn, _ := def["function"].(map[string]any)
		name, _ := fn["name"].(string)
		names = append(names, name)
	}
	for _, want := range []string{"run_python", "list_files"} {
		if !contains(names, want) {
			t.Errorf("%s missing from pybox tool defs", want)
		}
	}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func TestRunPythonToolMountsAndRegisters(t *testing.T) {
	var gotFiles []pyboxUpload
	srv, _ := pyboxTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Code  string        `json:"code"`
			Files []pyboxUpload `json:"files"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode: %v", err)
		}
		gotFiles = req.Files
		writeJSON(w, http.StatusOK, pyboxResult{
			Stdout:   "3 rows\n",
			ExitCode: 0,
			Files: []pyboxFile{{
				Name:    "chart.png",
				Mime:    "image/png",
				DataB64: base64.StdEncoding.EncodeToString([]byte("PNG")),
			}},
		})
	})

	// store an upload in the session first
	id := srv.files.putUpload("s1", "data.csv", "text/csv", []byte("a,b\n1,2\n"))
	if id == "" {
		t.Fatal("upload not stored")
	}

	req := httptest.NewRequest("POST", "/api/chat", strings.NewReader("{}"))
	req.Header.Set("X-Session-Id", "s1")
	out := srv.runPythonTool(req, map[string]any{"code": "print(1)"})

	if len(gotFiles) != 1 || gotFiles[0].Name != "data.csv" {
		t.Fatalf("sandbox files = %+v, want the uploaded data.csv", gotFiles)
	}
	if !strings.Contains(out, "chart.png") || !strings.Contains(out, "exit_code: 0") {
		t.Errorf("tool result missing produced file or exit code:\n%s", out)
	}
	// the produced file must be downloadable
	refs := srv.files.list("s1")
	var found bool
	for _, f := range refs {
		if f.name == "chart.png" && string(f.data) == "PNG" {
			found = true
		}
	}
	if !found {
		t.Errorf("produced file not registered in the session store: %+v", refs)
	}
}

func TestRunPythonToolMissingCode(t *testing.T) {
	srv, _ := pyboxTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, pyboxResult{})
	})
	req := httptest.NewRequest("POST", "/x", nil)
	if out := srv.runPythonTool(req, map[string]any{}); !strings.Contains(out, "error") {
		t.Errorf("want error for missing code, got %q", out)
	}
}

func TestRunPythonToolSandboxError(t *testing.T) {
	srv, _ := pyboxTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusInternalServerError, "boom", "")
	})
	req := httptest.NewRequest("POST", "/x", nil)
	out := srv.runPythonTool(req, map[string]any{"code": "x"})
	if !strings.Contains(out, "error") {
		t.Errorf("want error, got %q", out)
	}
}

func TestFileDownload(t *testing.T) {
	srv, _ := pyboxTestServer(t, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, pyboxResult{}) })
	id := srv.files.putUpload("s1", "report.xlsx", "application/vnd.ms-excel", []byte("XL"))

	mux := srv.mux(os.DirFS("../../web"))
	rr := httptest.NewRequest("GET", "/api/files/"+id, nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, rr)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if w.Body.String() != "XL" {
		t.Errorf("body = %q", w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct == "" || ct == "application/octet-stream" {
		t.Errorf("content-type = %q, want the stored mime", ct)
	}

	rr = httptest.NewRequest("GET", "/api/files/missing", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, rr)
	if w.Code != http.StatusNotFound {
		t.Errorf("missing file: got %d, want 404", w.Code)
	}
}

func TestSanitizeFileName(t *testing.T) {
	cases := []struct{ in, want string }{
		{"../../etc/passwd", "passwd"},
		{"chart (1).png", "chart_1.png"},
		{"", "file.bin"},
		{"  spaced  .csv", "spaced_.csv"},
		{"caf\u00e9.csv", "caf_.csv"},
	}
	for _, c := range cases {
		if got := sanitizeFileName(c.in); got != c.want {
			t.Errorf("sanitizeFileName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSessionFilesCap(t *testing.T) {
	fs := newFileStore()
	for i := 0; i < sessionFiles+5; i++ {
		fs.putUpload("s", "f.csv", "text/csv", []byte{byte(i)})
	}
	if got := len(fs.list("s")); got != sessionFiles {
		t.Errorf("session holds %d files, want %d", got, sessionFiles)
	}
}

func TestDecodeChatFiles(t *testing.T) {
	raw := []any{
		map[string]any{"name": "a.csv", "mime": "text/csv", "data_b64": base64.StdEncoding.EncodeToString([]byte("x"))},
		map[string]any{"name": "", "data_b64": base64.StdEncoding.EncodeToString([]byte("x"))}, // no name
		map[string]any{"name": "b.csv"}, // no data
		"junk",
	}
	got := decodeChatFiles(raw)
	if len(got) != 1 || got[0].Name != "a.csv" {
		t.Fatalf("got %+v", got)
	}
}

func TestToolRoundCap(t *testing.T) {
	on := &server{cfg: config.Config{PyBoxURL: "http://box"}}
	if on.toolRoundCap() != maxToolRoundsPybox {
		t.Errorf("pybox on: got %d, want %d", on.toolRoundCap(), maxToolRoundsPybox)
	}
	off := &server{cfg: config.Config{}}
	if off.toolRoundCap() != maxToolRounds {
		t.Errorf("pybox off: got %d, want %d", off.toolRoundCap(), maxToolRounds)
	}
}
