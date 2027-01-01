package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/felixls/webai/config"
)

type server struct {
	cfg       config.Config
	client    *http.Client
	web       fs.FS
	httpSrv   *http.Server
	files     *fileStore
	research  *researchStore
	previewMu sync.Mutex
	previews  map[string]string // session ID -> cached schema preview
}

// NewServer builds the server with its HTTP client and the embedded web FS.
func NewServer(cfg config.Config, web fs.FS) *server {
	return &server{cfg: cfg, client: newHTTPClient(), web: web, files: newFileStore(), research: newResearchStore(), previews: map[string]string{}}
}

// Start serves the mux until ctx is cancelled, then shuts down gracefully;
// it returns nil after ErrServerClosed so callers see a clean exit.
func (s *server) Start(ctx context.Context) error {
	s.httpSrv = &http.Server{Addr: s.cfg.Listen, Handler: s.mux(s.web), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sc, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.httpSrv.Shutdown(sc)
	}()
	err := s.httpSrv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown gracefully stops the listener.
func (s *server) Shutdown(ctx context.Context) error {
	if s.httpSrv == nil {
		return nil
	}
	return s.httpSrv.Shutdown(ctx)
}

// mux builds the HTTP handler; split out so tests can exercise the routes
// without serving.
func (s *server) mux(web fs.FS) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /live", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	// Serve the PWA manifest with the right content type: Go's mime table
	// does not know .webmanifest, so FileServer would send octet-stream.
	mux.HandleFunc("GET /manifest.webmanifest", func(w http.ResponseWriter, r *http.Request) {
		b, err := fs.ReadFile(web, "manifest.webmanifest")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/manifest+json")
		_, _ = w.Write(b)
	})
	mux.Handle("/", http.FileServer(http.FS(web)))
	mux.HandleFunc("GET /api/config", s.handleConfig)
	mux.HandleFunc("GET /api/models", s.handleModels)
	mux.HandleFunc("GET /api/caps", s.handleCaps)
	mux.HandleFunc("POST /api/followups", s.handleFollowups)
	mux.HandleFunc("POST /api/narrate", s.handleNarrate)
	mux.HandleFunc("POST /api/chat", s.handleChat)
	mux.HandleFunc("POST /api/tts", s.handleTTS)
	mux.HandleFunc("GET /api/tts/voices", s.handleTTSVoices)
	mux.HandleFunc("POST /api/stt", s.handleSTT)
	mux.HandleFunc("GET /api/stock", s.handleStock)
	mux.HandleFunc("GET /api/weather", s.handleWeather)
	mux.HandleFunc("GET /api/product", s.handleProduct)
	mux.HandleFunc("GET /api/recipe", s.handleRecipe)
	mux.HandleFunc("GET /api/wiki", s.handleWiki)
	mux.HandleFunc("GET /api/media", s.handleMedia)
	mux.HandleFunc("GET /api/clock", s.handleClock)
	mux.HandleFunc("GET /api/files/{id}", s.handleFileDownload)
	mux.HandleFunc("POST /api/research", s.handleResearchStart)
	mux.HandleFunc("GET /api/research/{id}", s.handleResearchGet)
	return mux
}

func newHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
		},
		// no client Timeout: streaming responses stay open for minutes
	}
}

// engineTarget is a resolved engine: base URL plus the API key to use.
type engineTarget struct {
	base   string
	apiKey string
}

// resolveEngine picks the engine for one request. The X-Engine-Url and
// X-Engine-Key headers let the browser switch engine or key without a
// server restart; the flags/env values are the fallback.
func (s *server) resolveEngine(r *http.Request) (engineTarget, error) {
	base := s.cfg.Engine
	key := s.cfg.APIKey
	if v := strings.TrimSpace(r.Header.Get("X-Engine-Url")); v != "" {
		base = v
	}
	if v := r.Header.Get("X-Engine-Key"); v != "" {
		key = v
	}
	return normalizeEngine(base, key)
}

