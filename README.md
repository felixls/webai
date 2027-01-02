# webai

> **A chat frontend for any OpenAI-compatible engine — in one Go binary.**
> Point it at llama.cpp, vLLM, Ollama, LM Studio, OpenAI or OpenRouter and
> you get a full chat UI: streaming, web tools, dictation, read-aloud, image
> attachments. No node, no build step, no framework.

[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go 1.27+](https://img.shields.io/badge/Go-1.27+-00ADD8.svg)](go.mod)

[![webai screenshot](screenshot.png)](screenshot.png)

The backend is a thin, engine-agnostic proxy: it forwards to whatever
OpenAI-compatible server you name and streams the response straight through.
The frontend is plain HTML/CSS/JS embedded with `embed.FS` — edit it, reload,
no toolchain. The whole thing is one binary you can copy to a server.

## Contents

- [Run](#run)
- [Docker / Podman](#docker--podman)
- [Flags](#flags)
- [API key](#api-key)
- [Endpoints](#endpoints)
- [Command backend (AI harness)](#command-backend-ai-harness)
- [Web tools](#web-tools)
- [Code interpreter (pybox)](#code-interpreter-pybox)
- [What you get](#what-you-get)
- [Dev](#dev)

## Run

```sh
make build
./bin/webai -engine http://localhost:8080   # llama-server
```

Open **http://localhost:8090**.

Other engines:

```sh
./bin/webai -engine http://localhost:11434            # Ollama (OpenAI endpoint)
./bin/webai -engine http://localhost:8000/v1          # vLLM
./bin/webai -engine https://openrouter.ai/api/v1 -api-key "$OPENROUTER_API_KEY"
```

## Docker / Podman

The Containerfile is multi-stage, so no Go toolchain is needed on the host:

```sh
podman build -t webai .          # or: docker build -t webai .
```

Run it against an engine on the host (llama-server on :8080):

```sh
# podman: host services are reachable via host.containers.internal
podman run --rm -p 8090:8090 webai \
  -engine http://host.containers.internal:8080

# docker on Linux: host.docker.internal needs a hint on older versions
docker run --rm -p 8090:8090 \
  --add-host=host.docker.internal:host-gateway webai \
  -engine http://host.docker.internal:8080

# or skip the network trickery entirely and share the host network
podman run --rm --network host webai -engine http://localhost:8080
```

Configuration works the same as the binary: flags or env vars.

```sh
podman run --rm -p 8090:8090 \
  -e WEBAI_ENGINE=https://openrouter.ai/api/v1 \
  -e WEBAI_API_KEY="$OPENROUTER_API_KEY" \
  webai
```

Open http://localhost:8090.

## Flags

Every flag also has an env var, so containers and systemd units can stay
flag-free.

| Flag | Env | Default | Meaning |
| --- | --- | --- | --- |
| `-listen` | `WEBAI_LISTEN` | `:8090` | address to listen on |
| `-engine` | `WEBAI_ENGINE` | `http://localhost:8080` | engine base URL; `/v1` is appended when missing |
| `-api-key` | `WEBAI_API_KEY` | empty | API key sent to the engine |
| `-cmd` | `WEBAI_CMD` | empty | command backend (AI harness): wrapper script getting the request JSON on stdin and printing markdown on stdout; overrides the engine |
| `-search` | `WEBAI_SEARCH_URL` | empty | search API used by the web tools; empty disables them |
| `-tts` | `WEBAI_TTS_URL` | empty | kokoro TTS base URL used for read-aloud responses |
| `-tts-key` | `WEBAI_TTS_KEY` | empty | API key for the kokoro TTS server |
| `-stt` | `WEBAI_STT_URL` | empty | wyoming STT server `host:port` used for speech-to-text |
| `-memento` | `MEMENTO_URL` | empty | memento memory API base URL used by the memory tools; empty disables them |
| `-pybox` | `WEBAI_PYBOX_URL` | `http://localhost:8091` | python sandbox base URL used by the code interpreter (`run_python` / `list_files`); empty disables it |
| `-pybox-timeout` | `WEBAI_PYBOX_TIMEOUT` | `120s` | per-execution timeout of the code interpreter |

## API key

If the engine answers `401`, the app prompts for an API key in the browser.
The key is stored in the browser (localStorage) and sent with every request
via the `X-Engine-Key` header, so a wrong or missing key never needs a
server restart. Settings also allows overriding the engine URL and the key
per browser; empty values fall back to the server defaults.

## Endpoints

| Method | Path | Meaning |
| --- | --- | --- |
| GET | `/` | the chat UI |
| GET | `/api/config` | `{engine, cmd, hasKey, hasSearch, ttsUrl, hasTtsKey, sttUrl}` server defaults |
| GET | `/api/models` | model list, proxied from `<engine>/models` |
| GET | `/api/caps` | `reasoning_effort_levels` and `context_size`, from `<engine>/props` |
| POST | `/api/chat` | chat completions, streamed, proxied from `<engine>/chat/completions` |
| POST | `/api/followups` | `{messages}` in, `{followups: [...]}` out: asks the engine for short follow-up questions shown as clickable chips |
| POST | `/api/narrate` | `{text}` in, `{text, narrated}` out: asks the engine for a spoken-friendly rewrite of an answer (numbers, slash words and symbols written out); used by read aloud, failures answer with the original text and `narrated: false` |
| POST | `/api/tts` | `{text, voice}` in, mp3 out: read-aloud responses, proxied from `<tts>/audio/speech` (kokoro); empty voice falls back to `af_heart` |
| GET | `/api/tts/voices` | `{voices: [...]}` out: the kokoro voice list for the Settings picker, normalized from strings or `{id, name}` objects; failures answer empty so the browser keeps its fallback list |
| POST | `/api/stt` | WAV in, `{text}` out: dictation, transcribed by a wyoming STT server (`-stt`; `X-Web-Stt-Url` overrides per request) |
| GET | `/api/files/{id}` | a file attached to the conversation or produced by the code interpreter, served as a download |
| POST | `/api/research` | `{query, model?}` in, `{id, status}` out: starts an async deep research job (needs `-search`) |
| GET | `/api/research/{id}` | `{status, steps, sources, report}` out: poll the job; `report` is filled when it finishes |

Engine-specific body fields (`top_k`, `min_p`, ...) pass through untouched;
the proxy only adds `tools` and appends messages when the tool loop runs.

## Command backend (AI harness)

`-cmd` / `WEBAI_CMD` replaces the HTTP engine with an external command —
for example an AI harness like the pi harness or the devin CLI. The command
is run via `sh -c` and speaks a simple contract:

- **stdin**: the request the browser would have sent, as JSON:
  `{"model": "...", "messages": [{"role": "...", "content": "..."}]}`
- **stdout**: the answer as markdown, streamed line by line (each line
  becomes an SSE delta event, so the UI still shows live output).
- **stderr**: ignored, except in the error message when the command fails
  before printing anything (then `/api/chat` answers 502)

When the command backend is active:

- `/api/models` offers the single model `harness`; the wrapper receives it in
  the `model` field and decides the real model (its own default when it is
  `harness` or empty).
- The web tools loop is skipped — the harness runs its own tools.
- `/api/caps` reports no reasoning levels and no context size.
- `/api/followups` and `/api/narrate` route through the same command.

Ready-made wrappers ship in `scripts/`:

```sh
export WEBAI_CMD=$HOME/bin/pi-ask     # pi harness (pi --print --no-session)
export WEBAI_CMD=$HOME/bin/devin-ask  # devin CLI (devin -p --prompt-file)
```

Both need `jq` and pass the model field through as `--model` when it is set
and not `harness`.

## Web tools

When the browser sends `X-Web-Tools: 1` (the default; toggle in Settings)
and the server has a search API configured (`-search` / `WEBAI_SEARCH_URL`),
the proxy offers the model two tools and runs the agent loop itself:

- `web_search` — POSTs `{query, count}` to `<search>/api/search`
- `web_fetch` — POSTs `{url}` to `<search>/api/fetch`, result truncated to
  12000 characters

The search service answers `/api/search` with `{results: [{title, url,
snippet}]}` and `/api/fetch` with `{title, content}` (readable page content).
Without `-search` the toggle is disabled in the UI. If the engine answers
with tool calls, the proxy executes them, appends the assistant + tool
messages, and asks the engine again (upper bound: 5 rounds). While tools run,
synthetic `{"tool": ...}` SSE events are emitted so the UI can show
`search "..." ok` rows above the answer. Tool exchanges are kept in the
conversation history, so follow-up questions do not re-search. Engines whose
chat template does not support tools: turn the toggle off.

### Memory tools (Memento)

The Memento **URL is backend config** (`-memento` / `MEMENTO_URL`; empty
disables the memory tools), while the **API key is a frontend setting**: the
browser sends it as an `X-Memento-Key` header (Settings dialog, kept in
localStorage) — there is no server-side default for it. The five memory
tools join the same loop once the server has a URL and the browser sent an
API key:

- `memory_query` — LLM-synthesized answer from the knowledge base (reads
  full concept content; slower than the rest, so it gets a 5-minute timeout)
- `memory_search` — fast deterministic keyword/semantic search; returns
  ranked hits (title/path/snippet), not full content
- `memory_get` — full content of one concept by its bundle path
- `memory_add` / `memory_update` — persist/patch knowledge; queued and
  applied by a background worker (~10 minutes), so the tool text says the
  change is not visible yet

Without a key in the browser the model never sees them.

## Code interpreter (pybox)

The code interpreter lets the model execute Python in a sandbox: upload
CSV/Excel/PDF/JSON files, ask for cleaning, statistics or charts, and get
back downloadable files (CSV, XLSX, PNG). The sandbox is a small sidecar
service, **pybox** — it needs its own Python image, so it runs separately
from the webai binary.

### Run pybox on localhost

With Docker or Podman (recommended — same container definition as the deployed setup):

```sh
podman build -t pybox -f services/pybox/Containerfile .   # or: docker build ...
podman run --rm -p 8091:8091 pybox
```

With a local Python 3.13+: install the libraries the sandbox offers, then
start `server.py`:

```sh
python3 -m pip install pandas openpyxl xlrd matplotlib pyarrow pdfplumber pypdf python-docx pycairo opencv-python-headless pypotrace vtracer reportlab fpdf2 weasyprint
python3 services/pybox/server.py          # listens on :8091
```

Then point webai at it (this is also the default, so it just works):

```sh
./bin/webai -engine http://localhost:8080            # WEBAI_PYBOX_URL defaults to http://localhost:8091
./bin/webai -pybox http://localhost:8091
./bin/webai -pybox ""                                # empty disables the interpreter
```

The health endpoint is `GET http://localhost:8091/live`. In the UI, the
data-file upload chips and the `run_python` / `list_files` tools only
appear once the server reports `hasPybox: true` (`/api/config`).

Notes:

- The sandbox keeps **files in memory only** — uploads and produced files
  live in the webai process (per conversation session) and do not survive
  a restart. Uploads ride along with every chat request, so they come back
  on their own; the browser additionally mirrors every **produced file**
  into IndexedDB, so its download card keeps working after a restart.
- Every execution runs in a fresh temp directory inside the pybox
  container, as an isolated interpreter (`python -I`), with a timeout
  (`-pybox-timeout`, default 120s; up to 5 files and 10 MB each come back
  as downloads).
- Sandbox tuning is env-driven: `PYBOX_LISTEN` (`:8091`),
  `PYBOX_MAX_BODY` (32 MB), `PYBOX_MAX_FILE_BYTES` (10 MB),
  `PYBOX_MAX_FILES` (5), `PYBOX_MAX_CONCURRENCY` (4; extra requests get a
  503 "pybox is busy").

## What you get

**Conversations**

- Stored in the browser (localStorage); a fresh chat opens on load and
  previous conversations stay in the sidebar.
- Enter sends, Shift+Enter is a newline; the send button becomes **Stop**
  while streaming.
- Every message has a copy button (appears on hover). AI answers also get a
  **retry** button that regenerates from that point (later turns are dropped),
  and any message can be deleted — deleting the last one removes the
  conversation.
- After each answer the engine suggests follow-up questions; they appear as
  clickable chips and send themselves as the next message.
- **Share settings between devices** — Settings → *Share (QR)* shows a QR
  code holding the settings encrypted (PBKDF2 + AES-GCM); type the short
  numeric key on the other device to unlock them. The key never appears in
  the QR, and needs a secure context (`https://` or `localhost`) for
  WebCrypto.

**Models and reasoning**

- The model picker is filled from `<engine>/models`; free text is allowed.
- Model thoughts render in a collapsible block, collapsed by default. They
  come from a separate reasoning field (`reasoning_content`, `reasoning`,
  `thinking`) *or* from inline `<think>` tags, so both work.
- Thinking level is sent as `reasoning_effort`. When the engine advertises
  its levels (llama-server does, via `/props`) you get a dropdown, otherwise
  a free-text field.
- Answers show live stats when the engine reports usage
  (`stream_options: include_usage` is sent automatically): tokens/sec, token
  count and context left. Context left needs the context size, which
  llama-server exposes via `/props` (`n_ctx`); other engines skip that part.
- Settings: engine URL, API key, system prompt, temperature, max tokens.

**Hands-free**

- **Dictation** — the mic button records and shows a live voice wave in the
  input card. Stop manually, or automatically (browser engine on silence;
  wyoming engine after trailing silence or a 2-minute cap). The transcript
  lands in the input so you can edit it before sending. Two engines,
  switchable in Settings: the browser's Web Speech API (default, with live
  interim results) or a wyoming STT server (`-stt` / `WEBAI_STT_URL`, URL
  overridable per browser). Browsers without Web Speech — and recordings the
  browser engine cannot transcribe — fall back to the wyoming server.
- **Read aloud** — a speak button on every AI answer, using the browser's TTS
  by default or kokoro (`-tts` / `WEBAI_TTS_URL`, key via `-tts-key` /
  `WEBAI_TTS_KEY` or the Settings dialog), with the voice selectable from the
  server's own voice list. Optional auto read-aloud toggle. Before speaking,
  the answer goes through the engine once (`/api/narrate`) for a
  spoken-friendly rewrite — numbers, slash-separated words and symbols written
  the way they are read aloud. The rewrite is cached per message; a failed
  rewrite is read as the original text but not cached, so the next read-aloud
  retries it.

**Rendering and attachments**

- Markdown with code blocks and copy buttons; dark/light theme.
- Syntax highlighting via a vendored highlight.js (~38 common languages: go,
  python, js/ts, rust, c/c++, java, sql, bash, json, yaml...). Fences without
  a language hint are auto-detected.
- **SVG code blocks** (an ```svg fence, or any block whose content is
  `<svg>...</svg>`) render a live preview on a light canvas by default; the
  codebar gets a preview/code toggle next to the copy button. Click the
  preview or its expand button to open it full-page in an overlay; close with
  the button, a click outside, or Esc.
- **Image attachments** — the `image` button, clipboard paste and drag & drop
  all work. Large images are downscaled to 1280px JPEG so conversations stay
  inside the localStorage quota. They are sent as OpenAI `image_url` content
  parts, so vision models can describe them; thumbnails live in the message
  and open full-size in the overlay when clicked.

## Dev

```sh
make install   # golangci-lint + air, into ./bin
make test
make lint
make watch     # hot reload
```
