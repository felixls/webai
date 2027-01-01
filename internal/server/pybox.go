package server

// pybox: the code interpreter backend. The browser attaches data files
// (CSV, Excel, PDF, ...); webai keeps them in an in-memory session store,
// sends them base64 to the pybox sandbox service, which runs the model's
// Python code in a fresh temp dir and returns stdout plus every file the
// run wrote. Produced files are registered back in the session store and
// downloaded via GET /api/files/{id}.
//
// Everything is in-memory on purpose: files do not survive a restart and
// the model can always regenerate them.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// sessionFiles caps how many uploaded/produced files one conversation may
// hold before the oldest are dropped.
const sessionFiles = 24

// maxUploadBytes caps one uploaded file; larger ones are rejected by the
// browser and ignored by the server.
const maxUploadBytes = 10 * 1024 * 1024

// maxStdoutChars truncates the sandbox output fed back to the engine, the
// same reasoning as maxFetchChars: one noisy script must not blow up the
// context.
const maxStdoutChars = 12000

// fileKind is one stored file: an upload attached by the browser or a file
// produced by a run_python execution.
type fileKind struct {
	id       string
	name     string
	mime     string
	data     []byte
	produced bool
	created  time.Time
}

// session holds the files of one conversation, keyed by the session ID the
// browser sends (X-Session-Id). An LRU-ish bounded list: when it exceeds
// sessionFiles, the oldest entries are dropped.
type session struct {
	files []fileKind
}

type fileStore struct {
	mu       sync.Mutex
	sessions map[string]*session
}

func newFileStore() *fileStore {
	return &fileStore{sessions: map[string]*session{}}
}

func (fs *fileStore) session(id string) *session {
	s, ok := fs.sessions[id]
	if !ok {
		s = &session{}
		fs.sessions[id] = s
	}
	return s
}

func newFileID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// putUpload stores one browser-uploaded file and returns its ID. Re-sends
// of an identical file (same name and content, e.g. after a retry) reuse
// the existing entry instead of piling up duplicates in the session.
func (fs *fileStore) putUpload(sessionID, name, mimeStr string, data []byte) string {
	if sessionID == "" || len(data) == 0 || len(data) > maxUploadBytes {
		return ""
	}
	f := fileKind{
		id:      newFileID(),
		name:    sanitizeFileName(name),
		mime:    mimeStr,
		data:    data,
		created: time.Now(),
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	s := fs.session(sessionID)
	for _, old := range s.files {
		if !old.produced && old.name == f.name && bytes.Equal(old.data, f.data) {
			return old.id
		}
	}
	s.files = append(s.files, f)
	if len(s.files) > sessionFiles {
		s.files = s.files[len(s.files)-sessionFiles:]
	}
	return f.id
}

// putProduced stores files the sandbox wrote for one run_python call.
func (fs *fileStore) putProduced(sessionID string, produced []pyboxFile) []fileRef {
	if sessionID == "" || len(produced) == 0 {
		return nil
	}
	refs := make([]fileRef, 0, len(produced))
	fs.mu.Lock()
	defer fs.mu.Unlock()
	s := fs.session(sessionID)
	for _, p := range produced {
		data, err := base64.StdEncoding.DecodeString(p.DataB64)
		if err != nil || len(data) == 0 {
			continue
		}
		f := fileKind{
			id:       newFileID(),
			name:     sanitizeFileName(path.Base(p.Name)),
			mime:     p.Mime,
			data:     data,
			produced: true,
			created:  time.Now(),
		}
		s.files = append(s.files, f)
		refs = append(refs, fileRef{ID: f.id, Name: f.name, Mime: f.mime, Size: len(data)})
	}
	if len(s.files) > sessionFiles {
		s.files = s.files[len(s.files)-sessionFiles:]
	}
	return refs
}

// get returns one stored file by ID.
func (fs *fileStore) get(id string) (fileKind, bool) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for _, s := range fs.sessions {
		for _, f := range s.files {
			if f.id == id {
				return f, true
			}
		}
	}
	return fileKind{}, false
}

// list returns the files of one session (uploads first, then produced).
func (fs *fileStore) list(sessionID string) []fileKind {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	s, ok := fs.sessions[sessionID]
	if !ok {
		return nil
	}
	out := make([]fileKind, len(s.files))
	copy(out, s.files)
	return out
}

// fileRef is the download reference emitted to the model and the UI.
type fileRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Mime string `json:"mime"`
	Size int    `json:"size"`
}