// normalizeEngine trims the base URL and appends /v1 when missing, so the
// engine can be pointed at http://host:8080 or http://host:8080/v1.
func normalizeEngine(base, key string) (engineTarget, error) {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil {
		return engineTarget{}, fmt.Errorf("parse engine URL %q: %w", base, err)
	}
	if u.Host == "" {
		return engineTarget{}, fmt.Errorf("engine URL %q has no host", base)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(u.Path, "/v1") {
		u.Path += "/v1"
	}
	return engineTarget{base: strings.TrimRight(u.String(), "/"), apiKey: key}, nil
}

// mementoTarget is a resolved Memento endpoint: base URL plus the API key.
type mementoTarget struct {
	base   string
	apiKey string
}

// resolveMemento picks the Memento endpoint for one request: the URL is
// backend config (-memento / MEMENTO_URL), the API key comes only from the
// browser's X-Memento-Key header (a frontend setting, kept in localStorage).
func (s *server) resolveMemento(r *http.Request) mementoTarget {
	return mementoTarget{
		base:   s.cfg.MementoURL,
		apiKey: strings.TrimSpace(r.Header.Get("X-Memento-Key")),
	}
}

func setAuth(req *http.Request, key string) {
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg, code string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"message": msg, "code": code}})
}

func (s *server) handleConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"engine":    s.cfg.Engine,
		"cmd":       s.cfg.Cmd,
		"hasKey":    s.cfg.APIKey != "",
		"hasSearch": strings.TrimSpace(s.cfg.SearchURL) != "",
		"hasPybox":  strings.TrimSpace(s.cfg.PyBoxURL) != "",
		"ttsUrl":    s.cfg.TTSURL,
		"hasTtsKey": s.cfg.TTSKey != "",
		"sttUrl":    s.cfg.STTURL,
	})
}

// ttsReq is what the browser sends to read a message aloud.
type ttsReq struct {
	Text  string `json:"text"`
	Voice string `json:"voice"`
}

// handleTTS proxies text to the kokoro server's /audio/speech endpoint and
// streams the audio back. The key comes from the X-Web-Tts-Key header or
// the server flag/env; the URL is server-side only (kokoro is a homelab
// service the browser cannot always reach directly with a key).
func (s *server) handleTTS(w http.ResponseWriter, r *http.Request) {
	tts, err := normalizeEngine(s.cfg.TTSURL, s.cfg.TTSKey)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "")
		return
	}
	if v := strings.TrimSpace(r.Header.Get("X-Web-Tts-Key")); v != "" {
		tts.apiKey = v
	}
	var req ttsReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1024*1024)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad request body: "+err.Error(), "")
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		writeError(w, http.StatusBadRequest, "text is required", "")
		return
	}
	voice := strings.TrimSpace(req.Voice)
	if voice == "" {
		voice = "af_heart"
	}
	payload, err := json.Marshal(map[string]any{
		"model":           "kokoro",
		"input":           text,
		"voice":           voice,
		"response_format": "mp3",
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), "")
		return
	}
	treq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, tts.base+"/audio/speech", bytes.NewReader(payload))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "")
		return
	}
	treq.Header.Set("Content-Type", "application/json")
	setAuth(treq, tts.apiKey)

	resp, err := s.client.Do(treq)
	if err != nil {
		writeError(w, http.StatusBadGateway, "kokoro unreachable: "+err.Error(), "")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = resp.Status
		}
		writeError(w, resp.StatusCode, msg, "")
		return
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(http.StatusOK)
	streamCopy(w, r, resp.Body)
}

// ttsVoiceList is the shape kokoro's /audio/voices answers with: voices as
// plain strings, or as {id, name} objects (the endpoint has returned both).
type ttsVoiceList struct {
	Voices []json.RawMessage `json:"voices"`
}

