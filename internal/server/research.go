package server

// Deep research: an async job that plans sub-queries, searches and fetches
// many sources, then synthesizes a structured markdown report with
// citations. The browser POSTs /api/research, gets a job ID back and polls
// GET /api/research/{id} — the loop runs in a goroutine and survives tab
// close. Jobs live in an in-memory LRU.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// researchJobs caps the in-memory job store; older jobs are evicted.
const researchJobs = 20

// defaultResearchRounds caps how many sub-queries one job may run.
const defaultResearchRounds = 12

// maxResearchRounds is the hard ceiling a client may request.
const maxResearchRounds = 20

// researchFetchPerQuery caps how many results of one search are fetched.
const researchFetchPerQuery = 3

// researchJob is one async deep-research run.
type researchJob struct {
	ID        string      `json:"id"`
	Status    string      `json:"status"` // queued | running | done | error
	Query     string      `json:"query"`
	Report    string      `json:"report,omitempty"`
	Sources   []jobSource `json:"sources,omitempty"`
	Steps     []jobStep   `json:"steps"`
	Error     string      `json:"error,omitempty"`
	CreatedAt time.Time   `json:"createdAt"`
	UpdatedAt time.Time   `json:"updatedAt"`
	cancel    context.CancelFunc
}

// jobSource is one fetched source, numbered for citations.
type jobSource struct {
	N     int    `json:"n"`
	Title string `json:"title"`
	URL   string `json:"url"`
}

// jobStep is one progress-log line.
type jobStep struct {
	Phase string `json:"phase"`
	Text  string `json:"text"`
	At    int64  `json:"at"`
}

type researchStore struct {
	mu   sync.Mutex
	jobs []*researchJob
}

func newResearchStore() *researchStore { return &researchStore{} }

func newJobID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// add stores a new job, evicting the oldest beyond the cap.
func (rs *researchStore) add(job *researchJob) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.jobs = append(rs.jobs, job)
	if len(rs.jobs) > researchJobs {
		rs.jobs = rs.jobs[len(rs.jobs)-researchJobs:]
	}
}

// get returns one job by ID.
func (rs *researchStore) get(id string) (*researchJob, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for _, j := range rs.jobs {
		if j.ID == id {
			return j, true
		}
	}
	return nil, false
}

// setStep appends one progress-log line under the store lock.
func (rs *researchStore) setStep(job *researchJob, phase, text string) {
	rs.mu.Lock()
	job.Steps = append(job.Steps, jobStep{Phase: phase, Text: text, At: time.Now().Unix()})
	job.UpdatedAt = time.Now()
	rs.mu.Unlock()
}

// setStatus flips a job's status under the store lock.
func (rs *researchStore) setStatus(job *researchJob, status string) {
	rs.mu.Lock()
	job.Status = status
	job.UpdatedAt = time.Now()
	rs.mu.Unlock()
}

// researchReq is the POST /api/research body. Files ride along like in a
// chat request so the job can read attached documents.
type researchReq struct {
	Query     string `json:"query"`
	Model     string `json:"model"`
	MaxRounds int    `json:"maxRounds"`
	Files     []any  `json:"files"`
}