// sanitizeFileName keeps a usable basename: no directories, no traversal,
// a conservative character set. Runs of underscores collapse to one.
func sanitizeFileName(name string) string {
	name = path.Base(strings.TrimSpace(name))
	if name == "" || name == "." || name == "/" {
		return "file.bin"
	}
	var b strings.Builder
	underscore := false
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
			underscore = false
		case r == '.' || r == '-' || r == '_':
			if r == '_' && underscore {
				continue
			}
			b.WriteRune(r)
			underscore = r == '_'
		case r == ' ' || r == '(':
			if underscore {
				continue
			}
			b.WriteRune('_')
			underscore = true
		case r == ')':
			// drop
		default:
			if underscore {
				continue
			}
			b.WriteRune('_')
			underscore = true
		}
	}
	out := strings.Trim(b.String(), "._")
	if out == "" {
		return "file.bin"
	}
	if len(out) > 120 {
		ext := path.Ext(out)
		out = out[:120-len(ext)] + ext
	}
	return out
}

// pyboxFile is one file produced by the sandbox.
type pyboxFile struct {
	Name    string `json:"name"`
	Mime    string `json:"mime"`
	DataB64 string `json:"data_b64"`
}

// pyboxResult is the sandbox response of POST /exec.
type pyboxResult struct {
	Stdout   string      `json:"stdout"`
	Stderr   string      `json:"stderr"`
	ExitCode int         `json:"exit_code"`
	Files    []pyboxFile `json:"files"`
	Duration float64     `json:"duration"`
}

// pyboxUpload is one file sent to the sandbox.
type pyboxUpload struct {
	Name    string `json:"name"`
	Mime    string `json:"mime"`
	DataB64 string `json:"data_b64"`
}