// handleTTSVoices proxies kokoro's /audio/voices so the settings dialog can
// offer the real voice list instead of a hardcoded one. Failures answer with
// an empty list and narrated-style 200 so the browser keeps its fallback.
func (s *server) handleTTSVoices(w http.ResponseWriter, r *http.Request) {
	empty := map[string]any{"voices": []string{}}
	tts, err := normalizeEngine(s.cfg.TTSURL, s.cfg.TTSKey)
	if err != nil {
		writeJSON(w, http.StatusOK, empty)
		return
	}
	if v := strings.TrimSpace(r.Header.Get("X-Web-Tts-Key")); v != "" {
		tts.apiKey = v
	}
	treq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, tts.base+"/audio/voices", nil)
	if err != nil {
		writeJSON(w, http.StatusOK, empty)
		return
	}
	setAuth(treq, tts.apiKey)
	resp, err := s.client.Do(treq)
	if err != nil {
		writeJSON(w, http.StatusOK, empty)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		writeJSON(w, http.StatusOK, empty)
		return
	}
	var list ttsVoiceList
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&list) == nil && len(list.Voices) > 0 {
		voices := make([]string, 0, len(list.Voices))
		for _, raw := range list.Voices {
			var str string
			if json.Unmarshal(raw, &str) == nil && str != "" {
				voices = append(voices, str)
				continue
			}
			var obj struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			}
			if json.Unmarshal(raw, &obj) == nil && obj.ID != "" {
				voices = append(voices, obj.ID)
			}
		}
		if len(voices) > 0 {
			empty = map[string]any{"voices": voices}
		}
	}
	writeJSON(w, http.StatusOK, empty)
}

type modelList struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

type propsCaps struct {
	ChatTemplateCaps struct {
		ReasoningEffortLevels []string `json:"reasoning_effort_levels"`
	} `json:"chat_template_caps"`
	NCtx int `json:"n_ctx"`
}

// handleCaps reports the reasoning effort levels the engine advertises via
// its /props endpoint, so the UI can offer them. Engines without the field
// answer with an empty list; the UI then falls back to a free-text input.
func (s *server) handleCaps(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Cmd != "" {
		// the harness manages its own reasoning and context window
		writeJSON(w, http.StatusOK, map[string]any{"reasoning_effort_levels": []string{}, "context_size": 0})
		return
	}
	levels := []string{}
	ctxSize := 0
	eng, err := s.resolveEngine(r)
	if err == nil {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, eng.base+"/props", nil)
		if err == nil {
			setAuth(req, eng.apiKey)
			resp, err := s.client.Do(req)
			if err == nil {
				defer func() { _ = resp.Body.Close() }()
				if resp.StatusCode == http.StatusOK {
					var props propsCaps
					if json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&props) == nil {
						if props.ChatTemplateCaps.ReasoningEffortLevels != nil {
							levels = props.ChatTemplateCaps.ReasoningEffortLevels
						}
						ctxSize = props.NCtx
					}
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"reasoning_effort_levels": levels,
		"context_size":            ctxSize,
	})
}

func (s *server) handleModels(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Cmd != "" {
		// single picker entry; the wrapper receives it as the model field and
		// decides the real model (its own default when it is cmdModelName).
		writeJSON(w, http.StatusOK, map[string]any{"models": []string{cmdModelName}})
		return
	}
	eng, err := s.resolveEngine(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "")
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, eng.base+"/models", nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "")
		return
	}
	setAuth(req, eng.apiKey)
	resp, err := s.client.Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "engine unreachable: "+err.Error(), "")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized {
		writeError(w, http.StatusUnauthorized, "engine asked for an API key", "api_key_required")
		return
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		writeError(w, resp.StatusCode, strings.TrimSpace(string(body)), "")
		return
	}
	var list modelList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		writeError(w, http.StatusBadGateway, "bad models response: "+err.Error(), "")
		return
	}
	ids := make([]string, 0, len(list.Data))
	for _, m := range list.Data {
		ids = append(ids, m.ID)
	}
	// the picker falls back to the first entry, so hand it over sorted a-z
	slices.Sort(ids)
	writeJSON(w, http.StatusOK, map[string]any{"models": ids})
}

// followupReq is what the browser sends: the conversation so far plus the
// model to ask.
type followupReq struct {
	Model    string           `json:"model"`
	Messages []map[string]any `json:"messages"`
}

const (
	followupCount  = 3    // questions suggested per answer
	followupHist   = 8    // conversation messages kept in the prompt
	followupMaxRun = 1500 // characters kept per message
)