// handleResearchStart creates a job and starts the loop.
func (s *server) handleResearchStart(w http.ResponseWriter, r *http.Request) {
	var req researchReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad request body: "+err.Error(), "")
		return
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		writeError(w, http.StatusBadRequest, "query is required", "")
		return
	}
	rounds := req.MaxRounds
	if rounds <= 0 {
		rounds = defaultResearchRounds
	}
	if rounds > maxResearchRounds {
		rounds = maxResearchRounds
	}

	job := &researchJob{
		ID:        newJobID(),
		Status:    "queued",
		Query:     query,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	// Store the attachments in the conversation file store so they are
	// downloadable and available to run_python later, then read them for the
	// research itself.
	files := decodeChatFiles(req.Files)
	if sid := r.Header.Get("X-Session-Id"); sid != "" {
		for _, f := range files {
			s.files.putUpload(sid, f.Name, f.Mime, f.Data)
		}
	}
	s.research.add(job)
	writeJSON(w, http.StatusAccepted, map[string]any{"id": job.ID, "status": job.Status})

	// The loop uses the request's engine overrides and runs detached from
	// the request context: the browser may poll or close the tab. The ctx
	// passed to the handlers is the job's own — a 45-minute ceiling.
	eng, err := s.resolveEngine(r)
	if err != nil {
		job.Status = "error"
		job.Error = err.Error()
		job.UpdatedAt = time.Now()
		return
	}
	jobCtx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	job.cancel = cancel
	go s.runResearch(jobCtx, job, eng, query, rounds, req.Model, files)
}

// handleResearchGet serves GET /api/research/{id}.
func (s *server) handleResearchGet(w http.ResponseWriter, r *http.Request) {
	job, ok := s.research.get(strings.TrimSpace(r.PathValue("id")))
	if !ok {
		writeError(w, http.StatusNotFound, "research job not found", "")
		return
	}
	writeJSON(w, http.StatusOK, job)
}