// pyboxExec runs code in the sandbox with the given files mounted.
func (s *server) pyboxExec(r *http.Request, code string, files []fileKind) (pyboxResult, error) {
	base := strings.TrimRight(strings.TrimSpace(s.cfg.PyBoxURL), "/")
	if base == "" {
		return pyboxResult{}, fmt.Errorf("pybox not configured")
	}
	timeout := int(s.cfg.PyBoxTimeout.Seconds())
	if timeout <= 0 {
		timeout = 120
	}
	payload := map[string]any{"code": code, "timeout": timeout}
	if len(files) > 0 {
		ups := make([]pyboxUpload, 0, len(files))
		for _, f := range files {
			mimeStr := f.mime
			if mimeStr == "" {
				mimeStr = mime.TypeByExtension(path.Ext(f.name))
			}
			if mimeStr == "" {
				mimeStr = "application/octet-stream"
			}
			ups = append(ups, pyboxUpload{
				Name:    f.name,
				Mime:    mimeStr,
				DataB64: base64.StdEncoding.EncodeToString(f.data),
			})
		}
		payload["files"] = ups
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return pyboxResult{}, err
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.PyBoxTimeout+30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/exec", bytes.NewReader(body))
	if err != nil {
		return pyboxResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return pyboxResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return pyboxResult{}, fmt.Errorf("pybox %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var out pyboxResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024*1024)).Decode(&out); err != nil {
		return pyboxResult{}, err
	}
	return out, nil
}

// chatFile is one data file the browser attached to a chat request.
type chatFile struct {
	Name string `json:"name"`
	Mime string `json:"mime"`
	Data []byte `json:"-"`
}

// decodeChatFiles parses the "files" field of a chat request body. The
// browser sends base64 data under "data_b64".
func decodeChatFiles(raw []any) []chatFile {
	var out []chatFile
	for _, item := range raw {
		m, _ := item.(map[string]any)
		if m == nil {
			continue
		}
		name, _ := m["name"].(string)
		mimeStr, _ := m["mime"].(string)
		b64, _ := m["data_b64"].(string)
		if strings.TrimSpace(name) == "" || b64 == "" {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(data) == 0 || len(data) > maxUploadBytes {
			continue
		}
		out = append(out, chatFile{Name: name, Mime: mimeStr, Data: data})
	}
	return out
}

// sessionFilesText renders the conversation files as a system message the
// engine sees, so it knows what run_python can read.
func sessionFilesText(files []fileKind) string {
	if len(files) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Files attached to this conversation (available to the run_python tool, mounted in the working directory):\n")
	for _, f := range files {
		fmt.Fprintf(&b, "- %s (%s, %d bytes)\n", f.name, orDefault(f.mime, "application/octet-stream"), len(f.data))
	}
	return b.String()
}

// runPythonTool executes the run_python tool: it mounts the conversation
// files, runs the code in the sandbox and registers the produced files.
func (s *server) runPythonTool(r *http.Request, args map[string]any) string {
	code, _ := args["code"].(string)
	if strings.TrimSpace(code) == "" {
		return "error: missing code"
	}
	sessionID := r.Header.Get("X-Session-Id")
	var files []fileKind
	if idsRaw, ok := args["files"]; ok {
		if ids, ok := idsRaw.([]any); ok && len(ids) > 0 {
			for _, idItem := range ids {
				id, _ := idItem.(string)
				if f, ok := s.files.get(id); ok {
					files = append(files, f)
				}
			}
		}
	} else {
		files = s.files.list(sessionID)
	}
	res, err := s.pyboxExec(r, code, files)
	if err != nil {
		return "error: " + err.Error()
	}
	refs := s.files.putProduced(sessionID, res.Files)

	var b strings.Builder
	if res.Stdout != "" {
		out := res.Stdout
		if len(out) > maxStdoutChars {
			cut := maxStdoutChars
			for cut > 0 && !utf8.RuneStart(out[cut]) {
				cut--
			}
			out = out[:cut] + "\n...[truncated]"
		}
		b.WriteString("stdout:\n" + out + "\n")
	}
	if res.Stderr != "" {
		fmt.Fprintf(&b, "stderr:\n%s\n", res.Stderr)
	}
	fmt.Fprintf(&b, "exit_code: %d (%.1fs)\n", res.ExitCode, res.Duration)
	if len(refs) > 0 {
		b.WriteString("files produced (downloadable, keep these IDs):\n")
		for _, ref := range refs {
			fmt.Fprintf(&b, "- %s (%s, %d bytes) id=%s\n", ref.Name, ref.Mime, ref.Size, ref.ID)
		}
		b.WriteString("Tell the user the files are ready; they appear as download cards under this message.\n")
	} else if res.ExitCode == 0 {
		b.WriteString("no files produced\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// listFilesTool renders the conversation files plus a schema preview for
// the ones the sandbox can parse, computed once per file set.
func (s *server) listFilesTool(r *http.Request, _ map[string]any) string {
	sessionID := r.Header.Get("X-Session-Id")
	files := s.files.list(sessionID)
	if len(files) == 0 {
		return "no files attached to this conversation yet"
	}
	text := sessionFilesText(files)
	if preview := s.previewFiles(r, files); preview != "" {
		text += "\n" + preview
	}
	return text
}

// previewKey hashes the file set so the cache invalidates when files change.
func previewKey(files []fileKind) string {
	var b strings.Builder
	for _, f := range files {
		fmt.Fprintf(&b, "%s:%d:%d;", f.name, len(f.data), f.created.UnixNano())
	}
	return b.String()
}

// previewFiles asks the sandbox for a short schema/head summary of the
// tabular files, cached per file set so repeat calls are free.
func (s *server) previewFiles(r *http.Request, files []fileKind) string {
	key := previewKey(files)
	s.previewMu.Lock()
	if p, ok := s.previews[key]; ok {
		s.previewMu.Unlock()
		return p
	}
	s.previewMu.Unlock()

	var names []string
	for _, f := range files {
		if isTabular(f.name) {
			names = append(names, f.name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	var code strings.Builder
	code.WriteString("import pandas as pd\n")
	for _, name := range names {
		fmt.Fprintf(&code, "print('=== %s ===')\n", name)
		fmt.Fprintf(&code, "try:\n    df = pd.read_csv(%q)\nexcept Exception:\n    df = None\n", name)
		code.WriteString("if df is None:\n    try:\n        df = pd.read_excel(__import__('io').BytesIO(open(" +
			fmt.Sprintf("%q", name) + ", 'rb').read()))\n    except Exception:\n        df = None\n" +
			"if df is not None:\n    print(df.dtypes.to_string())\n    print(df.head(5).to_string())\n" +
			"    print('rows:', len(df))\nelse:\n    print('(not tabular)')\n")
	}
	res, err := s.pyboxExec(r, code.String(), files)
	if err != nil || res.ExitCode != 0 {
		return ""
	}
	out := strings.TrimSpace(res.Stdout)
	if len(out) > 4000 {
		out = out[:4000] + "\n...[truncated]"
	}
	s.previewMu.Lock()
	s.previews[key] = out
	s.previewMu.Unlock()
	return out
}

// isTabular reports whether the sandbox preview snippet can parse the file.
func isTabular(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".csv", ".tsv", ".txt", ".xlsx", ".xls", ".json", ".jsonl", ".parquet":
		return true
	}
	return false
}

// handleFileDownload serves GET /api/files/{id}: the produced or attached
// file as an attachment.
func (s *server) handleFileDownload(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	f, ok := s.files.get(id)
	if !ok {
		writeError(w, http.StatusNotFound, "file not found (files live in memory only)", "")
		return
	}
	if f.mime == "" {
		f.mime = mime.TypeByExtension(path.Ext(f.name))
	}
	if f.mime == "" {
		f.mime = "application/octet-stream"
	}
	w.Header().Set("Content-Type", f.mime)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", f.name))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(f.data)
}