// handleFollowups asks the engine for short follow-up questions the user
// could ask next. Best effort: any failure answers with an empty list.
func (s *server) handleFollowups(w http.ResponseWriter, r *http.Request) {
	empty := map[string]any{"followups": []string{}}
	var req followupReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusOK, empty)
		return
	}

	content := ""
	if s.cfg.Cmd != "" {
		// best effort: a failing harness just means no follow-up chips
		out, _ := runCommand(r.Context(), s.cfg.Cmd, map[string]any{
			"model":    req.Model,
			"messages": []map[string]any{{"role": "user", "content": followupPrompt(req.Messages)}},
		}, nil)
		content = strings.TrimSpace(out)
	} else {
		eng, err := s.resolveEngine(r)
		if err != nil {
			writeJSON(w, http.StatusOK, empty)
			return
		}

		payload, err := json.Marshal(map[string]any{
			"model":  req.Model,
			"stream": false,
			"messages": []map[string]any{{
				"role":    "user",
				"content": followupPrompt(req.Messages),
			}},
		})
		if err != nil {
			writeJSON(w, http.StatusOK, empty)
			return
		}
		ereq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, eng.base+"/chat/completions", bytes.NewReader(payload))
		if err != nil {
			writeJSON(w, http.StatusOK, empty)
			return
		}
		ereq.Header.Set("Content-Type", "application/json")
		setAuth(ereq, eng.apiKey)

		resp, err := s.client.Do(ereq)
		if err != nil {
			writeJSON(w, http.StatusOK, empty)
			return
		}
		defer func() { _ = resp.Body.Close() }()

		var data struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 1024*1024)).Decode(&data) == nil && len(data.Choices) > 0 {
			content = data.Choices[0].Message.Content
		}
	}
	followups := parseFollowups(content)
	if followups == nil {
		followups = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"followups": followups})
}

func followupPrompt(messages []map[string]any) string {
	var b strings.Builder
	b.WriteString("Recent part of a conversation between a user and an assistant:\n\n")
	if n := len(messages); n > followupHist {
		messages = messages[n-followupHist:]
	}
	for _, m := range messages {
		role, _ := m["role"].(string)
		content, _ := m["content"].(string)
		content = strings.TrimSpace(content)
		if len(content) > followupMaxRun {
			content = content[:followupMaxRun] + "..."
		}
		if content == "" {
			continue
		}
		fmt.Fprintf(&b, "%s: %s\n", role, content)
	}
	fmt.Fprintf(&b, "\nSuggest up to %d short follow-up questions the user might ask next to keep the conversation going. Reply with the questions only, one per line. No numbering, no bullets, no quotes, no preamble. Each question under 90 characters.", followupCount)
	return b.String()
}

// parseFollowups turns whatever the engine answered into a short list of
// questions: plain lines, numbered or bulleted lists, code fences and JSON
// arrays are all accepted.
func parseFollowups(content string) []string {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil
	}
	if strings.HasPrefix(content, "```") {
		if i := strings.Index(content, "\n"); i >= 0 {
			content = content[i+1:]
		}
		if j := strings.LastIndex(content, "```"); j >= 0 {
			content = content[:j]
		}
	}
	if strings.HasPrefix(content, "[") {
		var arr []string
		if json.Unmarshal([]byte(content), &arr) == nil {
			return cleanFollowups(arr)
		}
	}
	var lines []string
	for _, line := range strings.Split(content, "\n") {
		if l := stripFollowupBullet(line); l != "" {
			lines = append(lines, l)
		}
	}
	return cleanFollowups(lines)
}

// narrateReq is what the browser sends for the spoken version of an
// answer: the original text plus the model to rewrite it with.
type narrateReq struct {
	Model string `json:"model"`
	Text  string `json:"text"`
}