// researchQuery is the engine payload shape for one non-streaming call.
func (s *server) researchCall(ctx context.Context, eng engineTarget, model string, system, user string) (string, error) {
	payload := map[string]any{
		"messages": []map[string]any{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
		"stream": false,
	}
	if model != "" {
		payload["model"] = model
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, eng.base+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	setAuth(req, eng.apiKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("engine %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var data struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&data); err != nil {
		return "", err
	}
	if len(data.Choices) == 0 {
		return "", fmt.Errorf("engine returned no choices")
	}
	return data.Choices[0].Message.Content, nil
}

const researchPlanPrompt = "You are the planning stage of a deep-research agent. Break the user's question into " +
	"3 to 6 focused web search queries that together cover it. Answer with ONE query per line, nothing else. " +
	"No numbering, no quotes, no commentary."

const researchSynthPrompt = "You are the synthesis stage of a deep-research agent. Using ONLY the numbered " +
	"sources below, write a structured markdown research report answering the question. Structure:\n\n" +
	"## Summary\n(2-4 sentences)\n\n## Key findings\n(numbered findings, each citing sources as [n])\n\n" +
	"## Details\n(sub-sections with the evidence; tables when the data fits)\n\n## Open questions\n(what the sources do not settle)\n\n" +
	"## Sources\n(the numbered source list is appended automatically — end your part before it)\n\n" +
	"Cite aggressively: every claim gets [n]. If sources disagree, say so. Use ```chart fences for quotable data when useful."

// runResearch is the async research loop: plan, gather, synthesize.
func (s *server) runResearch(jobCtx context.Context, job *researchJob, eng engineTarget, query string, rounds int, model string, files []chatFile) {
	s.research.setStatus(job, "running")
	s.research.setStep(job, "plan", "Planning the research")

	// Attached documents are the primary source: read them through the
	// sandbox and seed them as the first citation.
	attach := s.researchAttachmentText(jobCtx, files)
	if attach != "" {
		s.research.setStep(job, "plan", "Reading "+fmt.Sprint(len(files))+" attached document(s)")
	}
	planInput := query
	if attach != "" {
		planInput = query + "\n\nThe user attached these documents (ground the queries in them):\n" + excerpt(attach, 3000)
	} else if len(files) > 0 {
		var names []string
		for _, f := range files {
			names = append(names, f.Name)
		}
		planInput = query + "\n\nThe user attached: " + strings.Join(names, ", ") + "."
	}

	plan, err := s.researchCall(jobCtx, eng, model, researchPlanPrompt, planInput)
	if err != nil {
		s.failResearch(job, "plan: "+err.Error())
		return
	}
	var queries []string
	for _, line := range strings.Split(plan, "\n") {
		line = strings.TrimSpace(strings.Trim(line, " -*\t0123456789.)"))
		if line != "" && len(queries) < rounds {
			queries = append(queries, line)
		}
	}
	if len(queries) == 0 {
		queries = []string{query}
	}
	s.research.mu.Lock()
	job.Steps = append(job.Steps, jobStep{Phase: "plan", Text: fmt.Sprintf("%d sub-queries: %s", len(queries), strings.Join(queries, " | ")), At: time.Now().Unix()})
	s.research.mu.Unlock()

	// Gather: search each sub-query, fetch the top results, dedupe sources.
	type source struct {
		title, url, content string
	}
	byURL := map[string]*source{}
	var order []string
	if attach != "" {
		title := "attached documents"
		if len(files) == 1 {
			title = files[0].Name
		}
		byURL["attachment"] = &source{title: title, content: attach}
		order = append(order, "attachment")
	}
	fetchJob := func(title, u string) {
		out, err := s.postSearchAPICtx(jobCtx, "/api/fetch", map[string]any{"url": u}, 40*time.Second)
		if err != nil {
			return
		}
		content, _ := out["content"].(string)
		t, _ := out["title"].(string)
		if t == "" {
			t = title
		}
		if strings.TrimSpace(content) == "" {
			return
		}
		s.research.mu.Lock()
		job.Steps = append(job.Steps, jobStep{Phase: "fetch", Text: "Reading " + t, At: time.Now().Unix()})
		s.research.mu.Unlock()
		src, ok := byURL[u]
		if !ok {
			src = &source{title: t, url: u}
			byURL[u] = src
			order = append(order, u)
		}
		src.content += "\n\n" + content
	}

	for _, q := range queries {
		s.research.setStep(job, "search", "Searching: "+q)
		out, err := s.postSearchAPICtx(jobCtx, "/api/search", map[string]any{"query": q, "count": 8}, 20*time.Second)
		if err != nil {
			s.research.setStep(job, "search", "Search failed: "+err.Error())
			continue
		}
		results, _ := out["results"].([]any)
		fetched := 0
		for _, item := range results {
			if fetched >= researchFetchPerQuery {
				break
			}
			res, _ := item.(map[string]any)
			u, _ := res["url"].(string)
			title, _ := res["title"].(string)
			if u == "" || byURL[u] != nil {
				continue
			}
			fetchJob(title, u)
			fetched++
		}
	}

	s.research.mu.Lock()
	job.Sources = make([]jobSource, 0, len(order))
	for i, u := range order {
		job.Sources = append(job.Sources, jobSource{N: i + 1, Title: byURL[u].title, URL: byURL[u].url})
	}
	s.research.mu.Unlock()
	if len(order) == 0 {
		s.failResearch(job, "no sources could be fetched")
		return
	}
	s.research.setStep(job, "synthesize", "Synthesizing the report from "+fmt.Sprint(len(order))+" sources")

	var mat strings.Builder
	for i, u := range order {
		src := byURL[u]
		content := src.content
		if len(content) > 8000 {
			content = content[:8000] + "\n...[truncated]"
		}
		fmt.Fprintf(&mat, "=== [%d] %s (%s) ===\n%s\n\n", i+1, src.title, u, content)
	}
	report, err := s.researchCall(jobCtx, eng, model, researchSynthPrompt,
		"Question: "+query+"\n\nSources:\n\n"+mat.String())
	if err != nil {
		s.failResearch(job, "synthesize: "+err.Error())
		return
	}

	var sb strings.Builder
	sb.WriteString(report)
	sb.WriteString("\n\n## Sources\n")
	for _, src := range job.Sources {
		if src.URL == "" {
			fmt.Fprintf(&sb, "%d. %s\n", src.N, src.Title)
			continue
		}
		fmt.Fprintf(&sb, "%d. [%s](%s)\n", src.N, src.Title, src.URL)
	}

	s.research.mu.Lock()
	job.Report = sb.String()
	job.Status = "done"
	job.UpdatedAt = time.Now()
	s.research.mu.Unlock()
	if job.cancel != nil {
		job.cancel()
	}
}

func (s *server) failResearch(job *researchJob, msg string) {
	s.research.mu.Lock()
	job.Status = "error"
	job.Error = msg
	job.UpdatedAt = time.Now()
	s.research.mu.Unlock()
	if job.cancel != nil {
		job.cancel()
	}
}

// researchAttachChars caps the extracted attachment text fed to the model.
const researchAttachChars = 12000

// researchExtractCode reads every mounted file in the sandbox working dir
// as text: PDFs and DOCXs via their parsers, tabular files via pandas
// (shape plus head), everything else as UTF-8.
const researchExtractCode = `import io, os

def text_of(name):
    ext = os.path.splitext(name)[1].lower()
    raw = open(name, "rb").read()
    try:
        if ext == ".pdf":
            try:
                import pdfplumber
                with pdfplumber.open(io.BytesIO(raw)) as pdf:
                    return "\n".join((p.extract_text() or "") for p in pdf.pages)
            except Exception:
                import pypdf
                return "\n".join((pg.extract_text() or "") for pg in pypdf.PdfReader(io.BytesIO(raw)).pages)
        if ext == ".docx":
            import docx
            return "\n".join(p.text for p in docx.Document(io.BytesIO(raw)).paragraphs)
        if ext in (".csv", ".tsv"):
            import pandas as pd
            df = pd.read_csv(io.BytesIO(raw), sep=None, engine="python")
            return "rows=%d cols=%d\n" % df.shape + df.head(40).to_string()
        if ext in (".xlsx", ".xls"):
            import pandas as pd
            xl = pd.ExcelFile(io.BytesIO(raw))
            parts = []
            for sh in xl.sheet_names:
                df = xl.parse(sh)
                parts.append("sheet %r rows=%d cols=%d\n" % (sh, df.shape[0], df.shape[1]) + df.head(40).to_string())
            return "\n\n".join(parts)
        if ext in (".json", ".jsonl"):
            import pandas as pd
            df = pd.read_json(io.BytesIO(raw), lines=(ext == ".jsonl"))
            return "rows=%d cols=%d\n" % df.shape + df.head(40).to_string()
        if ext == ".parquet":
            import pandas as pd
            df = pd.read_parquet(io.BytesIO(raw))
            return "rows=%d cols=%d\n" % df.shape + df.head(40).to_string()
        return raw.decode("utf-8", "replace")
    except Exception as exc:
        return "(unreadable: %s)" % exc

for name in sorted(os.listdir(".")):
    if os.path.isfile(name) and not name.endswith(".py"):
        print("=== %s ===" % name)
        print(text_of(name))
`

// researchAttachmentText reads the attached documents through the sandbox
// so the research is grounded in them instead of generic methodology. An
// empty result (no pybox, unreadable files) simply drops the grounding.
func (s *server) researchAttachmentText(ctx context.Context, files []chatFile) string {
	if len(files) == 0 || strings.TrimSpace(s.cfg.PyBoxURL) == "" {
		return ""
	}
	mounted := make([]fileKind, 0, len(files))
	for _, f := range files {
		mounted = append(mounted, fileKind{name: sanitizeFileName(f.Name), mime: f.Mime, data: f.Data, created: time.Now()})
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "pybox://extract", nil)
	if err != nil {
		return ""
	}
	res, err := s.pyboxExec(req, researchExtractCode, mounted)
	if err != nil || res.ExitCode != 0 {
		return ""
	}
	out := strings.TrimSpace(res.Stdout)
	if out == "" {
		return ""
	}
	return excerpt(out, researchAttachChars)
}

// excerpt truncates s at a rune boundary and appends a marker.
func excerpt(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n...[truncated]"
}