// handleNarrate asks the engine for a spoken-friendly version of an answer:
// numbers spelled the way they are read, "slash" words split into words,
// symbols written out. The on-screen answer is not touched. Best effort:
// any failure answers with the original text unchanged and narrated=false,
// so the browser does not cache it as a successful narration.
func (s *server) handleNarrate(w http.ResponseWriter, r *http.Request) {
	empty := map[string]any{"text": "", "narrated": false}
	var req narrateReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusOK, empty)
		return
	}
	answer := strings.TrimSpace(req.Text)
	if answer == "" {
		writeJSON(w, http.StatusOK, empty)
		return
	}

	out := answer
	narrated := false
	if s.cfg.Cmd != "" {
		// best effort: a failing harness leaves the original text
		if rewrote, err := runCommand(r.Context(), s.cfg.Cmd, map[string]any{
			"model":    req.Model,
			"messages": []map[string]any{{"role": "user", "content": narratePrompt(answer)}},
		}, nil); err == nil {
			if v := strings.TrimSpace(rewrote); v != "" {
				out = v
				narrated = true
			}
		}
	} else {
		eng, err := s.resolveEngine(r)
		if err != nil {
			writeJSON(w, http.StatusOK, empty)
			return
		}

		payload, err := json.Marshal(map[string]any{

			"model":  req.Model,
			"stream": false,
			"messages": []map[string]any{{
				"role":    "user",
				"content": narratePrompt(answer),
			}},
		})
		if err != nil {
			writeJSON(w, http.StatusOK, empty)
			return
		}
		erequest, err := http.NewRequestWithContext(r.Context(), http.MethodPost, eng.base+"/chat/completions", bytes.NewReader(payload))
		if err != nil {
			writeJSON(w, http.StatusOK, empty)
			return
		}
		erequest.Header.Set("Content-Type", "application/json")
		setAuth(erequest, eng.apiKey)

		resp, err := s.client.Do(erequest)
		if err != nil {
			writeJSON(w, http.StatusOK, empty)
			return
		}
		defer func() { _ = resp.Body.Close() }()

		var data struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&data) == nil && len(data.Choices) > 0 {
			if v := strings.TrimSpace(data.Choices[0].Message.Content); v != "" {
				out = v
				narrated = true
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"text": out, "narrated": narrated})
}

// narratePrompt builds the rewrite instruction. Only the answer itself is
// sent, so slash words and symbols can only be spelled out from the answer.
func narratePrompt(answer string) string {
	var b strings.Builder
	b.WriteString("Rewrite the text below so it sounds natural when read aloud by a speech synthesizer. Keep the same wording, language, order and meaning, and keep markdown so lists and code fences survive.\n\n")
	b.WriteString("Rules:\n")
	b.WriteString("- Write numbers, dates, units and symbols the way they are spoken, e.g. \"2024\" as \"twenty twenty-four\", \"3.5\" as \"three point five\", \"10%\" as \"ten percent\", \"5 km/h\" as \"five kilometres per hour\", \"42\" in a list as \"item forty-two\".\n")
	b.WriteString("- Write slash-separated words out with \"or\" or \"and\": \"yes/no\" as \"yes or no\", \"read/write\" as \"read and write\", \"w/o\" as \"without\". Keep \"e.g.\" and \"etc.\".\n")
	b.WriteString("- Spell out other symbols: \"&\" as \"and\", \"@\" as \"at\", \"#\" as \"number\" or \"pound\" depending on context.\n")
	b.WriteString("- Do NOT expand code blocks, code, commands, URLs or file names; keep them as they are.\n")
	b.WriteString("- No preamble, no explanation: reply with the rewritten text only.\n\n")
	fmt.Fprintf(&b, "Text:\n%s", answer)
	return b.String()
}

func stripFollowupBullet(line string) string {
	line = strings.TrimSpace(line)
	for _, p := range []string{"- ", "* ", "> "} {
		line = strings.TrimPrefix(line, p)
	}
	// numbered: "1. foo", "12) foo"
	i := 0
	for i < len(line) && i < 4 && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if i > 0 && i < len(line) && (line[i] == '.' || line[i] == ':' || line[i] == ')') {
		if rest := strings.TrimSpace(line[i+1:]); rest != "" {
			return rest
		}
	}
	return strings.TrimSpace(line)
}

func cleanFollowups(lines []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, l := range lines {
		l = strings.TrimSpace(strings.Trim(strings.TrimSpace(l), "\"'`"))
		if l == "" || seen[l] {
			continue
		}
		if len(l) > 120 {
			l = l[:117] + "..."
		}
		seen[l] = true
		out = append(out, l)
		if len(out) == followupCount {
			break
		}
	}
	return out
}

func (s *server) handleChat(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Cmd != "" {
		s.handleChatCommand(w, r)
		return
	}
	eng, err := s.resolveEngine(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "")
		return
	}
	var body map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024*1024)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "bad request body: "+err.Error(), "")
		return
	}
	messages, _ := body["messages"].([]any)
	webTools := r.Header.Get("X-Web-Tools") == "1"

	// Data files attached by the browser are stored per session and become
	// visible to the model through the code interpreter tools.
	pyboxOn := strings.TrimSpace(s.cfg.PyBoxURL) != ""
	if rawFiles, ok := body["files"]; ok && pyboxOn {
		if arr, ok := rawFiles.([]any); ok {
			for _, f := range decodeChatFiles(arr) {
				s.files.putUpload(r.Header.Get("X-Session-Id"), f.Name, f.Mime, f.Data)
			}
		}
		delete(body, "files")
	}

	// Tool loop: the engine may answer with tool calls instead of text. We
	// execute them against the search API, feed the results back and ask
	// again, until the engine produces a final answer.
	// sseMode records whether the response already became an event stream:
	// a JSON-answering engine that needs tool rounds switches over so the
	// tool rows and the final answer still reach the UI.
	sseMode := false
	for round := 0; ; round++ {
		if webTools {
			tools := webToolDefs()
			if pyboxOn {
				tools = append(tools, pyboxToolDefs()...)
			}
			// The memory tools need both a URL and an API key: without
			// either, every call would fail, so they stay hidden until the
			// server has a URL (-memento / MEMENTO_URL) and the browser
			// sends a key (X-Memento-Key — a frontend setting).
			if mem := s.resolveMemento(r); mem.base != "" && mem.apiKey != "" {
				tools = append(tools, mementoToolDefs()...)
			}
			body["tools"] = tools
			// The engine only sees the fence conventions through the tool
			// definitions; append the hint as the last message as well, since
			// trailing instructions land more reliably in the prompt. This is
			// the path the HTTP backend uses, where no harness wrapper runs.
			body["messages"] = append(append([]any{}, messages...),
				map[string]any{"role": "system", "content": s.chatHint(r)})
		} else {
			delete(body, "tools")
			body["messages"] = messages
		}

		payload, err := json.Marshal(body)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), "")
			return
		}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, eng.base+"/chat/completions", bytes.NewReader(payload))
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error(), "")
			return
		}
		req.Header.Set("Content-Type", "application/json")
		setAuth(req, eng.apiKey)

		resp, err := s.client.Do(req)
		if err != nil {
			writeError(w, http.StatusBadGateway, "engine unreachable: "+err.Error(), "")
			return
		}

		if resp.StatusCode == http.StatusUnauthorized {
			msg := "engine asked for an API key"
			var errBody struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&errBody) == nil && errBody.Error.Message != "" {
				msg = errBody.Error.Message
			}
			_ = resp.Body.Close()
			writeError(w, http.StatusUnauthorized, msg, "api_key_required")
			return
		}

		if resp.StatusCode != http.StatusOK {
			if v := resp.Header.Get("Content-Type"); v != "" {
				w.Header().Set("Content-Type", v)
			}
			w.WriteHeader(resp.StatusCode)
			streamCopy(w, r, resp.Body)
			_ = resp.Body.Close()
			return
		}

		if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
			if !sseMode {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Cache-Control", "no-cache")
				w.Header().Set("X-Accel-Buffering", "no")
				w.WriteHeader(http.StatusOK)
				sseMode = true
			}

			out := streamEngineChat(w, resp.Body)
			_ = resp.Body.Close()

			normalizeToolCallIDs(out.toolCalls)
			out.toolCalls = dropBrokenCalls(out.toolCalls)
			if !webTools || len(out.toolCalls) == 0 || round >= s.toolRoundCap() {
				return
			}
			messages = append(messages, assistantToolMessage(out.content, out.toolCalls))
			messages = s.runToolCalls(w, r, out.toolCalls, messages)
			continue
		}

		var data map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
			_ = resp.Body.Close()
			writeError(w, http.StatusBadGateway, "bad engine response: "+err.Error(), "")
			return
		}
		_ = resp.Body.Close()

		var calls []toolCall
		if webTools && round < s.toolRoundCap() {
			calls = toolCallsFromChoice(choiceFromData(data))
			normalizeToolCallIDs(calls)
			calls = dropBrokenCalls(calls)
		}
		if len(calls) > 0 {
			messages = append(messages, assistantToolMessage(choiceContent(choiceFromData(data)), calls))
			if !sseMode {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Cache-Control", "no-cache")
				w.Header().Set("X-Accel-Buffering", "no")
				w.WriteHeader(http.StatusOK)
				sseMode = true
			}
			messages = s.runToolCalls(w, r, calls, messages)
			continue
		}

		if sseMode {
			writeSSEAnswer(w, data)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(data)
		return
	}
}

// writeSSEAnswer turns a plain-JSON engine answer into the SSE deltas the
// browser parser expects: reasoning first, then content, then usage. It is
// used when a JSON-answering engine needed tool rounds, because by then the
// response has already switched to event-stream.
func writeSSEAnswer(w http.ResponseWriter, data map[string]any) {
	choice := choiceFromData(data)
	msg, _ := choice["message"].(map[string]any)
	delta := map[string]any{}
	for _, key := range []string{"reasoning_content", "reasoning", "thinking"} {
		if v, ok := msg[key].(string); ok && v != "" {
			delta["reasoning_content"] = v
			break
		}
	}
	if v, ok := msg["content"].(string); ok && v != "" {
		delta["content"] = v
	}
	event := map[string]any{"choices": []map[string]any{{"delta": delta}}}
	if u, ok := data["usage"]; ok && u != nil {
		event["usage"] = u
	}
	if b, err := json.Marshal(event); err == nil {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}

// streamResult is what the proxy collects from one engine stream.
type streamResult struct {
	content   string
	toolCalls []toolCall
}

// handleChatCommand is the command backend branch of handleChat: the
// browser's {model, messages} goes to WEBAI_CMD as JSON on stdin and the
// markdown the harness prints on stdout is re-streamed to the browser as
// OpenAI SSE delta events. The tool loop and web tools are skipped: the
// harness runs its own tools.
// widgetHint is appended to harness requests so the command backend,
// which never sees the tool definitions, still knows the fence conventions
// for the interactive widgets. It goes last on purpose: harnesses fold the
// messages into one prompt and follow trailing instructions more reliably.
// It lives only in the request payload, so the conversation never shows it.
const widgetHint = "UI conventions for this chat: the browser replaces fenced blocks with interactive widgets, so follow them strictly.\n" +
	"- Stock chart or price data for a ticker: fence with language stock-chart, first line the Yahoo Finance ticker (optionally followed by an initial range like 1y or 1mo).\n" +
	"- Weather for a place: fence with language weather, first line the place name.\n" +
	"- Product prices, reviews or comparison (even when you answer from your own knowledge): ALWAYS include a fence with language product and the product query on the first line, and write a short markdown comparison table plus a recommendation.\n" +
	"- World clock / times in several places: fence with language clock, first line the places comma-separated (e.g. Dublin,Tokyo,New York).\n" +
	"- Recipe: fence with language recipe, first line the dish or ingredient query (descriptive is fine: TheMealDB may lack the dish and the widget then lists web recipe links); the widget lists cards and opens ingredients + steps.\n" +
	"- Background knowledge about a person, place or thing: fence with language wiki, first line the Wikipedia article title.\n" +
	"- Books or series about a topic: fence with language media, first line the query.\n" +
	"- SVG drawing, illustration, icon or UI mockup: write the SVG markup yourself in a fence with language svg — the browser renders it live. Do NOT call run_python just to write or save an SVG file; reserve it for charts computed from data or when the user wants other downloadable files.\n" +
	"- Any chart drawn from data: fence with language chart whose body is a JSON spec. Types: line or bar with x labels plus one to three series ({\"type\":\"bar\",\"x\":[...],\"series\":[{\"name\":...,\"data\":[...]}]}), scatter with series points ([[x, y] pairs]), pie with slices, sunburst with a nested tree, sankey with nodes and links, heatmap with rows/cols/matrix. Optional title. Use it instead of ASCII bars whenever the user asks for a chart.\n" +
	"Examples:\n\n```stock-chart\nDELL\n```\n\n```weather\nDublin\n```\n\n```product\nmechanical keyboard\n```\n\n```clock\nDublin,Tokyo\n```\n\n```recipe\nbeef stew\n```\n\n```wiki\nDublin\n```\n\n```media\ndiscworld\n```\n\n```chart\n{\"type\":\"bar\",\"x\":[\"q1\",\"q2\"],\"series\":[{\"name\":\"revenue\",\"data\":[12,19]},{\"name\":\"costs\",\"data\":[8,9]}]}\n```\n\nDo not draw the charts yourself; place the fences where the widget should appear.\n" +
	"\n```svg\n<svg xmlns=\"http://www.w3.org/2000/svg\" viewBox=\"0 0 100 60\"><circle cx=\"50\" cy=\"30\" r=\"20\" fill=\"orange\"/></svg>\n```"

func (s *server) handleChatCommand(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024*1024)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "bad request body: "+err.Error(), "")
		return
	}
	// The harness runs its own tools, so it never sees the web tool
	// definitions: hand it the fence convention instead, as the last
	// message so it lands at the end of the harness prompt.
	messages, _ := body["messages"].([]any)
	messages = append(messages, map[string]any{"role": "system", "content": widgetHint})
	payload := map[string]any{"model": body["model"], "messages": messages}

	// The SSE headers are only written once the harness produces its first
	// line, so a command that fails immediately still answers with a clean
	// 502 instead of an empty stream.
	rc := http.NewResponseController(w)
	started := false
	begin := func() {
		if started {
			return
		}
		started = true
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
	}
	emit := func(line string) {
		begin()
		data, err := json.Marshal(map[string]any{
			"choices": []map[string]any{{"delta": map[string]string{"content": line + "\n"}}},
		})
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		_ = rc.Flush()
	}

	_, err := runCommand(r.Context(), s.cfg.Cmd, payload, emit)
	if err != nil && !started {
		writeError(w, http.StatusBadGateway, "command backend: "+err.Error(), "")
		return
	}
	if started {
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		_ = rc.Flush()
	}
}

// streamEngineChat forwards the engine's SSE stream to the client chunk by
// chunk and, at the same time, parses it to collect the assistant content
// and any tool calls, so the tool loop can continue the conversation.
func streamEngineChat(w http.ResponseWriter, body io.Reader) streamResult {
	rc := http.NewResponseController(w)
	buf := make([]byte, 8*1024)
	var pending []byte
	var res streamResult
	calls := map[int]*toolCall{}

	parseInto := func(payload []byte) {
		var j struct {
			Choices []struct {
				Delta struct {
					Content   *string `json:"content"`
					ToolCalls []struct {
						Index    *int   `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal(payload, &j) != nil {
			return
		}
		for _, c := range j.Choices {
			if c.Delta.Content != nil {
				res.content += *c.Delta.Content
			}
			for _, tc := range c.Delta.ToolCalls {
				idx := 0
				if tc.Index != nil {
					idx = *tc.Index
				}
				call := calls[idx]
				if call == nil {
					call = &toolCall{}
					calls[idx] = call
				}
				if tc.ID != "" {
					call.id = tc.ID
				}
				if tc.Function.Name != "" {
					call.name = tc.Function.Name
				}
				call.args += tc.Function.Arguments
			}
		}
	}

	handleEvent := func(event []byte) {
		for _, line := range strings.Split(string(event), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := strings.TrimSpace(line[len("data:"):])
			if payload == "" || payload == "[DONE]" {
				continue
			}
			parseInto([]byte(payload))
		}
	}

	for {
		n, err := body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return res
			}
			_ = rc.Flush()
			pending = append(pending, buf[:n]...)
			for {
				i := bytes.Index(pending, []byte("\n\n"))
				if i < 0 {
					break
				}
				handleEvent(pending[:i])
				pending = pending[i+2:]
			}
		}
		if err != nil {
			break
		}
	}
	if len(pending) > 0 {
		handleEvent(pending)
	}

	maxIdx := -1
	for i := range calls {
		if i > maxIdx {
			maxIdx = i
		}
	}
	for i := 0; i <= maxIdx; i++ {
		if c := calls[i]; c != nil && (c.name != "" || c.id != "") {
			res.toolCalls = append(res.toolCalls, *c)
		}
	}
	return res
}

// streamCopy copies body to the client chunk by chunk, flushing so SSE
// events reach the browser as they arrive.
func streamCopy(w http.ResponseWriter, r *http.Request, body io.Reader) {
	rc := http.NewResponseController(w)
	buf := make([]byte, 8*1024)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			_ = rc.Flush()
		}
		if err != nil {
			return
		}
	}
}
