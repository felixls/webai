"use strict";

const $ = (sel) => document.querySelector(sel);

const SEND_ICON =
  '<svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 19V5"/><path d="m5 12 7-7 7 7"/></svg>';
const STOP_ICON =
  '<svg width="14" height="14" viewBox="0 0 24 24" fill="currentColor"><rect x="6" y="6" width="12" height="12" rx="2"/></svg>';

// the model chip button carries the selection in dataset.model
function modelValue() {
  return $("#model").dataset.model || "";
}

function setModel(id) {
  const btn = $("#model");
  btn.dataset.model = id;
  btn.title = id || "Default";
  const label = btn.querySelector(".model-label");
  if (label) label.textContent = id || "Default";
  settings.model = id;
  saveSettings();
}

const store = {
  get(key, fallback) {
    try {
      const v = JSON.parse(localStorage.getItem(key));
      return v === null || v === undefined ? fallback : v;
    } catch {
      return fallback;
    }
  },
  set(key, value) {
    try {
      localStorage.setItem(key, JSON.stringify(value));
    } catch {
      // quota exceeded; the newest state just stays in memory
    }
  },
};

// ---------------------------------------------------------------- file cache

// Produced files (run_python output) live in the server's in-memory store
// and vanish on restart, but the conversations that reference them persist
// in localStorage. Mirror every produced file into IndexedDB on first sight
// so its download card keeps working across reloads and restarts; the
// server endpoint stays the fallback.
const FILE_CACHE_MAX = 100; // keep in step with the server's per-session store

const fileCache = {
  db: null,
  urls: new Map(), // file id -> object URL, created once per cached file

  open() {
    if (this.db) return Promise.resolve(this.db);
    return new Promise((resolve, reject) => {
      const req = indexedDB.open("webai.files", 1);
      req.onupgradeneeded = () => req.result.createObjectStore("files");
      req.onsuccess = () => {
        this.db = req.result;
        resolve(this.db);
      };
      req.onerror = () => reject(req.error);
    });
  },

  async get(id) {
    try {
      const db = await this.open();
      return await new Promise((resolve) => {
        const req = db.transaction("files").objectStore("files").get(id);
        req.onsuccess = () => resolve(req.result || null);
        req.onerror = () => resolve(null);
      });
    } catch {
      return null;
    }
  },

  async put(id, rec) {
    try {
      const db = await this.open();
      await new Promise((resolve) => {
        const tx = db.transaction("files", "readwrite");
        tx.objectStore("files").put(rec, id);
        tx.oncomplete = tx.onerror = () => resolve();
      });
      this.prune();
    } catch {
      // private mode or quota trouble; the server copy still serves
    }
  },

  // Removes files whose messages are gone (thread or message deleted).
  delMany(ids) {
    for (const id of ids) {
      const u = this.urls.get(id);
      if (u) {
        URL.revokeObjectURL(u);
        this.urls.delete(id);
      }
    }
    if (!ids.size) return;
    (async () => {
      try {
        const db = await this.open();
        const tx = db.transaction("files", "readwrite");
        for (const id of ids) tx.objectStore("files").delete(id);
      } catch {
        // best effort; the LRU prune catches stragglers
      }
    })();
  },

  // Drops the oldest entries beyond FILE_CACHE_MAX.
  async prune() {
    try {
      const db = await this.open();
      const store = db.transaction("files").objectStore("files");
      const all = await new Promise((resolve) => {
        const out = [];
        const req = store.openCursor();
        req.onsuccess = () => {
          const cur = req.result;
          if (!cur) return resolve(out);
          out.push({ key: cur.key, at: (cur.value && cur.value.at) || 0 });
          cur.continue();
        };
        req.onerror = () => resolve(out);
      });
      if (all.length <= FILE_CACHE_MAX) return;
      all.sort((a, b) => a.at - b.at);
      const tx = db.transaction("files", "readwrite");
      for (const e of all.slice(0, all.length - FILE_CACHE_MAX)) {
        tx.objectStore("files").delete(e.key);
        const u = this.urls.get(e.key);
        if (u) {
          URL.revokeObjectURL(u);
          this.urls.delete(e.key);
        }
      }
    } catch {
      // pruning is best effort
    }
  },
};

// dropConvoFiles removes the produced files of a conversation from the
// IndexedDB cache: nothing renders them once the thread is gone.
function dropConvoFiles(convo) {
  const ids = new Set();
  for (const m of convo.messages) {
    for (const f of producedFiles(m)) ids.add(f.id);
  }
  fileCache.delMany(ids);
}

// fileCacheUrl returns a URL that reliably serves the file: the browser's
// IndexedDB copy when one exists (fetched from the server and cached on
// first sight), otherwise the given fallback (the server endpoint).
async function fileCacheUrl(id, fallback) {
  const cached = fileCache.urls.get(id);
  if (cached) return cached;
  let rec = await fileCache.get(id);
  if (!rec) {
    try {
      const res = await fetch("/api/files/" + id);
      if (res.ok) {
        rec = { blob: await res.blob(), at: Date.now() };
        await fileCache.put(id, rec);
      }
    } catch {
      // offline or gone; the fallback URL still shows whatever the server has
    }
  }
  if (!rec) return fallback;
  const url = URL.createObjectURL(rec.blob);
  fileCache.urls.set(id, url);
  return url;
}

function uid() {
  return crypto.randomUUID
    ? crypto.randomUUID()
    : Date.now().toString(36) + Math.random().toString(36).slice(2);
}

// ---------------------------------------------------------------- state

const settings = Object.assign(
  { engineUrl: "", apiKey: "", model: "", systemPrompt: "", temperature: "", maxTokens: "", thinking: "", webTools: true, theme: "dark", speak: false, ttsEngine: "browser", ttsKey: "", ttsVoice: "", sttEngine: "browser", sttUrl: "", mementoKey: "" },
  store.get("webai.settings", {})
);
let convos = store.get("webai.convos", []);
// hasSearch is reported by the server (/api/config): web tools only work
// when a search API is configured there.
let hasSearch = false;
// hasPybox: the code interpreter (run_python/list_files) needs the pybox
// sandbox configured on the server; data file uploads only work with it.
let hasPybox = false;
// sessionId ties the conversation's uploaded files to the server-side
// in-memory file store (X-Session-Id header). Each conversation carries its
// own sessionId (convo.sessionId) so threads do not share files; the global
// one is only a fallback for requests without an open conversation.
let sessionId = store.get("webai.sessionId", null) || uid();
store.set("webai.sessionId", sessionId);
// deepResearch: when on, send posts /api/research instead of /api/chat.
// Stored per conversation (convo.deepResearch); a new chat starts with it off.
let deepResearch = false;
let currentId = store.get("webai.currentId", null);
// Narrations are cached per message uid so a rewritten answer is only asked
// for once. Bump the version when the rewrite changes: older entries were
// stored by a fallback that could not tell success from failure, and are
// dropped instead of being read as if they were narrations.
const NARRATION_VERSION = 3;
const narratedCache = new Map(); // message uid -> narration text for read aloud
for (const [k, v] of Object.entries(store.get("webai.narrated", {}))) {
  if (v && typeof v === "object" && v.v === NARRATION_VERSION && typeof v.text === "string") {
    narratedCache.set(k, v.text);
  }
}
let activeStream = null; // { controller }
// editingUid: the uid of the user message being inline-edited, null when
// none is. Only one message can be edited at a time.
let editingUid = null;
let keyRetry = null;
let capsLevels = []; // reasoning_effort levels the engine advertises
let ctxSize = 0; // context window size, when the engine reports one

// ------------------------------------------------------------- read aloud

let speakCtl = null; // { idx, stop() } for the message currently read aloud
let speakToken = 0; // guards async kokoro fetches against stop/re-speak

// Asks the engine for a spoken-friendly version of the text (numbers, slash
// words and symbols written out). Returns null when the engine failed (the
// server marks it with narrated=false) so the caller reads the original
// text instead and does not cache the failure; the next speak retries.
async function narrateText(text, token) {
  const headers = { "Content-Type": "application/json" };
  Object.assign(headers, engineHeaders());
  const body = { text };
  const model = modelValue();
  if (model) body.model = model;
  const res = await fetch("/api/narrate", {
    method: "POST",
    headers,
    body: JSON.stringify(body),
  });
  if (!res.ok) throw new Error("HTTP " + res.status);
  const j = await res.json().catch(() => ({}));
  const out = (j.text || "").trim();
  if (!out || j.narrated === false || token !== speakToken) return null;
  return out;
}

// The text to read for a message: the cached narration when there is one,
// otherwise the plain markdown-derived text.
function speakableFor(msg) {
  const md = speakableText(messageView(msg).content);
  const n = msg.uid ? narratedCache.get(msg.uid) : null;
  return n || md;
}

// Messages persisted before uids existed get one lazily; returns the uid.
function msgUid(msg) {
  if (!msg.uid) {
    msg.uid = uid();
    persist();
  }
  return msg.uid;
}

// Strips markdown so an answer sounds natural when read aloud. Code fences
// keep their content; links keep their text. SVG charts are dropped: they
// are visual, and their labels and coordinates read badly aloud.
function speakableText(md) {
  // fences whose widgets carry the information visually: reading them aloud
  // adds nothing but a list of tickers or place names.
  const DROP = new Set(["stock-chart", "weather", "product", "clock", "recipe", "wiki", "media", "chart"]);
  let s = md;
  s = s.replace(/```([^\n`]*)\n?([\s\S]*?)(?:```|$)/g, (_m, lang, body) =>
    isSvgCode(body, lang) || DROP.has((lang || "").toLowerCase()) ? "\n" : "\n" + body + "\n"
  );
  s = s.replace(/`([^`]+)`/g, "$1");
  s = s.replace(/!\[([^\]]*)\]\([^)]*\)/g, "$1");
  s = s.replace(/\[([^\]]+)\]\([^)]*\)/g, "$1");
  s = s.replace(/<[^>]*>/g, " ");
  s = s.replace(/^#{1,6}\s+/gm, "");
  s = s.replace(/(\*\*|__|~~)/g, "");
  s = s.replace(/\*([^*\n]+)\*/g, "$1");
  s = s.replace(/^\s*[-*+]\s+/gm, "");
  s = s.replace(/^\s*>\s?/gm, "");
  s = s.replace(/\s*\|\s*/g, " ");
  s = s.replace(/^[\s|:-]+$/gm, " "); // table separator / hr lines
  return s.replace(/[ \t]+/g, " ").replace(/\n{2,}/g, "\n").trim();
}

// Chrome gives up on very long utterances, so read sentence by sentence.
function sentenceChunks(text) {
  const chunks = [];
  let cur = "";
  for (const part of text.split(/(?<=[.!?])\s+|\n+/)) {
    if ((cur + " " + part).trim().length > 200 && cur) {
      chunks.push(cur.trim());
      cur = part;
    } else {
      cur = cur ? cur + " " + part : part;
    }
  }
  if (cur.trim()) chunks.push(cur.trim());
  return chunks;
}

// Browser quirks handled here:
// - utterances queued immediately after cancel() get swallowed, so queue
//   them on a later tick;
// - some browsers load voices lazily, and desktop Linux may have none at
//   all: wait for voiceschanged, then report instead of failing silently.
function speakBrowser(chunks, done, alive, onStart) {
  const synth = window.speechSynthesis;
  if (synth.speaking || synth.pending) synth.cancel();
  const queue = () => {
    if (!alive()) return;
    if (synth.getVoices().length) {
      chunks.forEach((c, i) => {
        const u = new SpeechSynthesisUtterance(c);
        u.onstart = () => {
          if (alive()) onStart(c);
        };
        if (i === chunks.length - 1) {
          u.onend = done;
          u.onerror = done;
        }
        synth.speak(u);
      });
      return;
    }
    let settled = false;
    const onVoices = () => {
      settled = true;
      synth.removeEventListener("voiceschanged", onVoices);
      queue();
    };
    synth.addEventListener("voiceschanged", onVoices);
    setTimeout(() => {
      if (settled) return;
      synth.removeEventListener("voiceschanged", onVoices);
      if (synth.getVoices().length) queue();
      else {
        showNotice("Read aloud: this browser has no speech voice installed.");
        done();
      }
    }, 1500);
  };
  setTimeout(queue, 50);
}

// One kokoro round trip per paragraph: smaller requests synthesize (and
// start playing) sooner, and a stop takes effect between paragraphs.
async function ttsParagraph(text) {
  const headers = { "Content-Type": "application/json" };
  if (settings.ttsKey) headers["X-Web-Tts-Key"] = settings.ttsKey;
  const body = { text };
  const voice = (settings.ttsVoice || "").trim();
  if (voice) body.voice = voice; // the server falls back to af_heart when empty
  const res = await fetch("/api/tts", {
    method: "POST",
    headers,
    body: JSON.stringify(body),
  });
  if (!res.ok) {
    const data = await res.json().catch(() => ({}));
    throw new Error((data.error && data.error.message) || "HTTP " + res.status);
  }
  return res.blob();
}

function splitParagraphs(text) {
  const out = [];
  for (const p of text.split(/\n+/)) {
    const t = p.trim();
    if (!t) continue;
    if (t.length <= 600) {
      out.push(t);
      continue;
    }
    // very long paragraph: keep chunks at sentence boundaries
    let cur = "";
    for (const part of t.split(/(?<=[.!?])\s+/)) {
      if ((cur + " " + part).trim().length > 600 && cur) {
        out.push(cur.trim());
        cur = part;
      } else {
        cur = cur ? cur + " " + part : part;
      }
    }
    if (cur.trim()) out.push(cur.trim());
  }
  return out;
}

// Synthesizes and plays the paragraphs one after another. paras comes from
// splitParagraphs; ctl is the speakCtl entry for this message and gets the
// current paragraph for highlighting. The chain ends as soon as ctl is
// replaced or stopped.
async function speakKokoro(paras, ctl) {
  let audio = null;
  ctl.stop = () => {
    if (audio) audio.pause();
  };
  const fail = (err) => {
    if (speakCtl !== ctl) return;
    speakCtl = null;
    updateSpeakButtons();
    applySpeakHighlight();
    showNotice("Read aloud failed: " + (err.message || err));
  };
  const playNext = async (i) => {
    if (speakCtl !== ctl) return;
    if (i >= paras.length) {
      speakCtl = null;
      updateSpeakButtons();
      applySpeakHighlight();
      return;
    }
    ctl.chunk = paras[i];
    applySpeakHighlight();
    let blob;
    try {
      blob = await ttsParagraph(paras[i]);
    } catch (err) {
      fail(err);
      return;
    }
    if (speakCtl !== ctl) return;
    audio = new Audio(URL.createObjectURL(blob));
    audio.onended = () => {
      URL.revokeObjectURL(audio.src);
      playNext(i + 1);
    };
    await audio.play().catch(() => {});
  };
  await playNext(0);
}

function updateSpeakButtons() {
  document.querySelectorAll(".msg-speak").forEach((b) => {
    const on = !!(speakCtl && Number(b.dataset.idx) === speakCtl.idx);
    b.textContent = on ? "stop" : "speak";
    b.classList.toggle("speaking", on);
  });
}

function stopSpeaking() {
  speakToken++;
  if (!speakCtl) return;
  const ctl = speakCtl;
  speakCtl = null;
  ctl.stop();
  updateSpeakButtons();
  applySpeakHighlight();
}

// Chunks are plain text; the highlight finds the rendered block whose text
// starts with the current chunk and marks it. Shorter prefixes are tried
// when the rendered text does not match (markup artifacts, table cells).
function findSpeakBlock(content, chunk) {
  const blocks = content.querySelectorAll("p, ul, ol, pre, h1, h2, h3, h4, h5, h6, blockquote, table");
  const norm = (s) => s.replace(/\s+/g, " ").trim();
  for (const n of [60, 30, 15]) {
    const target = norm(chunk).slice(0, n);
    if (!target) continue;
    for (const el of blocks) {
      if (norm(el.textContent).includes(target)) return el;
    }
  }
  return null;
}

function applySpeakHighlight() {
  document.querySelectorAll(".content .speaking-block").forEach((el) => el.classList.remove("speaking-block"));
  if (!speakCtl || !speakCtl.chunk) return;
  const art = $("#chat").querySelector('article[data-idx="' + speakCtl.idx + '"]');
  const content = art && art.querySelector(".content");
  if (!content) return;
  const el = findSpeakBlock(content, speakCtl.chunk);
  if (!el) return;
  el.classList.add("speaking-block");
  const chat = $("#chat");
  const er = el.getBoundingClientRect();
  const cr = chat.getBoundingClientRect();
  if (er.top < cr.top || er.bottom > cr.bottom) {
    el.scrollIntoView({ block: "nearest", behavior: "smooth" });
  }
}

async function speakAt(idx) {
  stopSpeaking();
  const token = ++speakToken;
  const convo = currentConvo();
  const msg = convo && convo.messages[idx];
  if (!msg || msg.role !== "assistant") return;
  let text = speakableFor(msg);
  if (!text) {
    showNotice("Nothing to read aloud.");
    return;
  }
  msgUid(msg); // messages persisted before uids existed get one now
  // second run of the answer through the LLM for a spoken version; while it
  // runs the button acts as stop and the original text is the fallback
  if (!narratedCache.has(msg.uid)) {
    const ctl = { idx, chunk: "", stop: () => {} };
    speakCtl = ctl;
    updateSpeakButtons();
    const n = await narrateText(text, token).catch(() => null);
    if (token !== speakToken) return; // stopped or re-spoken meanwhile
    if (n) {
      narratedCache.set(msg.uid, n);
      persist();
      text = n;
    }
  }
  if (settings.ttsEngine === "kokoro") {
    const paras = splitParagraphs(text);
    const ctl = { idx, chunk: paras[0] || "", stop: () => {} };
    speakCtl = ctl;
    updateSpeakButtons();
    applySpeakHighlight();
    try {
      await speakKokoro(paras, ctl);
    } catch (err) {
      if (speakCtl === ctl) {
        speakCtl = null;
        updateSpeakButtons();
        applySpeakHighlight();
        showNotice("Read aloud failed: " + (err.message || err));
      }
    }
  } else {
    const chunks = sentenceChunks(text);
    const ctl = { idx, chunk: chunks[0] || "", stop: () => window.speechSynthesis.cancel() };
    speakCtl = ctl;
    speakBrowser(chunks, () => {
      if (speakCtl === ctl) speakCtl = null;
      updateSpeakButtons();
      applySpeakHighlight();
    }, () => token === speakToken && speakCtl === ctl, (c) => {
      ctl.chunk = c;
      applySpeakHighlight();
    });
    updateSpeakButtons();
    applySpeakHighlight();
  }
}

const keyDialog = $("#key-dialog");
const settingsDialog = $("#settings-dialog");

function saveSettings() {
  store.set("webai.settings", settings);
}

function persist() {
  store.set("webai.convos", convos);
  store.set("webai.currentId", currentId);
  store.set(
    "webai.narrated",
    Object.fromEntries([...narratedCache].map(([k, v]) => [k, { v: NARRATION_VERSION, text: v }])),
  );
}

function currentConvo() {
  return convos.find((c) => c.id === currentId) || null;
}

function touchConvo(convo) {
  convo.updatedAt = Date.now();
  convos = [convo].concat(convos.filter((c) => c !== convo));
}

function ensureConvo() {
  let convo = currentConvo();
  if (convo) return convo;
  convo = { id: uid(), title: "", messages: [], updatedAt: Date.now(), sessionId: uid() };
  convos.unshift(convo);
  currentId = convo.id;
  renderSidebar();
  return convo;
}

// syncDeepFromConvo restores the deep-research toggle for the open
// conversation; no open conversation (new chat) means off.
function syncDeepFromConvo() {
  const c = currentConvo();
  deepResearch = c ? c.deepResearch === true : false;
  syncDeepBtn();
}

function engineHeaders() {
  const h = {};
  if (settings.engineUrl) h["X-Engine-Url"] = settings.engineUrl;
  if (settings.apiKey) h["X-Engine-Key"] = settings.apiKey;
  if (settings.mementoKey) h["X-Memento-Key"] = settings.mementoKey;
  if (settings.webTools !== false && hasSearch) h["X-Web-Tools"] = "1";
  const c = currentConvo();
  if (c && !c.sessionId) c.sessionId = uid(); // migrate older conversations
  h["X-Session-Id"] = (c && c.sessionId) || sessionId;
  return h;
}

// ----------------------------------------------------------- attachments

const MAX_IMG_DIM = 1280;
const MAX_DATA_FILE = 10 * 1024 * 1024; // same cap the server enforces
// DATA_FILE_ACCEPT is the picker's accept list with the code-interpreter
// formats; without pybox the picker falls back to images only.
const DATA_FILE_ACCEPT = "image/*,.csv,.tsv,.xlsx,.xls,.json,.jsonl,.parquet,.pdf,.txt,.md";
let attachments = []; // image data URLs pending for the next message
let dataFiles = []; // { name, mime, dataUrl, size } pending for the next message

// Downscale large images so conversations stay inside the localStorage
// quota; small files are kept as-is to preserve crispness.
function fileToDataUrl(file) {
  return new Promise((resolve, reject) => {
    const fr = new FileReader();
    fr.onload = () => resolve(fr.result);
    fr.onerror = () => reject(fr.error);
    fr.readAsDataURL(file);
  }).then(rasterizeSvg).then((dataUrl) => {
    return new Promise((resolve) => {
      const keep = file.size <= 300 * 1024;
      const img = new Image();
      img.onload = () => {
        if (keep && img.width <= MAX_IMG_DIM && img.height <= MAX_IMG_DIM) {
          resolve(dataUrl);
          return;
        }
        const scale = Math.min(1, MAX_IMG_DIM / Math.max(img.width, img.height));
        const canvas = document.createElement("canvas");
        canvas.width = Math.round(img.width * scale);
        canvas.height = Math.round(img.height * scale);
        const ctx = canvas.getContext("2d");
        ctx.fillStyle = "#ffffff";
        ctx.fillRect(0, 0, canvas.width, canvas.height);
        ctx.drawImage(img, 0, 0, canvas.width, canvas.height);
        try {
          resolve(canvas.toDataURL("image/jpeg", 0.85));
        } catch {
          resolve(dataUrl);
        }
      };
      img.onerror = () => resolve(dataUrl);
      img.src = dataUrl;
    });
  });
}

// Engines only decode raster images, so inline SVGs (which the browser
// renders fine in the chat) are drawn to a canvas and sent as PNG instead.
function rasterizeSvg(dataUrl) {
  if (!/^data:image\/svg\+xml/.test(dataUrl || "")) return Promise.resolve(dataUrl);
  return new Promise((resolve) => {
    const img = new Image();
    img.onload = () => {
      const w = img.naturalWidth || 1024;
      const h = img.naturalHeight || 1024;
      const scale = Math.min(1, MAX_IMG_DIM / Math.max(w, h));
      const canvas = document.createElement("canvas");
      canvas.width = Math.max(1, Math.round(w * scale));
      canvas.height = Math.max(1, Math.round(h * scale));
      const ctx = canvas.getContext("2d");
      ctx.drawImage(img, 0, 0, canvas.width, canvas.height);
      try {
        resolve(canvas.toDataURL("image/png"));
      } catch {
        resolve(dataUrl);
      }
    };
    img.onerror = () => resolve(dataUrl);
    img.src = dataUrl;
  });
}

async function addFiles(fileList) {
  for (const file of fileList) {
    try {
      if (file.type.startsWith("image/")) {
        attachments.push(await fileToDataUrl(file));
        continue;
      }
      if (hasPybox && isDataFile(file) && file.size <= MAX_DATA_FILE) {
        const dataUrl = await fileToDataUrl(file);
        dataFiles.push({ name: file.name, mime: file.type || "application/octet-stream", dataUrl, size: file.size });
      }
    } catch {
      // unreadable file; skip it
    }
  }
  renderAttachments();
}

// isDataFile reports whether the extension is one the code interpreter can
// process (CSV, Excel, JSON, Parquet, PDF, text).
function isDataFile(file) {
  const m = /\.([a-z0-9]+)$/i.exec(file.name || "");
  if (!m) return false;
  return [
    "csv", "tsv", "xlsx", "xls", "json", "jsonl", "parquet",
    "pdf", "txt", "md",
  ].includes(m[1].toLowerCase());
}

function fmtSize(n) {
  if (n >= 1024 * 1024) return (n / (1024 * 1024)).toFixed(1) + " MB";
  if (n >= 1024) return Math.round(n / 1024) + " KB";
  return n + " B";
}

function renderAttachments() {
  const strip = $("#attachments");
  strip.innerHTML = "";
  attachments.forEach((url, i) => {
    const chip = document.createElement("span");
    chip.className = "attach";
    const img = document.createElement("img");
    img.src = url;
    img.alt = "attachment " + (i + 1);
    const rm = document.createElement("button");
    rm.type = "button";
    rm.className = "rm";
    rm.title = "Remove";
    rm.textContent = "x";
    rm.addEventListener("click", () => {
      attachments.splice(i, 1);
      renderAttachments();
    });
    chip.append(img, rm);
    strip.appendChild(chip);
  });
  dataFiles.forEach((f, i) => {
    const chip = document.createElement("span");
    chip.className = "attach file-chip";
    chip.title = f.name;
    const label = document.createElement("span");
    label.className = "file-chip-label";
    label.textContent = f.name;
    const meta = document.createElement("span");
    meta.className = "file-chip-size";
    meta.textContent = fmtSize(f.size);
    const rm = document.createElement("button");
    rm.type = "button";
    rm.className = "rm";
    rm.title = "Remove";
    rm.textContent = "x";
    rm.addEventListener("click", () => {
      dataFiles.splice(i, 1);
      renderAttachments();
    });
    chip.append(label, meta, rm);
    strip.appendChild(chip);
  });
  strip.hidden = attachments.length === 0 && dataFiles.length === 0;
}

// -------------------------------------------------------- speech to text

// Dictation: the mic button records and shows a live wave in the input
// card (OpenWebUI style). Two engines:
// - browser: the Web Speech API transcribes live (interim results shown in
//   the strip) and stops by itself on silence;
// - wyoming: the recording is buffered, then sent to the server's
//   /api/stt endpoint (Wyoming protocol TCP) for transcription. Stops on
//   trailing silence or after a hard cap.
// The audio is buffered for both engines: when the browser engine ends
// without text (the speech service gives up early, no-speech errors, ...),
// the recording is transcribed by the wyoming server instead. In both
// cases the transcript is appended to the input, ready to edit.

const SpeechRec = window.SpeechRecognition || window.webkitSpeechRecognition || null;
const MIC_ICON =
  '<svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 2a3 3 0 0 0-3 3v7a3 3 0 0 0 6 0V5a3 3 0 0 0-3-3Z"/><path d="M19 10v2a7 7 0 0 1-14 0v-2"/><line x1="12" x2="12" y1="19" y2="22"/></svg>';
const MIC_STOP_ICON =
  '<svg width="14" height="14" viewBox="0 0 24 24" fill="currentColor"><rect x="6" y="6" width="12" height="12" rx="2"/></svg>';

const WAVE_BARS = 48;
const WAVE_SPEECH_RMS = 0.04; // level above which we count as "speech"
const WAVE_SILENCE_MS = 5000; // auto-stop after this much trailing silence (wyoming)
const WAVE_IDLE_MS = 8000; // stop when nothing was ever heard (dead mic)
const WAVE_MAX_MS = 120000; // hard cap on one recording

let stt = null; // active dictation state, null when idle

// The server's default wyoming URL, reported by /api/config.
let serverSttUrl = "";

// The effective wyoming URL: the per-browser override, else the server
// default. Empty when neither is set.
function sttWyomingUrl() {
  return (settings.sttUrl || serverSttUrl).trim();
}

// Wyoming only when selected and actually reachable; otherwise the browser
// engine (and plain wyoming as the last resort).
function sttEngineName() {
  if (settings.sttEngine === "wyoming" && sttWyomingUrl()) return "wyoming";
  return SpeechRec ? "browser" : "wyoming";
}

// Dictation is only possible with a usable engine: the browser's Web
// Speech API, or a wyoming server (browser URL or the server default).
// With neither, the mic is hidden.
function sttAvailable() {
  return !!SpeechRec || !!sttWyomingUrl();
}

function updateMicState() {
  $("#mic").hidden = !sttAvailable();
}

async function startStt() {
  let stream;
  try {
    stream = await navigator.mediaDevices.getUserMedia({ audio: true });
  } catch (err) {
    showNotice("Microphone unavailable: " + (err.message || err));
    return;
  }
  const AC = window.AudioContext || window.webkitAudioContext;
  const ctx = new AC();
  const analyser = ctx.createAnalyser();
  analyser.fftSize = 512;
  ctx.createMediaStreamSource(stream).connect(analyser);

  stt = {
    engine: sttEngineName(),
    stream,
    ctx,
    analyser,
    levels: new Array(WAVE_BARS).fill(0),
    buf: new Uint8Array(analyser.fftSize),
    recorder: null,
    recognition: null,
    finalText: "",
    interimText: "",
    maxRms: 0,
    startedAt: performance.now(),
    lastSpoke: 0,
    spoken: false,
    raf: 0,
  };

  $("#rec-strip").hidden = false;
  $("#input").hidden = true;
  $("#rec-text").textContent = "";
  $("#rec-hint").textContent = "listening\u2026 click the mic to stop";
  $("#mic").classList.add("recording");
  $("#mic").innerHTML = MIC_STOP_ICON;
  $("#mic").title = "Stop dictation";

  // Buffer the audio for every engine: wyoming needs it anyway, and the
  // browser engine falls back to it when Web Speech returns nothing.
  stt.recorder = recordPcm(stream);

  if (stt.engine === "browser") startRecognition(stt);

  stt.raf = requestAnimationFrame(drawSttWave);
}

// Starts Web Speech recognition. Recognition ending is only acted on when
// it produced text (silence after real speech): Chrome also ends it early
// with no-speech/network errors, and those are not fatal — the wave's
// auto-stop rules keep the recording alive and the wyoming server
// transcribes the buffered audio when there is no transcript.
function startRecognition(s) {
  const rec = new SpeechRec();
  rec.continuous = true;
  rec.interimResults = true;
  rec.lang = navigator.language || "en-US";
  rec.onresult = (e) => {
    if (!stt || stt.recognition !== rec) return;
    let interim = "";
    for (let i = e.resultIndex; i < e.results.length; i++) {
      const r = e.results[i];
      if (r.isFinal) stt.finalText += r[0].transcript;
      else interim += r[0].transcript;
    }
    stt.interimText = interim;
    $("#rec-text").textContent = (stt.finalText + " " + interim).trim();
  };
  rec.onerror = (e) => {
    if (e.error === "not-allowed" || e.error === "service-not-allowed") {
      showNotice("Speech recognition blocked: " + e.error);
    }
  };
  rec.onend = () => {
    if (!stt || stt.recognition !== rec) return;
    stt.recognition = null;
    const text = (stt.finalText + " " + stt.interimText).trim();
    if (text) finishStt();
  };
  s.recognition = rec;
  try {
    rec.start();
  } catch {
    // already running; ignore
  }
}

// Draws the rolling wave and applies the auto-stop rules: trailing
// silence (both engines, the browser one more leniently since the speech
// service normally ends recognition itself), a dead-mic idle stop and the
// hard cap.
function drawSttWave() {
  if (!stt) return;
  const a = stt.analyser;
  a.getByteTimeDomainData(stt.buf);
  let sum = 0;
  for (let i = 0; i < stt.buf.length; i++) {
    const v = (stt.buf[i] - 128) / 128;
    sum += v * v;
  }
  const rms = Math.sqrt(sum / stt.buf.length);
  stt.levels.push(rms);
  stt.levels.shift();
  if (rms > stt.maxRms) stt.maxRms = rms;

  const now = performance.now();
  if (rms > WAVE_SPEECH_RMS) {
    stt.spoken = true;
    stt.lastSpoke = now;
  }
  const quiet = now - (stt.spoken ? stt.lastSpoke : stt.startedAt);
  if (stt.engine === "wyoming") {
    if (stt.spoken && quiet > WAVE_SILENCE_MS) {
      finishStt();
      return;
    }
  } else {
    // browser engine: when the speech service stays silent (broken or
    // missing service) the level-based rules still stop the recording;
    // a mic that never picks up sound stops early via the idle rule.
    if (stt.spoken && quiet > WAVE_SILENCE_MS * 1.5) {
      finishStt();
      return;
    }
    if (!stt.spoken && now - stt.startedAt > WAVE_IDLE_MS) {
      finishStt();
      return;
    }
  }
  if (now - stt.startedAt > WAVE_MAX_MS) {
    finishStt();
    return;
  }

  const canvas = $("#rec-wave");
  const dpr = window.devicePixelRatio || 1;
  const w = Math.max(1, Math.round(canvas.clientWidth * dpr));
  const h = Math.max(1, Math.round(canvas.clientHeight * dpr));
  if (canvas.width !== w || canvas.height !== h) {
    canvas.width = w;
    canvas.height = h;
  }
  const g = canvas.getContext("2d");
  g.clearRect(0, 0, w, h);
  g.fillStyle = getComputedStyle(document.documentElement).getPropertyValue("--accent").trim() || "#6f8ff5";
  const barW = w / WAVE_BARS;
  for (let i = 0; i < WAVE_BARS; i++) {
    const lvl = Math.max(0.05, Math.min(1, stt.levels[i] * 3.5));
    const bh = lvl * h;
    g.fillRect(i * barW + barW * 0.25, (h - bh) / 2, barW * 0.5, bh);
  }
  stt.raf = requestAnimationFrame(drawSttWave);
}

function closeAudioCtx(ctx) {
  if (ctx && ctx.close) ctx.close().catch(() => {});
}

function hideRecStrip() {
  $("#rec-strip").hidden = true;
  $("#input").hidden = false;
  autoGrow();
}

async function finishStt() {
  if (!stt) return;
  const s = stt;
  stt = null;
  if (s.raf) cancelAnimationFrame(s.raf);
  s.stream.getTracks().forEach((t) => t.stop());
  $("#mic").classList.remove("recording");
  $("#mic").innerHTML = MIC_ICON;
  $("#mic").title = "Dictate";

  if (s.engine === "browser") {
    if (s.recognition) {
      try {
        s.recognition.stop();
      } catch {
        // already stopped
      }
    }
    const text = (s.finalText + " " + s.interimText).trim();
    if (text) {
      closeAudioCtx(s.ctx);
      hideRecStrip();
      appendTranscript(text);
      return;
    }
    // the speech service produced nothing: keep the strip up and fall
    // back to the wyoming server below, unless the mic never picked up
    // sound at all (then there is nothing to transcribe)
    if (s.maxRms < WAVE_SPEECH_RMS) {
      closeAudioCtx(s.ctx);
      hideRecStrip();
      showNotice("No speech recognized.");
      return;
    }
  }

  // browser engine without a transcript: a server round trip is only
  // worth it when a wyoming URL exists; otherwise nothing was spoken
  if (!sttWyomingUrl()) {
    closeAudioCtx(s.ctx);
    hideRecStrip();
    showNotice("No speech recognized.");
    return;
  }

  // wyoming engine, or the browser engine without a transcript: stop the
  // recorder, get 16 kHz mono PCM and transcribe server-side
  s.recorder.stop();
  // give the recorder a moment to flush (the worklet path delivers on
  // message, the MediaRecorder path resolves in result())
  await new Promise((r) => setTimeout(r, 250));
  closeAudioCtx(s.ctx);
  $("#rec-text").textContent = "";
  $("#rec-hint").textContent = "transcribing\u2026";
  try {
    let wav;
    const pcm = await s.recorder.result();
    if (pcm) {
      wav = pcm16ToWav(pcm);
    } else {
      // last resort: decode whatever MediaRecorder captured
      const blob = s.recorder.blob();
      if (!blob) throw new Error("no audio recorded");
      wav = encodeWav(await decodeTo16k(blob));
    }
    const text = await postStt(wav);
    hideRecStrip();
    if (text) appendTranscript(text);
    else showNotice("No speech recognized.");
  } catch (err) {
    hideRecStrip();
    showNotice("Transcription failed: " + (err.message || err));
  }
}

// Records one engine's audio as 16 kHz mono PCM16 chunks. MediaRecorder's
// compressed blob is decoded afterwards; on browsers where that fails
// (Safari cannot decode its own WebM/Opus recording) an AudioWorklet taps
// the stream directly instead.
function recordPcm(stream) {
  const AC = window.AudioContext || window.webkitAudioContext;
  const ctx = new AC({ sampleRate: 16000 });
  const source = ctx.createMediaStreamSource(stream);
  const chunks = [];

  // fallback path: MediaRecorder + decodeAudioData on stop
  let rec = null;
  const recChunks = [];
  try {
    rec = new MediaRecorder(stream);
    rec.ondataavailable = (e) => {
      if (e.data && e.data.size) recChunks.push(e.data);
    };
    rec.start();
  } catch {
    rec = null;
  }

  const api = {
    ctx,
    chunks,
    stop: () => {
      if (rec && rec.state !== "inactive") {
        try {
          rec.stop();
        } catch {
          // already stopped
        }
      }
    },
    // Resolves the recorded audio as 16 kHz mono PCM16, or null when
    // neither capture path produced anything.
    result: () => {
      if (chunks.length) {
        const total = chunks.reduce((n, c) => n + c.length, 0);
        const out = new Uint8Array(total);
        let off = 0;
        for (const c of chunks) {
          out.set(c, off);
          off += c.length;
        }
        return out;
      }
      return null;
    },
    // The compressed MediaRecorder blob, for the decodeAudioData fallback.
    blob: () => (recChunks.length ? new Blob(recChunks, { type: (rec && rec.mimeType) || "audio/webm" }) : null),
  };

  // preferred path: raw PCM straight from the stream
  if (ctx.audioWorklet && ctx.audioWorklet.addModule) {
    ctx.audioWorklet
      .addModule(URL.createObjectURL(new Blob([PCM_WORKLET_SRC], { type: "text/javascript" })))
      .then(() => {
        const node = new AudioWorkletNode(ctx, "pcm-collector");
        node.port.onmessage = (e) => chunks.push(new Uint8Array(e.data));
        source.connect(node);
      })
      .catch(() => {
        // worklet failed; the MediaRecorder fallback still works
      });
  }

  return api;
}

// Decodes a compressed blob and resamples it to 16 kHz mono float samples.
async function decodeTo16k(blob) {
  const ab = await blob.arrayBuffer();
  const AC = window.AudioContext || window.webkitAudioContext;
  const ctx = new AC();
  let audio;
  try {
    audio = await ctx.decodeAudioData(ab);
  } finally {
    closeAudioCtx(ctx);
  }
  return resampleTo16k(audio);
}

// Renders any AudioBuffer through a 16 kHz mono OfflineAudioContext and
// returns its float samples.
async function resampleTo16k(audio) {
  const frames = Math.max(1, Math.ceil(audio.duration * 16000));
  const oc = new OfflineAudioContext(1, frames, 16000);
  const src = oc.createBufferSource();
  src.buffer = audio;
  src.connect(oc.destination);
  src.start();
  const rendered = await oc.startRendering();
  return rendered.getChannelData(0);
}

function encodeWav(samples) {
  const buf = new ArrayBuffer(44 + samples.length * 2);
  const v = new DataView(buf);
  const str = (off, s) => {
    for (let i = 0; i < s.length; i++) v.setUint8(off + i, s.charCodeAt(i));
  };
  str(0, "RIFF");
  v.setUint32(4, 36 + samples.length * 2, true);
  str(8, "WAVE");
  str(12, "fmt ");
  v.setUint32(16, 16, true);
  v.setUint16(20, 1, true); // PCM
  v.setUint16(22, 1, true); // mono
  v.setUint32(24, 16000, true);
  v.setUint32(28, 32000, true);
  v.setUint16(32, 2, true);
  v.setUint16(34, 16, true);
  str(36, "data");
  v.setUint32(40, samples.length * 2, true);
  for (let i = 0; i < samples.length; i++) {
    const s = Math.max(-1, Math.min(1, samples[i]));
    v.setInt16(44 + i * 2, Math.round(s * 32767), true);
  }
  return buf;
}

// Encodes float samples (-1..1) as a 16 kHz mono PCM16 WAV buffer.
function pcm16ToWav(pcm) {
  const n = Math.floor(pcm.length / 2);
  const samples = new Float32Array(n);
  const v = new DataView(pcm.buffer, pcm.byteOffset, pcm.length);
  for (let i = 0; i < n; i++) samples[i] = v.getInt16(i * 2, true) / 32768;
  return encodeWav(samples);
}

// AudioWorklet source: collects the mic stream as 16-bit PCM. The context
// runs at 16 kHz, so no resampling is needed here.
const PCM_WORKLET_SRC = `
class PcmCollector extends AudioWorkletProcessor {
  process(inputs) {
    const input = inputs[0];
    if (!input || !input.length) return true;
    const ch = input[0];
    const out = new Int16Array(ch.length);
    for (let i = 0; i < ch.length; i++) {
      const s = Math.max(-1, Math.min(1, ch[i]));
      out[i] = s < 0 ? s * 32768 : s * 32767;
    }
    this.port.postMessage(out.buffer, [out.buffer]);
    return true;
  }
}
registerProcessor("pcm-collector", PcmCollector);
`;

async function postStt(wav) {
  const headers = { "Content-Type": "audio/wav" };
  if (settings.sttUrl) headers["X-Web-Stt-Url"] = settings.sttUrl;
  const res = await fetch("/api/stt", { method: "POST", headers, body: wav });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error((data.error && data.error.message) || "HTTP " + res.status);
  return (data.text || "").trim();
}

// The transcript lands in the input box: edit it freely, then send.
function appendTranscript(text) {
  const el = $("#input");
  el.value = el.value.trim() ? el.value.trim() + " " + text : text;
  autoGrow();
  el.focus();
}

$("#mic").addEventListener("click", () => {
  if (!stt) startStt();
  else finishStt();
});

// -------------------------------------------------------------- markdown

function esc(s) {
  return s
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;");
}

function inlineMd(s) {
  return s
    .replace(/`([^`]+)`/g, (_, c) => "<code>" + c + "</code>")
    .replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>")
    .replace(/__([^_]+)__/g, "<strong>$1</strong>")
    .replace(/(^|[\s(])\*([^*\n]+)\*(?=[\s).,!?:;]|$)/g, "$1<em>$2</em>")
    .replace(/~~([^~]+)~~/g, "<del>$1</del>")
    .replace(/\[([^\]]+)\]\(([^)\s]+)\)/g, (_, t, u) => '<a href="' + u + '" target="_blank" rel="noopener">' + t + "</a>");
}

function splitRow(line) {
  return line
    .trim()
    .replace(/^\|/, "")
    .replace(/\|$/, "")
    .split("|")
    .map((c) => c.trim());
}

function highlightCode(code, lang) {
  if (typeof hljs === "undefined") return esc(code);
  const name = (lang || "").split(/\s+/)[0];
  try {
    if (name && hljs.getLanguage(name)) {
      return hljs.highlight(code, { language: name }).value;
    }
    return hljs.highlightAuto(code).value;
  } catch {
    return esc(code);
  }
}

// SVG code blocks render a live preview; this set remembers which ones the
// user collapsed, across re-renders.
const closedPreviews = new Set();

function isSvgCode(code, lang) {
  if ((lang || "").toLowerCase() === "svg") return true;
  const t = code.trim();
  return t.startsWith("<svg") && t.endsWith("</svg>");
}

// The SVG comes from the model; drop scripts and inline event handlers.
// viewBox-only SVGs (no width/height) get an intrinsic size, or browsers
// collapse them to the 300px replaced-element default.
function sanitizeSvg(s) {
  return s
    .replace(/<svg\b([^>]*)>/i, (m, attrs) => {
      if (/\swidth\s*=/.test(attrs) || /\sheight\s*=/.test(attrs)) return m;
      const vb = attrs.match(/viewBox\s*=\s*["']([^"']+)["']/i);
      if (!vb) return m;
      const parts = vb[1].trim().split(/[\s,]+/).map(Number);
      if (parts.length !== 4 || !parts[2] || !parts[3]) return m;
      return '<svg' + attrs + ' width="' + parts[2] + '" height="' + parts[3] + '">';
    })
    .replace(/<script[\s\S]*?<\/script>/gi, "")
    .replace(/\son\w+\s*=\s*"[^"]*"/gi, "")
    .replace(/\son\w+\s*=\s*'[^']*'/gi, "");
}

function codeBlock(b) {
  const spec = stockSpec(b);
  if (spec) {
    // a stock-chart fence renders the interactive widget instead of code
    return (
      '<div class="stock-embed" data-ticker="' + esc(spec.ticker) +
      '" data-range="' + esc(spec.range) +
      '" data-kind="' + esc(spec.kind) + '"></div>'
    );
  }
  const wspec = weatherSpec(b);
  if (wspec) {
    // a weather fence renders the interactive forecast widget instead of code
    return '<div class="weather-embed" data-place="' + esc(wspec.place) + '"></div>';
  }
  const pspec = productSpec(b);
  if (pspec) {
    // a product fence renders the interactive product search widget
    return '<div class="product-embed" data-query="' + esc(pspec.query) + '"></div>';
  }
  if ((b.lang || "").toLowerCase() === "mermaid") {
    // mermaid diagrams render in place; mountMermaid swaps the source text
    // for the SVG and keeps the source as a fallback when it fails
    return '<div class="mermaid-embed" data-code="' + esc(b.code) + '">' + esc(b.code) + "</div>";
  }
  const cspec = checklistSpec(b);
  if (cspec) {
    return '<div class="checklist-embed" data-items="' + esc(cspec.items.join("\n")) + '"></div>';
  }
  const kspec = clockSpec(b);
  if (kspec) {
    return '<div class="clock-embed" data-places="' + esc(kspec.places) + '"></div>';
  }
  const rsp = recipeSpec(b);
  if (rsp) {
    return '<div class="recipe-embed" data-query="' + esc(rsp.query) + '"></div>';
  }
  const wspec2 = wikiSpec(b);
  if (wspec2) {
    return '<div class="wiki-embed" data-query="' + esc(wspec2.query) + '"></div>';
  }
  const mspec = mediaSpec(b);
  if (mspec) {
    return '<div class="media-embed" data-query="' + esc(mspec.query) + '"></div>';
  }
  if ((b.lang || "").toLowerCase() === "chart") {
    // a chart fence renders the canvas chart widget; unparseable JSON keeps
    // the plain code view below
    if (chartSpec(b)) {
      return '<div class="chart-embed" data-code="' + esc(b.code) + '"></div>';
    }
  }
  const svg = isSvgCode(b.code, b.lang);
  const open = svg && !closedPreviews.has(b.code);
  let html =
    '<div class="codeblock' + (open ? " show-svg" : "") + '"><div class="codebar"><span>' +
    (b.lang ? esc(b.lang) : "code") +
    '</span><span class="bar-btns"><button type="button" class="copy" data-code="' +
    esc(b.code) +
    '">copy</button>';
  if (svg) {
    html +=
      '<button type="button" class="preview" data-code="' +
      esc(b.code) +
      '">' +
      (open ? "code" : "preview") +
      "</button>" +
      '<button type="button" class="expand" data-code="' +
      esc(b.code) +
      '">expand</button>';
  }
  html +=
    '</span></div><pre><code>' +
    highlightCode(b.code, b.lang) +
    "</code></pre>";
  if (svg) {
    html +=
      '<div class="svg-preview" data-code="' +
      esc(b.code) +
      '">' +
      sanitizeSvg(b.code) +
      "</div>";
  }
  return html + "</div>";
}

function renderMath(spec) {
  if (typeof katex === "undefined") return "<code>" + esc(spec.tex) + "</code>";
  try {
    return katex.renderToString(spec.tex, { displayMode: spec.display, throwOnError: false });
  } catch {
    return "<code>" + esc(spec.tex) + "</code>";
  }
}

function renderMarkdown(src) {
  const blocks = [];
  // Tolerate harness models that write the widget fences without the
  // backticks: a bare info line ("product") followed by a single query line
  // becomes a proper fence before the real extraction runs.
  src = src.replace(
    /(^|\n)(stock-chart|weather|product|clock|recipe|wiki|media)\n([^\n]{1,80})\n/g,
    (_m, pre, lang, line) => pre + "```" + lang + "\n" + line + "\n```\n",
  );
  src = src.replace(/```([^\n`]*)\n?([\s\S]*?)(?:\n?```|$)/g, (_, lang, code) => {
    blocks.push({ lang: lang.trim(), code: code.replace(/\n$/, "") });
    return "\u0000B" + (blocks.length - 1) + "\u0000";
  });
  // Math segments come out before escaping and are rendered with KaTeX at
  // the end: $$…$$ and \[…\] are display math, \(…\) and $…$ inline.
  const math = [];
  const mathPh = (tex, display) => {
    math.push({ tex, display });
    return "\u0000M" + (math.length - 1) + "\u0000";
  };
  src = src.replace(/\$\$([\s\S]+?)\$\$/g, (_, tex) => mathPh(tex.trim(), true));
  src = src.replace(/\\\[([\s\S]+?)\\\]/g, (_, tex) => mathPh(tex.trim(), true));
  src = src.replace(/\\\(([\s\S]+?)\\\)/g, (_, tex) => mathPh(tex.trim(), false));
  // Inline $…$: the delimiters hug the TeX (no space just inside), so "$5
  // and $10" in prose is not mistaken for math; a digit right after the
  // closing $ also means currency, not a delimiter.
  src = src.replace(/(^|[^\\$])\$(?=\S)([^$\n]+?\S)\$(?!\d)/g, (_, pre, tex) => pre + mathPh(tex, false));
  src = esc(src);

  const out = [];
  const lines = src.split("\n");
  let para = [];
  const flush = () => {
    if (para.length) {
      out.push("<p>" + inlineMd(para.join("<br>\n")) + "</p>");
      para = [];
    }
  };

  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];

    if (/^\s*\u0000B\d+\u0000\s*$/.test(line)) {
      flush();
      out.push(line.replace(/^\s*\u0000B(\d+)\u0000\s*$/, (_, n) => codeBlock(blocks[+n])));
      continue;
    }

    // a lone display-math placeholder gets its own block, not a paragraph
    if (/^\s*\u0000M\d+\u0000\s*$/.test(line)) {
      flush();
      out.push(line.trim());
      continue;
    }

    const h = line.match(/^\s{0,3}(#{1,6})\s+(.*)$/);
    if (h) {
      flush();
      const lvl = h[1].length;
      out.push("<h" + lvl + ">" + inlineMd(h[2]) + "</h" + lvl + ">");
      continue;
    }

    if (/^\s{0,3}(-{3,}|\*{3,}|_{3,})\s*$/.test(line)) {
      flush();
      out.push("<hr>");
      continue;
    }

    if (/^\s*&gt;/.test(line)) {
      flush();
      const q = [];
      while (i < lines.length && /^\s*&gt;/.test(lines[i])) {
        q.push("<p>" + inlineMd(lines[i].replace(/^\s*&gt;\s?/, "")) + "</p>");
        i++;
      }
      i--;
      out.push("<blockquote>" + q.join("") + "</blockquote>");
      continue;
    }

    if (/^\s*[-*+]\s+/.test(line)) {
      flush();
      const items = [];
      while (i < lines.length && /^\s*[-*+]\s+/.test(lines[i])) {
        items.push("<li>" + inlineMd(lines[i].replace(/^\s*[-*+]\s+/, "")) + "</li>");
        i++;
      }
      i--;
      out.push("<ul>" + items.join("") + "</ul>");
      continue;
    }

    if (/^\s*\d+[.)]\s+/.test(line)) {
      flush();
      const items = [];
      while (i < lines.length && /^\s*\d+[.)]\s+/.test(lines[i])) {
        items.push("<li>" + inlineMd(lines[i].replace(/^\s*\d+[.)]\s+/, "")) + "</li>");
        i++;
      }
      i--;
      out.push("<ol>" + items.join("") + "</ol>");
      continue;
    }

    if (
      /^\s*\|.*\|\s*$/.test(line) &&
      i + 1 < lines.length &&
      /^\s*\|?[\s:|-]+\|[\s:|-]*$/.test(lines[i + 1]) &&
      lines[i + 1].includes("-")
    ) {
      flush();
      const header = splitRow(line);
      i += 2;
      const rows = [];
      while (i < lines.length && /^\s*\|.*\|\s*$/.test(lines[i])) {
        rows.push(splitRow(lines[i]));
        i++;
      }
      i--;
      let html = "<table><thead><tr>" + header.map((c) => "<th>" + inlineMd(c) + "</th>").join("") + "</tr></thead><tbody>";
      for (const r of rows) {
        html += "<tr>" + r.map((c) => "<td>" + inlineMd(c) + "</td>").join("") + "</tr>";
      }
      out.push(html + "</tbody></table>");
      continue;
    }

    if (line.trim() === "") {
      flush();
      continue;
    }

    para.push(line);
  }
  flush();

  return out
    .join("\n")
    .replace(/\u0000B(\d+)\u0000/g, (_, n) => codeBlock(blocks[+n]))
    .replace(/\u0000M(\d+)\u0000/g, (_, n) => renderMath(math[+n]));
}

// ------------------------------------------------------------- rendering

// titleEmoji picks a fallback emoji deterministically from the title text;
// the model's own choice (when makeTitle succeeds) always wins.
const TITLE_EMOJIS = ["\u{1F4AC}", "\u{1F4A1}", "\u{1F50D}", "\u{1F9E0}", "\u2728", "\u{1F4DD}", "\u{1F680}", "\u{1F3AF}", "\u{1F52E}", "\u{1F4DA}", "\u{1F916}", "\u{1F300}"];

function titleEmoji(text) {
  let h = 0;
  for (const ch of String(text || "")) h = (h * 31 + (ch.codePointAt(0) || 0)) >>> 0;
  return TITLE_EMOJIS[h % TITLE_EMOJIS.length];
}

// TITLE_EMOJI_RE matches a leading emoji on a stored title, so the model's
// pick is never prepended with a second one.
const TITLE_EMOJI_RE = /^(?:\p{Extended_Pictographic}|[#*0-9]\uFE0F?|\u00A9|\u00AE)\uFE0F?\s*/u;

// convoLabel renders a conversation title for the sidebar: the emoji plus
// the title, ellipsised when long. full=true returns the whole text for
// tooltips and exports.
function convoLabel(title, full) {
  const s = String(title || "").trim();
  const label = (s && TITLE_EMOJI_RE.test(s) ? s : titleEmoji(s) + " " + s) || "\u{1F4AC} Chat";
  return full || label.length <= 44 ? label : label.slice(0, 43) + "\u2026";
}

// makeTitle asks the engine to name the conversation from the first
// exchange: the user's prompt AND the assistant's answer, so the title
// matches what was actually discussed. It runs after the first response;
// the emoji is the model's choice. If the call fails, the prompt-derived
// placeholder title stays and convoLabel falls back to a deterministic
// emoji.
function makeTitle(convo, prompt, answer) {
  if (convo.titled || !prompt) return;
  convo.titled = true;
  const model = modelValue() || ([...(modelCache || [])].sort((a, b) => a.localeCompare(b))[0] || "");
  const controller = new AbortController();
  fetch("/api/chat", {
    method: "POST",
    headers: Object.assign({ "Content-Type": "application/json" }, engineHeaders()),
    body: JSON.stringify({
      stream: false,
      // reasoning models spend most of the budget thinking; without room
      // to finish, the one-line title gets cut (finish_reason: length).
      max_tokens: 600,
      ...(model ? { model } : {}),
      messages: [
        {
          role: "system",
          content:
            "You are a titler, not a conversationalist. Do NOT answer the " +
            "question. Reply with exactly one line, nothing else: one emoji " +
            "that captures the topic, a space, then a title of at most 6 " +
            "words. No quotes, no punctuation at the end, no second line. " +
            "Example: \u{1F680} Deploying Kubernetes to homelab",
        },
        { role: "user", content: "Question: " + prompt },
        { role: "assistant", content: answer },
        { role: "user", content: "Title (emoji + at most 6 words):" },
      ],
    }),
    signal: controller.signal,
  })
    .then(async (r) => {
      if (!r.ok) return null;
      // A JSON engine answers with the full object; an SSE engine (the
      // command backend always is one) replies with data: lines, so the
      // stream is read and its content deltas concatenated here.
      if ((r.headers.get("Content-Type") || "").includes("application/json")) return r.json();
      const reader = r.body.getReader();
      const dec = new TextDecoder();
      let buf = "";
      let text = "";
      for (;;) {
        const { done, value } = await reader.read();
        if (done) break;
        buf += dec.decode(value, { stream: true });
        let sep;
        while ((sep = buf.indexOf("\n\n")) !== -1) {
          const event = buf.slice(0, sep);
          buf = buf.slice(sep + 2);
          for (const line of event.split("\n")) {
            if (!line.startsWith("data:")) continue;
            const payload = line.slice(5).trim();
            if (!payload || payload === "[DONE]") continue;
            try {
              const j = JSON.parse(payload);
              const delta = j.choices && j.choices[0] && j.choices[0].delta;
              if (delta && typeof delta.content === "string") text += delta.content;
            } catch {
              // keep-alive or non-JSON line; ignore
            }
          }
        }
      }
      return text ? { choices: [{ message: { content: text } }] } : null;
    })
    .then((data) => {
      const choice = data && data.choices && data.choices[0];
      const text = choice && choice.message && choice.message.content;
      if (!text) return;
      // take the first line only: a chatty reply may add prose after it
      const t = String(text)
        .split("\n")
        .map((l) => l.trim())
        .filter(Boolean)[0] || "";
      const clean = t.replace(/^["'\s]+|["'.\u201d\u2019]+$/g, "").replace(/\s+/g, " ").trim();
      if (!clean) return;
      convo.title = clean.slice(0, 64);
      persist();
      renderSidebar();
    })
    .catch(() => {});
}

// maybeTitle names the conversation after the first exchange once the
// answer exists: the first user message plus the first real assistant
// reply are sent to the model, which picks the emoji and writes the title.
function maybeTitle(convo) {
  const user = convo.messages.find((m) => m.role === "user");
  if (!user) return;
  const answer = convo.messages.find(
    (m) => m.role === "assistant" && !m.pending && (m.content || (m.research && m.research.status === "done")),
  );
  if (!answer) return;
  const prompt = user.content || (user.files && user.files.length ? user.files.map((f) => f.name).join(", ") : "attached media");
  makeTitle(convo, prompt, (answer.content || "").slice(0, 240));
}

function renderSidebar() {
  const nav = $("#convo-list");
  nav.innerHTML = "";
  for (const c of convos) {
    const item = document.createElement("div");
    item.className = "convo" + (c.id === currentId ? " active" : "");

    const open = document.createElement("button");
    open.className = "convo-open";
    open.textContent = convoLabel(c.title);
    open.title = convoLabel(c.title, true); // hover reveals the full title
    open.addEventListener("click", () => {
      currentId = c.id;
      editingUid = null;
      persist();
      syncDeepFromConvo();
      renderSidebar();
      renderChat();
      closeSidebar();
    });

    const del = document.createElement("button");
    del.className = "convo-del";
    del.textContent = "\u00d7";
    del.title = "Delete";
    del.addEventListener("click", (e) => {
      e.stopPropagation();
      dropConvoFiles(c);
      convos = convos.filter((x) => x.id !== c.id);
      if (currentId === c.id) currentId = convos.length ? convos[0].id : null;
      persist();
      syncDeepFromConvo();
      renderSidebar();
      renderChat();
    });

    item.append(open, del);
    nav.appendChild(item);
  }
}

// Engines that leave <think> tags in the content (reasoning-format none or
// deepseek-legacy) get the same treatment as a separate reasoning field.
function splitThink(text) {
  let reasoning = "";
  const content = text.replace(/<think>([\s\S]*?)(?:<\/think>|$)/g, (_, t) => {
    reasoning += t;
    return "";
  });
  return { reasoning: reasoning.trim(), content: content.trim() };
}

function messageView(m) {
  let reasoning = m.reasoning || "";
  let content = m.content;
  if (content.includes("<think>")) {
    const split = splitThink(content);
    if (!reasoning) reasoning = split.reasoning;
    content = split.content;
  }
  return { reasoning, content };
}

function toolDetail(a) {
  const args = a.args || {};
  if (a.name === "run_python") {
    const code = String(args.code || "").trim();
    const first = code.split("\n").find((l) => l.trim()) || "python";
    return first.length > 70 ? first.slice(0, 67) + "..." : first;
  }
  const q = String(args.query || args.question || args.instruction || args.content || args.path || args.url || args.ticker || args.place || "");
  return q.length > 70 ? q.slice(0, 67) + "..." : q;
}

// The web tools the model used during this answer, shown as small status
// rows above the content.
function toolLabel(name) {
  return (
    name === "web_search" ? "search" :
    name === "web_fetch" ? "fetch" :
    name === "run_python" ? "python" :
    name === "list_files" ? "files" :
    name === "stock_chart" ? "chart" :
    name === "weather_forecast" ? "weather" :
    name === "product_search" ? "products" :
    name === "memory_query" ? "memory" :
    name === "memory_search" ? "memory" :
    name === "memory_get" ? "memory" :
    name === "memory_add" ? "memory+" :
    name === "memory_update" ? "memory~" :
    name
  );
}

function toolActivity(m) {
  if (!m.activity || !m.activity.length) return null;
  const box = document.createElement("div");
  box.className = "tools-used";
  for (const a of m.activity) {
    const row = document.createElement("div");
    row.className = "tool-row";

    const name = document.createElement("span");
    name.className = "tool-name";
    name.textContent = toolLabel(a.name);

    const detail = document.createElement("span");
    detail.className = "tool-detail";
    detail.textContent = toolDetail(a);

    const status = document.createElement("span");
    status.className = "tool-status";
    if (a.result && String(a.result).startsWith("error:")) {
      status.textContent = "error";
      status.classList.add("err");
    } else {
      status.textContent = a.result ? "ok" : "...";
    }

    row.append(name, detail, status);
    box.appendChild(row);
  }
  return box;
}

// -------------------------------------------------------------- exports

// exportData serialises the open conversation for JSON; images are
// counted and files listed by name so the export stays small.
function exportData(convo) {
  return {
    title: convo.title || "(untitled)",
    updated: new Date(convo.updatedAt || Date.now()).toISOString(),
    exported: new Date().toISOString(),
    messages: convo.messages
      .filter((m) => m.role === "user" || (m.role === "assistant" && (m.content || (m.activity && m.activity.length))))
      .map((m) => {
        const view = messageView(m);
        const out = { role: m.role, content: view.content };
        if (m.role === "assistant" && view.reasoning) out.reasoning = view.reasoning;
        if (m.role === "assistant" && m.activity) out.tools = m.activity.map((a) => ({ name: a.name, args: a.args, result: a.result }));
        if (m.images && m.images.length) out.images = m.images.length;
        if (m.files && m.files.length) out.files = m.files.map((f) => ({ name: f.name, mime: f.mime, size: f.size }));
        return out;
      }),
  };
}

function exportFilename(convo, ext) {
  const base = (convo.title || "conversation")
    .replace(/^\S+\s+/u, "") // drop the leading emoji of generated titles
    .replace(/[^\w\s-]/g, "")
    .trim()
    .replace(/\s+/g, "-")
    .slice(0, 60);
  return (base || "conversation") + "." + ext;
}

function exportMarkdown(convo) {
  const lines = ["# " + (convo.title || "Conversation"), ""];
  for (const m of convo.messages) {
    const view = messageView(m);
    if (m.role === "user") {
      lines.push("## \u{1F9D1} You", "");
      if (view.content) lines.push(view.content, "");
      if (m.images && m.images.length) lines.push("_(" + m.images.length + " image(s) attached)_", "");
      if (m.files && m.files.length) lines.push("_Attached: " + m.files.map((f) => f.name).join(", ") + "_", "");
    } else if (m.content || (m.activity && m.activity.length)) {
      lines.push("## \u{1F916} Assistant", "");
      if (m.activity && m.activity.length) {
        for (const a of m.activity) {
          lines.push("- \u{1F527} `" + a.name + "`: " + String(toolDetail(a)).replace(/\n/g, " "));
        }
        lines.push("");
      }
      if (view.content) lines.push(view.content, "");
    }
  }
  return lines.join("\n");
}

function downloadText(name, mime, text) {
  const a = document.createElement("a");
  a.href = URL.createObjectURL(new Blob([text], { type: mime }));
  a.download = name;
  document.body.appendChild(a);
  a.click();
  setTimeout(() => { URL.revokeObjectURL(a.href); a.remove(); }, 500);
}

// exportPDF opens a printable window that re-renders the conversation
// through renderMarkdown, so code highlighting, math and the app's own
// styles all apply; the browser's print dialog saves it as PDF.
function exportPDF(convo) {
  const css = `
    body { font: 14px/1.55 -apple-system, "Segoe UI", Roboto, sans-serif; color: #1c1e21; margin: 32px auto; max-width: 720px; padding: 0 16px; }
    h1 { font-size: 1.4em; border-bottom: 1px solid #ddd; padding-bottom: 8px; }
    h2 { font-size: 1em; color: #555; margin: 22px 0 6px; }
    p { margin: 8px 0; }
    pre { background: #f4f4f5; padding: 10px 12px; border-radius: 6px; overflow-x: auto; font-size: 0.85em; }
    code { background: #f4f4f5; border-radius: 4px; padding: 1px 4px; font-size: 0.85em; }
    pre code { background: none; padding: 0; }
    table { border-collapse: collapse; margin: 8px 0; }
    th, td { border: 1px solid #ccc; padding: 4px 8px; }
    blockquote { border-left: 3px solid #ccc; margin: 8px 0; padding: 2px 12px; color: #555; }
    .tools-used { color: #777; font-size: 0.85em; margin: 4px 0; }
    .tool-row { display: flex; gap: 8px; }
    .msg.user .content { background: #eef2f7; border-radius: 10px; padding: 8px 12px; max-width: 75%; margin-left: auto; display: table; }
    .katex { font-size: 1.05em; }
    @media print { body { margin: 0; } }`;
  let body = "<h1>" + esc(convo.title || "Conversation") + "</h1>";
  for (const m of convo.messages) {
    const view = messageView(m);
    if (m.role === "user") {
      let inner = esc(view.content).replace(/\n/g, "<br>");
      if (m.images && m.images.length) inner += " <em>(" + m.images.length + " image(s) attached)</em>";
      if (m.files && m.files.length) inner += "<p><em>Attached: " + esc(m.files.map((f) => f.name).join(", ")) + "</em></p>";
      body += '<div class="msg user"><h2>\u{1F9D1} You</h2><div class="content"><p>' + inner + "</p></div></div>";
    } else if (view.content || (m.activity && m.activity.length)) {
      let inner = "";
      if (m.activity && m.activity.length) {
        inner += '<div class="tools-used">' + m.activity.map((a) => '<div class="tool-row"><span>\u{1F527} ' + esc(a.name) + "</span><span>" + esc(String(toolDetail(a))) + "</span></div>").join("") + "</div>";
      }
      inner += renderMarkdown(view.content);
      body += '<div class="msg assistant"><h2>\u{1F916} Assistant</h2>' + inner + "</div>";
    }
  }
  const win = window.open("", "_blank");
  if (!win) { showNotice("Allow pop-ups to export the PDF"); return; }
  win.document.write(
    "<!doctype html><html><head><meta charset='utf-8'><title>" + esc(convo.title || "Conversation") + "</title>"
    + "<style>" + css + "</style></head><body>"
    + body
    + "<script>window.onload = () => setTimeout(() => window.print(), 300);<\/script>"
    + "</body></html>",
  );
  win.document.close();
}

function exportConvo(fmt) {
  const convo = currentConvo();
  if (!convo || !convo.messages.length) { showNotice("Nothing to export yet"); return; }
  if (fmt === "json") downloadText(exportFilename(convo, "json"), "application/json", JSON.stringify(exportData(convo), null, 2));
  else if (fmt === "md") downloadText(exportFilename(convo, "md"), "text/markdown", exportMarkdown(convo));
  else exportPDF(convo);
}

// producedFiles extracts the files a run_python tool call produced: the
// tool result carries "- name (mime, N bytes) id=XXXX" lines.
function producedFiles(m) {
  if (!m.activity || !m.activity.length) return [];
  const out = [];
  for (const a of m.activity) {
    if (a.name !== "run_python" || !a.result) continue;
    const re = /^- (.+?) \(([^,]+), (\d+) bytes\) id=([0-9a-f]+)$/gm;
    let match;
    while ((match = re.exec(a.result)) !== null) {
      out.push({ name: match[1], mime: match[2], size: Number(match[3]), id: match[4] });
    }
  }
  return out;
}

// researchCard renders the deep-research job status: spinner, query and
// the live step log; the report replaces it when the job is done.
// RESEARCH_STEP_CHARS caps one progress line: fetched page titles can be
// paragraphs long and would push the card off screen.
const RESEARCH_STEP_CHARS = 140;

// clipStepText truncates one research step line at a word boundary.
function clipStepText(text) {
  const s = (text || "").trim().replace(/\s+/g, " ");
  if (s.length <= RESEARCH_STEP_CHARS) return s;
  const cut = s.slice(0, RESEARCH_STEP_CHARS);
  const sp = cut.lastIndexOf(" ");
  return (sp > 40 ? cut.slice(0, sp) : cut) + "\u2026";
}

function researchCard(m) {
  const box = document.createElement("div");
  box.className = "research-card" + (m.research.status === "error" ? " error" : "");
  const head = document.createElement("div");
  head.className = "research-head";
  const spin = document.createElement("span");
  spin.className = "research-spin";
  const label = document.createElement("span");
  const status = m.research.status;
  label.textContent =
    status === "error" ? "Research failed" :
    status === "queued" ? "Research queued\u2026" :
    "Deep research in progress\u2026";
  head.append(spin, label);
  box.appendChild(head);
  const steps = m.research.steps || [];
  if (steps.length) {
    const list = document.createElement("ul");
    list.className = "research-steps";
    for (const st of steps.slice(-8)) {
      const li = document.createElement("li");
      li.textContent = clipStepText(st.text || st.phase);
      list.appendChild(li);
    }
    box.appendChild(list);
  }
  if (m.research.error && status !== "error") {
    const err = document.createElement("div");
    err.className = "research-err";
    err.textContent = m.research.error;
    box.appendChild(err);
  }
  return box;
}

// ------------------------------------------------------- stock charts

// The stock_chart tool renders an interactive trading-view style chart. The
// trigger is a fenced block in the answer:
//
//     ```stock-chart
//     DELL
//     ```
//
// (or ```stock-chart DELL 1y with an initial range). The model learns this
// from the tool description, so it works for engine answers and for the
// command-harness backend alike; the tool activity is only a fallback for
// answers where the model called the tool but forgot the fence. The widget
// then serves itself from /api/stock so the user can switch ranges (1D..MAX),
// line/candlesticks and measure moves without going back through the model.

const STOCK_RANGES = [
  ["1d", "1D"], ["5d", "5D"], ["1wk", "W"], ["1mo", "M"],
  ["ytd", "YTD"], ["1y", "1Y"], ["5y", "5Y"], ["max", "MAX"],
];

const stockWidgets = new Map(); // message uid + ":" + ticker -> widget

// Parses a ```stock-chart fence: first line is "TICKER" or "TICKER range".
function stockSpec(b) {
  const lang = (b.lang || "").toLowerCase();
  if (lang !== "stock-chart" && lang !== "crypto") return null;
  const line = (b.code || "").trim().split("\n")[0] || "";
  const parts = line.split(/\s+/);
  if (!parts[0] || !/^[\w.^$=-]+$/i.test(parts[0])) return null;
  return {
    kind: lang === "crypto" ? "crypto" : "stock",
    ticker: parts[0].toUpperCase(),
    range: (parts[1] || "").toLowerCase(),
  };
}

// Tickers already covered by a fence in the answer; the activity fallback
// must not render a second widget for them.
function stockFenceTickers(content) {
  const set = new Set();
  const re = /```(?:stock-chart|crypto)[^\n]*\n([\s\S]*?)(?:```|$)/gi;
  let m;
  while ((m = re.exec(content || ""))) {
    const t = (m[1] || "").trim().split(/\s+/)[0];
    if (t) set.add(t.toUpperCase());
  }
  return set;
}

// Mounts the widgets for every stock-chart fence inside root. Cached widgets
// are moved, not rebuilt, so an open chart survives re-renders.
function mountStockEmbeds(root, m) {
  if (!root) return;
  for (const embed of root.querySelectorAll(".stock-embed")) {
    const ticker = embed.dataset.ticker || "";
    if (!ticker) continue;
    const key = msgUid(m) + ":" + ticker;
    let w = stockWidgets.get(key);
    if (!w) {
      w = createStockWidget(ticker, embed.dataset.range, m, embed.dataset.kind || "stock");
      stockWidgets.set(key, w);
    }
    w.msg = m;
    embed.replaceWith(w.el);
  }
}

// Fallback trigger: a stock_chart tool call whose ticker is not already
// fenced in the answer. Used once its result arrived.
function stockActivity(m) {
  if (!m.activity) return null;
  const fenced = stockFenceTickers(messageView(m).content);
  for (const a of m.activity) {
    if (a.name === "stock_chart" && a.args && a.args.ticker && a.result) {
      const t = String(a.args.ticker).toUpperCase();
      if (!fenced.has(t)) return a;
    }
  }
  return null;
}

function stockWidgetFor(m) {
  const a = stockActivity(m);
  if (!a) return null;
  const ticker = String(a.args.ticker).toUpperCase();
  const key = msgUid(m) + ":" + ticker;
  let w = stockWidgets.get(key);
  if (!w) {
    w = createStockWidget(ticker, a.args.range, m);
    stockWidgets.set(key, w);
  }
  w.msg = m;
  return w.el;
}

function stockPrice(v, digits) {
  if (typeof v !== "number" || !isFinite(v)) return "";
  const d = digits !== undefined ? digits : Math.abs(v) >= 100 ? 2 : Math.abs(v) >= 1 ? 2 : 4;
  return v.toLocaleString(undefined, { minimumFractionDigits: d, maximumFractionDigits: d });
}

function stockPct(v) {
  return (v >= 0 ? "+" : "") + v.toFixed(2) + "%";
}

// Human duration for the measure tool: "3d", "5h", "12m".
function stockDur(secs) {
  if (secs >= 172800) return Math.round(secs / 86400) + "d";
  if (secs >= 3600) return Math.round(secs / 3600) + "h";
  return Math.max(1, Math.round(secs / 60)) + "m";
}

function createStockWidget(ticker, defRange, msg, kind) {
  const saved = (msg && msg.stockViews && msg.stockViews[ticker]) || null;
  const valid = (r) => STOCK_RANGES.some(([v]) => v === r);
  const view = {
    range: saved && valid(saved.range) ? saved.range : valid(defRange) ? defRange : "1mo",
    // candlesticks are the default; an explicit earlier toggle (saved as
    // "line") still wins over the default.
    type: saved && (saved.type === "candle" || saved.type === "line") ? saved.type : "candle",
    ind: Object.assign(
      { sma: true, rsi: true, macd: true, vol: true },
      saved && saved.ind && typeof saved.ind === "object" ? saved.ind : {}
    ),
  };

  const w = {
    ticker, msg, view,
    kind: kind === "crypto" ? "crypto" : "stock",
    data: null, loadId: 0, loading: false, err: "",
    hover: -1, drag: null, measure: null, geom: null,
    expanded: false,
  };

  const el = document.createElement("div");
  el.className = "stock-widget";

  // header: symbol, name, price and change
  const head = document.createElement("div");
  head.className = "stock-head";
  if (w.kind === "crypto") {
    const coin = document.createElement("span");
    coin.className = "stock-coin";
    coin.textContent = "🪙";
    head.appendChild(coin);
  }
  const sym = document.createElement("span");
  sym.className = "stock-sym";
  sym.textContent = ticker;
  const nameEl = document.createElement("span");
  nameEl.className = "stock-name";
  const priceEl = document.createElement("span");
  priceEl.className = "stock-price";
  const chgEl = document.createElement("span");
  chgEl.className = "stock-chg";
  head.append(sym, nameEl, priceEl, chgEl);

  // toolbar: range buttons + chart type toggle
  const bar = document.createElement("div");
  bar.className = "stock-bar";
  const ranges = document.createElement("div");
  ranges.className = "stock-ranges";
  for (const [val, label] of STOCK_RANGES) {
    const b = document.createElement("button");
    b.type = "button";
    b.className = "stock-range";
    b.textContent = label;
    b.dataset.range = val;
    b.addEventListener("click", () => {
      if (view.range === val) return;
      view.range = val;
      w.measure = null;
      w.hover = -1;
      stockSaveView(w);
      stockLoad(w);
    });
    ranges.appendChild(b);
  }
  const typeBtn = document.createElement("button");
  typeBtn.type = "button";
  typeBtn.className = "stock-type";
  typeBtn.title = "Switch between line and candlestick chart";
  typeBtn.addEventListener("click", () => {
    view.type = view.type === "line" ? "candle" : "line";
    stockSaveView(w);
    w.redraw();
  });
  const indBar = document.createElement("div");
  indBar.className = "stock-ind";
  for (const [key, label] of [["sma", "SMA"], ["rsi", "RSI"], ["macd", "MACD"], ["vol", "VOL"]]) {
    const b = document.createElement("button");
    b.type = "button";
    b.className = "stock-type stock-ind-btn" + (w.view.ind[key] ? " active" : "");
    b.title = "Toggle " + label;
    b.textContent = label;
    b.addEventListener("click", () => {
      w.view.ind[key] = !w.view.ind[key];
      b.classList.toggle("active", w.view.ind[key]);
      stockSaveView(w);
      w.redraw();
    });
    indBar.appendChild(b);
  }
  const expandBtn = document.createElement("button");
  expandBtn.type = "button";
  expandBtn.className = "stock-type stock-expand";
  expandBtn.title = "Expand the chart to the full window";
  expandBtn.textContent = "expand";
  expandBtn.addEventListener("click", () => {
    w.expanded = !w.expanded;
    el.classList.toggle("expanded", w.expanded);
    document.body.classList.toggle("stock-expanded", w.expanded);
    expandBtn.textContent = w.expanded ? "collapse" : "expand";
    expandBtn.title = w.expanded ? "Back to the message" : "Expand the chart to the full window";
    w.redraw();
  });
  const hint = document.createElement("span");
  hint.className = "stock-hint";
  hint.textContent = "drag to measure";
  bar.append(ranges, typeBtn, indBar, expandBtn, hint);

  // chart canvas
  const wrap = document.createElement("div");
  wrap.className = "stock-canvas-wrap";
  const canvas = document.createElement("canvas");
  canvas.className = "stock-canvas";
  wrap.appendChild(canvas);

  // news
  const newsEl = document.createElement("div");
  newsEl.className = "stock-news";
  newsEl.hidden = true;

  el.append(head, bar, wrap, newsEl);
  w.el = el;
  w.canvas = canvas;

  // ---- interactions ----------------------------------------------------

  const pointers = new Map(); // active pointer x positions, for pinch zoom
  let pinch = null;

  // Clamp/shift a [i0, i1] window onto the candles and store it (or clear it
  // when the window covers everything again).
  function applyZoom(i0, i1) {
    const n = (w.data && w.data.candles.length) || 0;
    if (!n) return;
    let span = Math.max(3, Math.min(n - 1, i1 - i0));
    if (i0 < 0) i0 = 0;
    if (i0 + span > n - 1) i0 = n - 1 - span;
    w.zoom = span >= n - 1 ? null : { i0, i1: i0 + span };
  }

  // Zoom around the candle under pixel px by the given factor.
  function zoomAt(px, factor) {
    const g = w.geom;
    const n = (w.data && w.data.candles.length) || 0;
    if (!g || !n) return;
    const cur = w.zoom || { i0: 0, i1: n - 1 };
    const span = cur.i1 - cur.i0;
    const f = Math.max(0, Math.min(1, (px - g.padL) / g.plotW));
    const anchor = cur.i0 + f * span;
    applyZoom(anchor - f * span * factor, anchor + (1 - f) * span * factor);
    w.redraw();
  }

  canvas.addEventListener("wheel", (e) => {
    if (!w.data) return;
    e.preventDefault();
    zoomAt(e.offsetX, e.deltaY < 0 ? 0.82 : 1.22);
  }, { passive: false });

  canvas.addEventListener("dblclick", () => {
    if (w.zoom) {
      w.zoom = null;
      w.redraw();
    }
  });

  canvas.addEventListener("pointerdown", (e) => {
    if (!w.geom) return;
    try {
      canvas.setPointerCapture(e.pointerId);
    } catch (_) { /* synthetic or already-released pointer */ }
    pointers.set(e.pointerId, e.offsetX);
    if (pointers.size === 2) {
      // second finger down: pinch zoom wins over measuring
      const [a, b] = [...pointers.values()];
      pinch = { d0: Math.max(8, Math.abs(a - b)) };
      w.drag = null;
      w.measure = null;
      w.redraw();
      return;
    }
    if (e.shiftKey && w.zoom) {
      w.drag = { pan: true, x0: e.offsetX, z: { i0: w.zoom.i0, i1: w.zoom.i1 } };
      return;
    }
    w.drag = { x0: e.offsetX, i0: w.geom.idxAt(e.offsetX) };
    w.measure = { a: w.drag.i0, b: w.drag.i0 };
    w.redraw();
  });
  canvas.addEventListener("pointermove", (e) => {
    if (!w.geom) return;
    if (pointers.has(e.pointerId)) pointers.set(e.pointerId, e.offsetX);
    if (pinch && pointers.size === 2) {
      const [a, b] = [...pointers.values()];
      const d = Math.max(8, Math.abs(a - b));
      zoomAt((a + b) / 2, pinch.d0 / d);
      return;
    }
    const i = w.geom.idxAt(e.offsetX);
    if (w.drag && w.drag.pan) {
      const span = w.drag.z.i1 - w.drag.z.i0;
      const dBars = (e.offsetX - w.drag.x0) / w.geom.step;
      const i0 = Math.max(0, Math.min(w.data.candles.length - 1 - span, w.drag.z.i0 - dBars));
      applyZoom(i0, i0 + span);
      w.redraw();
    } else if (w.drag) {
      w.measure = { a: w.drag.i0, b: i };
    } else {
      w.hover = i;
    }
    w.redraw();
  });
  canvas.addEventListener("pointerup", (e) => {
    pointers.delete(e.pointerId);
    if (pointers.size < 2) pinch = null;
    if (w.drag && !w.drag.pan && Math.abs(e.offsetX - w.drag.x0) < 4) w.measure = null; // plain click clears
    w.drag = null;
    w.redraw();
  });
  canvas.addEventListener("pointercancel", (e) => {
    pointers.delete(e.pointerId);
    if (pointers.size < 2) pinch = null;
    w.drag = null;
    w.redraw();
  });
  canvas.addEventListener("pointerleave", () => {
    if (w.drag) return;
    w.hover = -1;
    w.redraw();
  });

  // Escape collapses an expanded chart back into the message
  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape" && w.expanded) expandBtn.click();
  });

  // keep the canvas crisp on resize; coalesce with rAF
  let roQueued = false;
  if (typeof ResizeObserver !== "undefined") {
    const ro = new ResizeObserver(() => {
      if (roQueued) return;
      roQueued = true;
      requestAnimationFrame(() => {
        roQueued = false;
        w.redraw();
      });
    });
    ro.observe(wrap);
  }

  w.redraw = () => drawStock(w);
  w.load = () => stockLoad(w);
  stockLoad(w);
  return w;
}

function stockSaveView(w) {
  if (w.msg) {
    w.msg.stockViews = w.msg.stockViews || {};
    w.msg.stockViews[w.ticker] = { range: w.view.range, type: w.view.type, ind: Object.assign({}, w.view.ind) };
    persist();
  }
}

async function stockLoad(w) {
  const id = ++w.loadId;
  w.loading = true;
  w.err = "";
  w.redraw();
  try {
    const res = await fetch("/api/stock?ticker=" + encodeURIComponent(w.ticker) + "&range=" + w.view.range);
    if (!res.ok) throw new Error("HTTP " + res.status);
    const data = await res.json();
    if (id !== w.loadId) return; // a newer range switch won
    w.data = data;
    w.zoom = null; // new data resets the zoom window
    w.loading = false;
    stockUpdateHead(w, data);
    stockRenderNews(w, data.news || []);
  } catch (err) {
    if (id !== w.loadId) return;
    w.loading = false;
    w.err = err.message || String(err);
  }
  w.redraw();
}

function stockUpdateHead(w, data) {
  const el = w.el;
  const nameEl = el.querySelector(".stock-name");
  const priceEl = el.querySelector(".stock-price");
  const chgEl = el.querySelector(".stock-chg");
  if (data.name) nameEl.textContent = data.name;
  const cur = data.currency ? " " + data.currency : "";
  priceEl.textContent = stockPrice(data.price) + cur;
  const sign = data.change >= 0 ? "+" : "";
  chgEl.textContent = sign + stockPrice(data.change) + " (" + sign + data.changePct.toFixed(2) + "%)" ;
  chgEl.classList.toggle("up", data.change >= 0);
  chgEl.classList.toggle("down", data.change < 0);
}

function stockRenderNews(w, items) {
  const box = w.el.querySelector(".stock-news");
  box.innerHTML = "";
  if (!items.length) {
    box.hidden = true;
    return;
  }
  const title = document.createElement("div");
  title.className = "stock-news-title";
  title.textContent = "news";
  box.appendChild(title);
  for (const it of items) {
    const a = document.createElement("a");
    a.className = "stock-news-item";
    a.href = it.link || "#";
    if (it.link) {
      a.target = "_blank";
      a.rel = "noopener noreferrer";
    }
    const t = document.createElement("span");
    t.className = "stock-news-item-title";
    t.textContent = it.title;
    const meta = document.createElement("span");
    meta.className = "stock-news-item-meta";
    let when = "";
    if (it.time) {
      when = new Date(it.time * 1000).toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
    }
    meta.textContent = [it.publisher, when].filter(Boolean).join(" · ");
    a.append(t, meta);
    box.appendChild(a);
  }
  box.hidden = false;
}

// nice grid step covering the given span in ~target bands
function stockNiceStep(span, target) {
  const raw = span / target;
  if (!(raw > 0)) return 1;
  const mag = Math.pow(10, Math.floor(Math.log10(raw)));
  for (const m of [1, 2, 2.5, 5, 10]) {
    if (mag * m >= raw) return mag * m;
  }
  return mag * 10;
}

// ---- indicator math (client-side, from OHLCV candles) ----

// rgba() version of a CSS color for canvas gradient stops (oklch included).
function fadeColor(color, alpha) {
  const c = color.indexOf("oklch") === 0 ? oklchToHex(color) : color;
  const m = /^#([0-9a-f]{6,8})$/i.exec(c);
  if (m) {
    const v = parseInt(m[1].slice(0, 6), 16);
    return "rgba(" + ((v >> 16) & 255) + "," + ((v >> 8) & 255) + "," + (v & 255) + "," + alpha + ")";
  }
  const r = /^rgba?\(([^)]+)\)$/.exec(c);
  if (r) {
    const p = r[1].split(",").map((x) => x.trim());
    return "rgba(" + p[0] + "," + p[1] + "," + p[2] + "," + alpha + ")";
  }
  return c;
}

// simple moving average; null until `period` samples exist.
function smaSeries(closes, period) {
  const out = new Array(closes.length).fill(null);
  let sum = 0;
  for (let i = 0; i < closes.length; i++) {
    sum += closes[i];
    if (i >= period) sum -= closes[i - period];
    if (i >= period - 1) out[i] = sum / period;
  }
  return out;
}

// exponential moving average, seeded with the SMA of the first `period`
// closes (the classic MACD seed); null before the seed exists.
function emaSeries(closes, period) {
  const out = new Array(closes.length).fill(null);
  const k = 2 / (period + 1);
  let prev = null;
  let seed = 0;
  for (let i = 0; i < closes.length; i++) {
    if (prev === null) {
      seed += closes[i];
      if (i === period - 1) {
        prev = seed / period;
        out[i] = prev;
      }
      continue;
    }
    prev = closes[i] * k + prev * (1 - k);
    out[i] = prev;
  }
  return out;
}

// MACD line, its signal line and (derived by the caller) the histogram.
function macdSeries(closes) {
  const fast = emaSeries(closes, 12);
  const slow = emaSeries(closes, 26);
  const macd = closes.map((_, i) => (fast[i] !== null && slow[i] !== null ? fast[i] - slow[i] : null));
  const idx = [];
  const vals = [];
  macd.forEach((v, i) => {
    if (v !== null) {
      idx.push(i);
      vals.push(v);
    }
  });
  const e = emaSeries(vals, 9);
  const signal = new Array(closes.length).fill(null);
  idx.forEach((i, j) => {
    signal[i] = e[j];
  });
  return { macd, signal };
}

// Wilder-smoothed RSI; null for the first `period` samples.
function rsiSeries(closes, period) {
  const out = new Array(closes.length).fill(null);
  let ag = 0, al = 0;
  for (let i = 1; i < closes.length; i++) {
    const d = closes[i] - closes[i - 1];
    const gain = d > 0 ? d : 0;
    const loss = d < 0 ? -d : 0;
    if (i <= period) {
      ag += gain;
      al += loss;
      if (i === period) {
        ag /= period;
        al /= period;
        out[i] = al === 0 ? 100 : 100 - 100 / (1 + ag / al);
      }
      continue;
    }
    ag = (ag * (period - 1) + gain) / period;
    al = (al * (period - 1) + loss) / period;
    out[i] = al === 0 ? 100 : 100 - 100 / (1 + ag / al);
  }
  return out;
}

function drawStock(w) {
  const cv = w.canvas;
  const wrap = cv.parentElement;
  const css = getComputedStyle(document.documentElement);
  const colText = css.getPropertyValue("--text").trim() || "#ddd";
  const colMuted = css.getPropertyValue("--text-muted").trim() || "#999";
  const colHair = css.getPropertyValue("--hairline").trim() || "rgba(255,255,255,.1)";
  const colAccent = css.getPropertyValue("--accent").trim() || "#48f";
  const colUp = css.getPropertyValue("--hl-string").trim() || "#4c6";
  const colDown = css.getPropertyValue("--danger").trim() || "#e55";
  const colSurface = css.getPropertyValue("--surface").trim() || "#222";
  const colSma50 = css.getPropertyValue("--hl-number").trim() || "#fa0";
  const colSma100 = css.getPropertyValue("--hl-func").trim() || "#8cf";
  const colSma200 = css.getPropertyValue("--hl-type").trim() || "#7d7";
  const colSig = css.getPropertyValue("--hl-attr").trim() || "#ec9";

  const dpr = window.devicePixelRatio || 1;
  const W = Math.max(200, wrap.clientWidth);
  // indicator panes (RSI, MACD) stack below the main plot. Inline charts
  // grow the canvas for them; the expanded chart fills the window, so there
  // the panes eat into the main plot instead of pushing it out of sight.
  const ind = w.view.ind || {};
  const paneH = w.expanded ? 77 : 64; // ~20% taller panes in the full window
  const paneGap = 6;
  // panes only count when the visible window actually has values: short
  // ranges like 1W (~6 candles) leave RSI/MACD empty and must not reserve
  // dead space for them.
  const rawCandles = (w.data && w.data.candles) || [];
  const winAny = (series) => {
    const z0a = w.zoom ? Math.max(0, w.zoom.i0) : 0;
    const z1a = w.zoom ? Math.min(rawCandles.length - 1, w.zoom.i1) : rawCandles.length - 1;
    for (let i = Math.max(0, Math.floor(z0a)); i <= Math.min(rawCandles.length - 1, Math.ceil(z1a)); i++) {
      if (series[i] !== null) return true;
    }
    return false;
  };
  let panesH = 0;
  if (rawCandles.length) {
    const c0 = rawCandles.map((c) => c[4]);
    if (ind.rsi && winAny(rsiSeries(c0, 14))) panesH += paneH + paneGap;
    const m0 = macdSeries(c0);
    if (ind.macd && (winAny(m0.macd) || winAny(m0.signal))) panesH += paneH + paneGap;
  }
  const H = Math.max(
    w.expanded ? Math.max(220, wrap.clientHeight) : 300 + panesH,
    panesH + 48 + 120 // keep the price plot readable even on short windows
  );
  cv.width = Math.round(W * dpr);
  cv.height = Math.round(H * dpr);
  cv.style.width = W + "px";
  cv.style.height = H + "px";
  const g = cv.getContext("2d");
  g.setTransform(dpr, 0, 0, dpr, 0, 0);
  g.font = "11px ui-sans-serif, system-ui, sans-serif";

  // status states without data
  if (w.loading && !w.data) {
    g.fillStyle = colMuted;
    g.fillText("loading " + w.ticker + "…", 12, 24);
    return;
  }
  if (w.err && !w.data) {
    g.fillStyle = colDown;
    g.fillText(w.ticker + ": " + w.err, 12, 24);
    return;
  }
  const candles = (w.data && w.data.candles) || [];
  if (!candles.length) {
    g.fillStyle = colMuted;
    g.fillText("no data for " + w.ticker, 12, 24);
    return;
  }

  const padL = 10, padR = 62, padT = 26, padB = 22;
  const plotW = W - padL - padR;
  const plotH = H - padT - padB - panesH;
  const n = candles.length;
  // visible zoom window, in absolute candle indices
  const z0 = w.zoom ? Math.max(0, w.zoom.i0) : 0;
  const z1 = w.zoom ? Math.min(n - 1, w.zoom.i1) : n - 1;
  const span = Math.max(1, z1 - z0);
  const step = plotW / (span + 1);
  const xAt = (i) => padL + (i - z0 + 0.5) * step;

  let lo = Infinity, hi = -Infinity;
  for (let i = Math.max(0, Math.floor(z0)); i <= Math.min(n - 1, Math.ceil(z1)); i++) {
    const c = candles[i];
    const h = w.view.type === "candle" ? c[2] : c[4];
    const l = w.view.type === "candle" ? c[3] : c[4];
    if (h > hi) hi = h;
    if (l < lo) lo = l;
  }
  if (hi === lo) { hi += 0.5; lo -= 0.5; }
  const pad = (hi - lo) * 0.06;
  hi += pad; lo -= pad;
  const yAt = (p) => padT + ((hi - p) / (hi - lo)) * plotH;

  w.geom = {
    n,
    padL,
    plotW,
    step,
    idxAt: (px) =>
      Math.max(Math.ceil(z0), Math.min(Math.floor(z1), Math.round((px - padL) / step - 0.5 + z0))),
  };

  // horizontal grid + price labels
  const gridStep = stockNiceStep(hi - lo, 4);
  g.strokeStyle = colHair;
  g.fillStyle = colMuted;
  g.textAlign = "left";
  g.textBaseline = "middle";
  g.lineWidth = 1;
  for (let p = Math.ceil(lo / gridStep) * gridStep; p <= hi; p += gridStep) {
    const y = Math.round(yAt(p)) + 0.5;
    g.beginPath();
    g.moveTo(padL, y);
    g.lineTo(W - padR, y);
    g.stroke();
    g.fillText(stockPrice(p), W - padR + 6, y);
  }

  // time axis labels (~5 evenly spaced)
  const intraday = w.view.range === "1d" || w.view.range === "5d";
  const fmtTime = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit" });
  const fmtDate = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric" });
  const fmtDateY = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", year: "2-digit" });
  const fmtDateTime = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
  const withYear = w.view.range === "5y" || w.view.range === "max" || (candles[0][0] && new Date(candles[0][0] * 1000).getFullYear() !== new Date(candles[n - 1][0] * 1000).getFullYear());
  g.textAlign = "center";
  g.textBaseline = "top";
  const iFirst = Math.max(0, Math.floor(z0));
  const iLast = Math.min(n - 1, Math.ceil(z1));
  const visCount = iLast - iFirst + 1;
  const tickCount = Math.min(5, visCount);
  for (let k = 0; k < tickCount; k++) {
    const i = iFirst + Math.round((k * (visCount - 1)) / Math.max(1, tickCount - 1));
    const d = new Date(candles[i][0] * 1000);
    const label = intraday ? fmtTime.format(d) : withYear ? fmtDateY.format(d) : fmtDate.format(d);
    g.fillText(label, Math.max(padL + 18, Math.min(W - padR - 18, xAt(i))), H - padB + 6);
  }

  // volume bars at the bottom of the main plot, behind the series
  if (ind.vol) {
    let maxV = 0;
    for (let i = iFirst; i <= iLast; i++) {
      const v = candles[i][5] || 0;
      if (v > maxV) maxV = v;
    }
    if (maxV > 0) {
      const volH = Math.max(24, plotH * 0.22);
      const yBase = padT + plotH;
      const bw = Math.max(1, Math.min(35, step * 0.6));
      g.save();
      g.beginPath();
      g.rect(padL, padT, plotW, plotH);
      g.clip();
      g.globalAlpha = 0.3;
      for (let i = iFirst; i <= iLast; i++) {
        const v = candles[i][5] || 0;
        const bh = (v / maxV) * volH;
        g.fillStyle = candles[i][4] >= candles[i][1] ? colUp : colDown;
        g.fillRect(xAt(i) - bw / 2, yBase - bh, bw, bh);
      }
      g.restore();
    }
  }

  // series (clipped to the plot so a zoomed window never bleeds out)
  g.save();
  g.beginPath();
  g.rect(padL, 0, plotW, H);
  g.clip();
  if (w.view.type === "candle") {
    const bw = Math.max(1, Math.min(41, step * 0.7));
    for (let i = iFirst; i <= iLast; i++) {
      const [, o, h, l, c] = candles[i];
      const upBar = c >= o;
      const col = upBar ? colUp : colDown;
      const x = xAt(i);
      g.strokeStyle = col;
      g.beginPath();
      g.moveTo(x, yAt(h));
      g.lineTo(x, yAt(l));
      g.stroke();
      const yO = yAt(o), yC = yAt(c);
      const top = Math.min(yO, yC);
      const hgt = Math.max(1, Math.abs(yO - yC));
      g.fillStyle = col;
      g.fillRect(x - bw / 2, top, bw, hgt);
    }
  } else {
    g.beginPath();
    for (let i = iFirst; i <= iLast; i++) {
      const x = xAt(i), y = yAt(candles[i][4]);
      if (i === iFirst) g.moveTo(x, y);
      else g.lineTo(x, y);
    }
    g.strokeStyle = colAccent;
    g.lineWidth = 1.6;
    g.stroke();
    // soft area fill under the line
    g.lineTo(xAt(iLast), padT + plotH);
    g.lineTo(xAt(iFirst), padT + plotH);
    g.closePath();
    g.globalAlpha = 0.12;
    g.fillStyle = colAccent;
    g.fill();
    g.globalAlpha = 1;
    g.lineWidth = 1;
  }
  g.restore();

  const closes = candles.map((c) => c[4]);

  // SMA overlays on the main plot; period labels go in the price gutter
  if (ind.sma) {
    const smas = [[50, colSma50], [100, colSma100], [200, colSma200]];
    const labels = [];
    g.save();
    g.beginPath();
    g.rect(padL, 0, plotW, H);
    g.clip();
    for (const [period, col] of smas) {
      const series = smaSeries(closes, period);
      g.beginPath();
      let started = false;
      for (let i = iFirst; i <= iLast; i++) {
        const v = series[i];
        if (v === null) { started = false; continue; }
        const x = xAt(i), y = yAt(v);
        if (!started) { g.moveTo(x, y); started = true; } else g.lineTo(x, y);
      }
      g.strokeStyle = col;
      g.lineWidth = 1.2;
      g.stroke();
      for (let i = iLast; i >= iFirst; i--) {
        if (series[i] === null) continue;
        const y = yAt(series[i]);
        if (y >= padT && y <= padT + plotH) labels.push([String(period), y, col]);
        break;
      }
    }
    g.restore();
    g.textAlign = "left";
    g.textBaseline = "middle";
    for (const [text, y, col] of labels) {
      g.fillStyle = col;
      g.fillText(text, W - padR + 6, y);
    }
  }

  // indicator panes below the main plot
  const paneFrame = (top, title) => {
    g.strokeStyle = colHair;
    g.lineWidth = 1;
    g.strokeRect(padL + 0.5, top + 0.5, plotW - 1, paneH - 1);
    g.fillStyle = colMuted;
    g.textAlign = "left";
    g.textBaseline = "top";
    g.fillText(title, padL + 4, top + 3);
  };
  let paneTop = padT + plotH + paneGap;
  const inWin = (s) => {
    for (let i = iFirst; i <= iLast; i++) if (s[i] !== null) return true;
    return false;
  };
  if (ind.rsi) {
    const rsi = rsiSeries(closes, 14);
    if (inWin(rsi)) {
      paneFrame(paneTop, "RSI(14)");
    const yR = (v) => paneTop + 12 + (1 - v / 100) * (paneH - 16);
    g.save();
    g.beginPath();
    g.rect(padL, paneTop, plotW, paneH);
    g.clip();
    // lighter band between the 30 and 70 levels
    const y70 = yR(70), y30 = yR(30);
    g.globalAlpha = 0.1;
    g.fillStyle = colText;
    g.fillRect(padL, y70, plotW, y30 - y70);
    g.globalAlpha = 1;
    // gradient fills: overbought above 70, oversold below 30. The gradient
    // spans each run's own extreme so shallow exceedances stay visible.
    const runFill = (cond, yBound, isOver, col) => {
      let run = null;
      const flush = () => {
        if (!run) return;
        const yFar = isOver
          ? Math.min(yR(run.max), yBound - 1)
          : Math.max(yR(run.min), yBound + 1);
        const grad = g.createLinearGradient(0, yFar, 0, yBound);
        grad.addColorStop(0, fadeColor(col, 0.5));
        grad.addColorStop(1, fadeColor(col, 0.03));
        g.fillStyle = grad;
        g.beginPath();
        g.moveTo(run.x0, yBound);
        for (const pt of run.pts) g.lineTo(pt[0], pt[1]);
        g.lineTo(run.x1, yBound);
        g.closePath();
        g.fill();
        run = null;
      };
      for (let i = iFirst; i <= iLast; i++) {
        const v = rsi[i];
        if (v === null || !cond(v)) { flush(); continue; }
        const x = xAt(i), y = yR(v);
        if (!run) run = { x0: x, x1: x, pts: [], max: v, min: v };
        run.x1 = x;
        run.max = Math.max(run.max, v);
        run.min = Math.min(run.min, v);
        run.pts.push([x, y]);
      }
      flush();
    };
    runFill((v) => v > 70, y70, true, colUp);
    runFill((v) => v < 30, y30, false, colDown);
    // dotted 30/70 levels
    g.setLineDash([1, 3]);
    g.strokeStyle = colMuted;
    g.lineWidth = 1;
    for (const lvl of [30, 70]) {
      const y = Math.round(yR(lvl)) + 0.5;
      g.beginPath();
      g.moveTo(padL, y);
      g.lineTo(W - padR, y);
      g.stroke();
    }
    g.setLineDash([]);
    g.beginPath();
    let started = false;
    for (let i = iFirst; i <= iLast; i++) {
      const v = rsi[i];
      if (v === null) { started = false; continue; }
      const x = xAt(i), y = yR(v);
      if (!started) { g.moveTo(x, y); started = true; } else g.lineTo(x, y);
    }
    g.strokeStyle = colUp;
    g.lineWidth = 1.4;
    g.stroke();
    g.restore();
    g.fillStyle = colMuted;
    g.textAlign = "left";
    g.textBaseline = "middle";
    g.fillText("70", W - padR + 6, yR(70));
    g.fillText("30", W - padR + 6, yR(30));
    paneTop += paneH + paneGap;
    }
  }
  if (ind.macd) {
    const m = macdSeries(closes);
    if (inWin(m.macd) || inWin(m.signal)) {
      paneFrame(paneTop, "MACD(12,26,9)");
    let maxAbs = 1e-9;
    for (let i = iFirst; i <= iLast; i++) {
      for (const v of [m.macd[i], m.signal[i]]) {
        if (v !== null && Math.abs(v) > maxAbs) maxAbs = Math.abs(v);
      }
    }
    const yM = (v) => paneTop + paneH / 2 - (v / maxAbs) * (paneH / 2 - 6);
    g.save();
    g.beginPath();
    g.rect(padL, paneTop, plotW, paneH);
    g.clip();
    g.strokeStyle = colHair;
    g.lineWidth = 1;
    const y0 = Math.round(yM(0)) + 0.5;
    g.beginPath();
    g.moveTo(padL, y0);
    g.lineTo(W - padR, y0);
    g.stroke();
    const bw = Math.max(1, Math.min(35, step * 0.6));
    g.globalAlpha = 0.5;
    for (let i = iFirst; i <= iLast; i++) {
      const mv = m.macd[i], sv = m.signal[i];
      if (mv === null || sv === null) continue;
      const hgv = mv - sv;
      g.fillStyle = hgv >= 0 ? colUp : colDown;
      const top = Math.min(y0, yM(hgv));
      g.fillRect(xAt(i) - bw / 2, top, bw, Math.max(1, Math.abs(y0 - yM(hgv))));
    }
    g.globalAlpha = 1;
    const line = (series, col) => {
      g.beginPath();
      let started = false;
      for (let i = iFirst; i <= iLast; i++) {
        const v = series[i];
        if (v === null) { started = false; continue; }
        const x = xAt(i), y = yM(v);
        if (!started) { g.moveTo(x, y); started = true; } else g.lineTo(x, y);
      }
      g.strokeStyle = col;
      g.lineWidth = 1.3;
      g.stroke();
    };
    line(m.macd, colSma100);
    line(m.signal, colSig);
    g.restore();
    g.fillStyle = colMuted;
    g.textAlign = "left";
    g.textBaseline = "middle";
    g.fillText(stockPrice(maxAbs), W - padR + 6, yM(maxAbs));
    g.fillText("0", W - padR + 6, yM(0));
    }
  }

  // last price dashed line + axis chip
  const last = candles[n - 1][4];
  const yLast = yAt(last);
  g.save();
  g.setLineDash([3, 3]);
  g.strokeStyle = colMuted;
  g.beginPath();
  g.moveTo(padL, yLast);
  g.lineTo(W - padR, yLast);
  g.stroke();
  g.restore();
  const chipText = stockPrice(last);
  const chipW = g.measureText(chipText).width + 10;
  g.fillStyle = colAccent;
  g.fillRect(W - padR + 2, yLast - 8, chipW, 16);
  g.fillStyle = css.getPropertyValue("--accent-ink").trim() || "#fff";
  g.textAlign = "left";
  g.textBaseline = "middle";
  g.fillText(chipText, W - padR + 7, yLast);

  // crosshair index, computed before the measure band so the summary box
  // can stack under the OHLC legend instead of colliding with it on narrow
  // screens (both used to share the top row).
  const rawIdx = w.drag && w.measure ? w.measure.b : w.hover;
  const idx = Math.max(iFirst, Math.min(iLast, rawIdx));
  const legendShown = idx >= 0 && idx < n;

  // measure band
  if (w.measure && w.measure.a !== w.measure.b) {
    const a = Math.min(w.measure.a, w.measure.b);
    const b = Math.max(w.measure.a, w.measure.b);
    const x0 = xAt(a) - step / 2, x1 = xAt(b) + step / 2;
    g.save();
    g.beginPath();
    g.rect(padL, 0, plotW, H);
    g.clip();
    g.globalAlpha = 0.12;
    g.fillStyle = colAccent;
    g.fillRect(x0, padT, x1 - x0, plotH + panesH);
    g.globalAlpha = 1;
    g.strokeStyle = colAccent;
    g.strokeRect(x0 + 0.5, padT + 0.5, x1 - x0 - 1, plotH + panesH - 1);
    g.restore();

    const ca = candles[a], cb = candles[b];
    const dPrice = cb[4] - ca[4];
    const dPct = ca[4] ? (dPrice / ca[4]) * 100 : 0;
    const secs = Math.abs(cb[0] - ca[0]);
    const sign = dPrice >= 0 ? "+" : "";
    const label = sign + stockPrice(dPrice) + " (" + sign + dPct.toFixed(2) + "%) · " + (b - a) + " bars · " + stockDur(secs);
    g.textAlign = "left";
    g.textBaseline = "middle";
    const tw = g.measureText(label).width + 14;
    const lx = Math.max(padL, Math.min(W - padR - tw, (x0 + x1) / 2 - tw / 2));
    const ly = legendShown ? padT : 4; // below the legend row when it is shown
    g.fillStyle = colSurface;
    g.strokeStyle = colAccent;
    g.beginPath();
    g.roundRect(lx, ly, tw, 18, 4);
    g.fill();
    g.stroke();
    g.fillStyle = dPrice >= 0 ? colUp : colDown;
    g.fillText(label, lx + 7, ly + 9);
  }

  // crosshair + OHLC legend
  if (legendShown) {
    const [, o, h, l, c] = candles[idx];
    const x = xAt(idx), y = yAt(c);
    g.save();
    g.setLineDash([4, 4]);
    g.strokeStyle = colMuted;
    g.beginPath();
    g.moveTo(x, padT);
    g.lineTo(x, H - padB);
    g.moveTo(padL, y);
    g.lineTo(W - padR, y);
    g.stroke();
    g.restore();
    // price chip at the crosshair
    const pt = stockPrice(c);
    const pw = g.measureText(pt).width + 10;
    g.fillStyle = colText;
    g.fillRect(W - padR + 2, y - 8, pw, 16);
    g.fillStyle = colSurface;
    g.textAlign = "left";
    g.fillText(pt, W - padR + 7, y);

    const prev = idx > 0 ? candles[idx - 1][4] : o;
    const dp = prev ? ((c - prev) / prev) * 100 : 0;
    const d = new Date(candles[idx][0] * 1000);
    const when = intraday
      ? fmtTime.format(d)
      : fmtDate.format(d) + (withYear ? " " + d.getFullYear() : "");
    g.fillStyle = colText;
    g.textBaseline = "middle";
    g.fillText(
      w.ticker + " · " + when +
      "  O " + stockPrice(o) + "  H " + stockPrice(h) +
      "  L " + stockPrice(l) + "  C " + stockPrice(c) +
      "  " + (dp >= 0 ? "+" : "") + dp.toFixed(2) + "%",
      padL, 13
    );

    // date (plus the time when the bars are finer than weekly) on the time
    // axis, right under the crosshair
    const gapDays = visCount > 1
      ? (candles[iLast][0] - candles[iFirst][0]) / 86400 / (visCount - 1)
      : 0;
    const axisWhen = gapDays > 0 && gapDays < 5
      ? fmtDateTime.format(d)
      : withYear ? fmtDateY.format(d) : fmtDate.format(d);
    const aw = g.measureText(axisWhen).width + 12;
    const ax = Math.max(padL, Math.min(W - padR - aw, x - aw / 2));
    g.fillStyle = colText;
    g.beginPath();
    g.roundRect(ax, H - padB + 2, aw, 16, 4);
    g.fill();
    g.fillStyle = colSurface;
    g.textAlign = "center";
    g.textBaseline = "middle";
    g.fillText(axisWhen, ax + aw / 2, H - padB + 10);
  }

  // toolbar state reflects the widget
  for (const b of w.el.querySelectorAll(".stock-range")) {
    b.classList.toggle("active", b.dataset.range === w.view.range);
  }
  const typeBtn = w.el.querySelector(".stock-type");
  if (typeBtn) typeBtn.textContent = w.view.type === "line" ? "candlesticks" : "line";
  const hintEl = w.el.querySelector(".stock-hint");
  if (hintEl) {
    hintEl.textContent = w.zoom
      ? "drag to measure · shift-drag pans · double-click resets"
      : "drag to measure · scroll to zoom";
  }
}

// ------------------------------------------------------- weather widget

// The weather_forecast tool renders an interactive forecast widget. The
// trigger is a fenced block in the answer:
//
//     ```weather
//     Dublin
//     ```
//
// like the stock chart: the model learns this from the tool description, and
// the tool activity is only a fallback for answers where the model called the
// tool but forgot the fence. The widget serves itself from /api/weather
// (Open-Meteo + NOAA space weather) and offers today / this week / next
// 10-days views plus tiles for humidity, wind, pressure, visibility,
// precipitation, sun position, air quality and space weather.

const WEATHER_VIEWS = [["today", "Today"], ["week", "This week"], ["10d", "10 days"]];

const weatherWidgets = new Map(); // message uid + ":" + place -> widget

// WMO weather interpretation codes -> [description, emoji]
const WEATHER_CODES = {
  0: ["Clear sky", "☀️"], 1: ["Mainly clear", "🌤️"], 2: ["Partly cloudy", "⛅"], 3: ["Overcast", "☁️"],
  45: ["Fog", "🌫️"], 48: ["Rime fog", "🌫️"],
  51: ["Light drizzle", "🌦️"], 53: ["Drizzle", "🌦️"], 55: ["Dense drizzle", "🌧️"],
  56: ["Freezing drizzle", "🌧️"], 57: ["Dense freezing drizzle", "🌧️"],
  61: ["Light rain", "🌦️"], 63: ["Rain", "🌧️"], 65: ["Heavy rain", "🌧️"],
  66: ["Freezing rain", "🌧️"], 67: ["Heavy freezing rain", "🌧️"],
  71: ["Light snow", "🌨️"], 73: ["Snow", "🌨️"], 75: ["Heavy snow", "❄️"], 77: ["Snow grains", "🌨️"],
  80: ["Light showers", "🌦️"], 81: ["Showers", "🌧️"], 82: ["Heavy showers", "🌧️"],
  85: ["Snow showers", "🌨️"], 86: ["Heavy snow showers", "❄️"],
  95: ["Thunderstorm", "⛈️"], 96: ["Thunderstorm, hail", "⛈️"], 99: ["Thunderstorm, heavy hail", "⛈️"],
};

function weatherCodeInfo(code) {
  return WEATHER_CODES[code] || ["Unknown", "❔"];
}

function windCardinalJs(deg) {
  const dirs = ["N", "NNE", "NE", "ENE", "E", "ESE", "SE", "SSE",
    "S", "SSW", "SW", "WSW", "W", "WNW", "NW", "NNW"];
  return dirs[Math.round((((deg % 360) + 360) % 360) / 22.5) % 16];
}

function wnum(o, k) {
  const v = o && o[k];
  return typeof v === "number" ? v : 0;
}

// Parses a ```weather fence: the first line is the place name.
function weatherSpec(b) {
  if ((b.lang || "").toLowerCase() !== "weather") return null;
  const line = (b.code || "").trim().split("\n")[0].trim();
  if (!line || line.length > 60) return null;
  return { place: line };
}

// Places already covered by a fence in the answer; the activity fallback
// must not render a second widget for them.
function weatherFencePlaces(content) {
  const set = new Set();
  const re = /```weather[^\n]*\n([\s\S]*?)(?:```|$)/gi;
  let m;
  while ((m = re.exec(content || ""))) {
    const p = (m[1] || "").trim().split("\n")[0].trim();
    if (p) set.add(p.toLowerCase());
  }
  return set;
}

// Mounts the widgets for every weather fence inside root. Cached widgets
// are moved, not rebuilt, so an open widget survives re-renders.
function mountWeatherEmbeds(root, m) {
  if (!root) return;
  for (const embed of root.querySelectorAll(".weather-embed")) {
    const place = embed.dataset.place || "";
    if (!place) continue;
    const key = msgUid(m) + ":" + place;
    let w = weatherWidgets.get(key);
    if (!w) {
      w = createWeatherWidget(place, m);
      weatherWidgets.set(key, w);
    }
    w.msg = m;
    embed.replaceWith(w.el);
  }
}

// Fallback trigger: a weather_forecast tool call whose place is not already
// fenced in the answer. Used once its result arrived.
function weatherActivity(m) {
  if (!m.activity) return null;
  const fenced = weatherFencePlaces(messageView(m).content);
  for (const a of m.activity) {
    if (a.name === "weather_forecast" && a.args && a.args.place && a.result) {
      const p = String(a.args.place).toLowerCase();
      if (!fenced.has(p)) return a;
    }
  }
  return null;
}

function weatherWidgetFor(m) {
  const a = weatherActivity(m);
  if (!a) return null;
  const place = String(a.args.place);
  const key = msgUid(m) + ":" + place;
  let w = weatherWidgets.get(key);
  if (!w) {
    w = createWeatherWidget(place, m);
    weatherWidgets.set(key, w);
  }
  return w.el;
}

function weatherSaveView(w) {
  if (w.msg) {
    w.msg.weatherViews = w.msg.weatherViews || {};
    w.msg.weatherViews[w.place] = w.view;
    persist();
  }
}

function createWeatherWidget(place, msg) {
  const saved = (msg && msg.weatherViews && msg.weatherViews[place]) || "";
  const w = {
    place, msg,
    view: WEATHER_VIEWS.some(([v]) => v === saved) ? saved : "today",
    data: null, loadId: 0, err: "", hover: -1,
    canvas: null, geom: null,
  };

  const el = document.createElement("div");
  el.className = "weather-widget";

  const head = document.createElement("div");
  head.className = "weather-head";
  const iconEl = document.createElement("span");
  iconEl.className = "weather-icon";
  iconEl.textContent = "⛅";
  const placeEl = document.createElement("span");
  placeEl.className = "weather-place";
  placeEl.textContent = place;
  const tempEl = document.createElement("span");
  tempEl.className = "weather-temp";
  const descEl = document.createElement("span");
  descEl.className = "weather-desc";
  head.append(iconEl, placeEl, tempEl, descEl);

  const bar = document.createElement("div");
  bar.className = "weather-bar";
  const views = document.createElement("div");
  views.className = "weather-views";
  for (const [val, label] of WEATHER_VIEWS) {
    const b = document.createElement("button");
    b.type = "button";
    b.className = "weather-view";
    b.textContent = label;
    b.dataset.view = val;
    b.addEventListener("click", () => {
      if (w.view === val) return;
      w.view = val;
      w.hover = -1;
      weatherSaveView(w);
      renderWeatherBody(w);
    });
    views.appendChild(b);
  }
  bar.appendChild(views);

  const body = document.createElement("div");
  body.className = "weather-body";

  el.append(head, bar, body);
  w.el = el;
  w.head = { icon: iconEl, place: placeEl, temp: tempEl, desc: descEl };
  w.body = body;

  w.redraw = () => {
    if (w.canvas) drawWeather(w);
  };

  // keep the canvas crisp on resize; coalesce with rAF
  let roQueued = false;
  if (typeof ResizeObserver !== "undefined") {
    const ro = new ResizeObserver(() => {
      if (roQueued) return;
      roQueued = true;
      requestAnimationFrame(() => {
        roQueued = false;
        if (w.canvas) drawWeather(w);
      });
    });
    ro.observe(el);
  }

  weatherLoad(w);
  return w;
}

async function weatherLoad(w) {
  const id = ++w.loadId;
  w.err = "";
  try {
    const res = await fetch("/api/weather?place=" + encodeURIComponent(w.place));
    if (!res.ok) throw new Error("HTTP " + res.status);
    const data = await res.json();
    if (id !== w.loadId) return;
    w.data = data;
    const cur = data.current || {};
    const [desc, icon] = weatherCodeInfo(cur.weather_code != null ? Math.round(cur.weather_code) : 0);
    w.head.icon.textContent = icon;
    w.head.place.textContent = data.place + (data.country ? " · " + data.country : "");
    w.head.temp.textContent = Math.round(wnum(cur, "temperature_2m")) + "°C";
    const when = String(data.localTime || "").slice(11);
    w.head.desc.textContent = desc + (when ? " · " + when + " local" : "");
  } catch (err) {
    if (id !== w.loadId) return;
    w.err = err.message || String(err);
  }
  renderWeatherBody(w);
}

function renderWeatherBody(w) {
  const body = w.body;
  body.innerHTML = "";
  w.canvas = null;
  w.geom = null;

  for (const b of w.el.querySelectorAll(".weather-view")) {
    b.classList.toggle("active", b.dataset.view === w.view);
  }

  if (w.err && !w.data) {
    const e = document.createElement("div");
    e.className = "weather-err";
    e.textContent = w.place + ": " + w.err;
    body.appendChild(e);
    return;
  }
  if (!w.data) {
    const l = document.createElement("div");
    l.className = "weather-loading";
    l.textContent = "loading weather for " + w.place + "…";
    body.appendChild(l);
    return;
  }

  if (w.view === "today") {
    const wrap = document.createElement("div");
    wrap.className = "weather-canvas-wrap";
    const cv = document.createElement("canvas");
    cv.className = "weather-canvas";
    wrap.appendChild(cv);
    body.appendChild(wrap);
    w.canvas = cv;
    cv.addEventListener("pointermove", (e) => {
      if (!w.geom) return;
      w.hover = w.geom.idxAt(e.offsetX);
      drawWeather(w);
    });
    cv.addEventListener("pointerleave", () => {
      w.hover = -1;
      drawWeather(w);
    });
    requestAnimationFrame(() => drawWeather(w));
  } else {
    const days = document.createElement("div");
    days.className = "weather-days";
    const list = (w.data.daily || []).slice(0, w.view === "week" ? 7 : 10);
    list.forEach((row, i) => days.appendChild(weatherDayRow(w, row, i)));
    body.appendChild(days);
  }

  body.appendChild(weatherTiles(w, w.data));
}

function weatherDayRow(w, row, idx) {
  const el = document.createElement("div");
  el.className = "weather-day";
  const when = document.createElement("span");
  when.className = "weather-day-when";
  when.textContent = idx === 0 ? "Today" : idx === 1 ? "Tomorrow" :
    new Date(row.date + "T00:00:00").toLocaleDateString(undefined, { weekday: "short", month: "short", day: "numeric" });
  const cond = document.createElement("span");
  cond.className = "weather-day-cond";
  cond.textContent = (row.icon || "") + " " + (row.desc || "");
  const precip = document.createElement("span");
  precip.className = "weather-day-precip";
  precip.textContent = "💧 " + (row.precipProb != null ? row.precipProb + "%" : "–");
  const wind = document.createElement("span");
  wind.className = "weather-day-wind";
  wind.textContent = "💨 " + Math.round(wnum(row, "windMax")) + " km/h";
  const temps = document.createElement("span");
  temps.className = "weather-day-temps";
  temps.textContent = Math.round(wnum(row, "tmin")) + "–" + Math.round(wnum(row, "tmax")) + "°C";
  el.append(when, cond, precip, wind, temps);
  return el;
}

function weatherTiles(w, d) {
  const grid = document.createElement("div");
  grid.className = "weather-tiles";
  const cur = d.current || {};
  const sun = d.sun || {};
  const air = d.air || null;
  const space = d.space || null;
  const today = (d.daily || [])[0] || {};
  const tile = (label, main, sub) => {
    const t = document.createElement("div");
    t.className = "weather-tile";
    const l = document.createElement("span");
    l.className = "weather-tile-label";
    l.textContent = label;
    const m = document.createElement("span");
    m.className = "weather-tile-main";
    m.textContent = main;
    t.append(l, m);
    if (sub) {
      const s = document.createElement("span");
      s.className = "weather-tile-sub";
      s.textContent = sub;
      t.appendChild(s);
    }
    grid.appendChild(t);
  };
  tile("humidity", Math.round(wnum(cur, "relative_humidity_2m")) + "%");
  tile("wind", Math.round(wnum(cur, "wind_speed_10m")) + " km/h " + windCardinalJs(wnum(cur, "wind_direction_10m")),
    "gusts " + Math.round(wnum(cur, "wind_gusts_10m")) + " km/h");
  tile("pressure", Math.round(wnum(cur, "pressure_msl")) + " hPa");
  tile("visibility", (wnum(cur, "visibility") / 1000).toFixed(1) + " km");
  tile("precipitation", wnum(cur, "precipitation").toFixed(1) + " mm now");
  tile("cloud", Math.round(wnum(cur, "cloud_cover")) + "%");
  tile("UV", Math.round(wnum(today, "uvMax")) + " max today");
  tile("sun", "↑ " + String(sun.sunrise || "?").slice(11) + "  ↓ " + String(sun.sunset || "?").slice(11),
    "alt " + wnum(sun, "altitude") + "° · az " + Math.round(wnum(sun, "azimuth")) + "°");
  tile("air quality", air ? "AQI " + Math.round(wnum(air, "aqi")) : "n/a",
    air ? "pm2.5 " + wnum(air, "pm25") + " · pm10 " + wnum(air, "pm10") + " · O₃ " + Math.round(wnum(air, "ozone")) : "");
  tile("space weather", space && space.kp != null ? "Kp " + space.kp : "n/a",
    space && space.wind != null ? "solar wind " + Math.round(space.wind) + " km/s" : "");
  return grid;
}

// today's hourly temperature line with precipitation-probability bars
function drawWeather(w) {
  const cv = w.canvas;
  if (!cv || !cv.parentElement || !w.data) return;
  const wrap = cv.parentElement;
  const css = getComputedStyle(document.documentElement);
  const colText = css.getPropertyValue("--text").trim() || "#ddd";
  const colMuted = css.getPropertyValue("--text-muted").trim() || "#999";
  const colAccent = css.getPropertyValue("--accent").trim() || "#48f";

  const dpr = window.devicePixelRatio || 1;
  const W = Math.max(200, wrap.clientWidth);
  const H = 170;
  cv.width = Math.round(W * dpr);
  cv.height = Math.round(H * dpr);
  cv.style.width = W + "px";
  cv.style.height = H + "px";
  const g = cv.getContext("2d");
  g.setTransform(dpr, 0, 0, dpr, 0, 0);
  g.font = "11px ui-sans-serif, system-ui, sans-serif";

  // hourly times are local ("YYYY-MM-DDTHH:00"); keep today's day only
  const today = (w.data.daily || [])[0] ? w.data.daily[0].date : "";
  const hours = (w.data.hourly || []).filter((h) => !today || String(h.time).slice(0, 10) === today);
  const n = hours.length;
  if (!n) {
    g.fillStyle = colMuted;
    g.fillText("no hourly data for today", 12, 24);
    return;
  }

  const padL = 10, padR = 40, padT = 24, padB = 22;
  const plotW = W - padL - padR;
  const plotH = H - padT - padB;
  let lo = Infinity, hi = -Infinity;
  for (const h of hours) {
    if (h.temp > hi) hi = h.temp;
    if (h.temp < lo) lo = h.temp;
  }
  if (hi === lo) { hi += 1; lo -= 1; }
  const pad = (hi - lo) * 0.12;
  hi += pad;
  lo -= pad;
  const step = plotW / n;
  const xAt = (i) => padL + (i + 0.5) * step;
  const yAt = (t) => padT + ((hi - t) / (hi - lo)) * plotH;

  // precipitation probability bars
  const bw = Math.max(1, step * 0.35);
  g.fillStyle = colAccent;
  for (let i = 0; i < n; i++) {
    const p = Math.max(0, Math.min(100, wnum(hours[i], "precipProb")));
    if (p <= 0) continue;
    const bh = (p / 100) * plotH * 0.5;
    g.globalAlpha = 0.25;
    g.fillRect(xAt(i) - bw / 2, padT + plotH - bh, bw, bh);
  }
  g.globalAlpha = 1;

  // temperature line + soft fill
  g.beginPath();
  for (let i = 0; i < n; i++) {
    const x = xAt(i), y = yAt(hours[i].temp);
    if (i === 0) g.moveTo(x, y);
    else g.lineTo(x, y);
  }
  g.strokeStyle = colAccent;
  g.lineWidth = 1.6;
  g.stroke();
  g.lineTo(xAt(n - 1), padT + plotH);
  g.lineTo(xAt(0), padT + plotH);
  g.closePath();
  g.globalAlpha = 0.1;
  g.fillStyle = colAccent;
  g.fill();
  g.globalAlpha = 1;
  g.lineWidth = 1;

  // hour labels every 3h + temperature scale
  g.fillStyle = colMuted;
  g.textAlign = "center";
  g.textBaseline = "top";
  for (let i = 0; i < n; i += 3) {
    g.fillText(String(hours[i].time).slice(11, 16), xAt(i), H - padB + 6);
  }
  g.textAlign = "left";
  g.textBaseline = "middle";
  for (let k = 0; k <= 2; k++) {
    const t = lo + ((hi - lo) * k) / 2;
    g.fillText(Math.round(t) + "°", W - padR + 6, yAt(t));
  }

  w.geom = {
    n,
    idxAt: (px) => Math.max(0, Math.min(n - 1, Math.round((px - padL) / step - 0.5))),
  };

  // hover crosshair + legend
  if (w.hover >= 0 && w.hover < n) {
    const h = hours[w.hover];
    const x = xAt(w.hover), y = yAt(h.temp);
    g.save();
    g.setLineDash([4, 4]);
    g.strokeStyle = colMuted;
    g.beginPath();
    g.moveTo(x, padT);
    g.lineTo(x, padT + plotH);
    g.stroke();
    g.restore();
    g.fillStyle = colText;
    g.textAlign = "left";
    g.textBaseline = "middle";
    g.fillText(
      String(h.time).slice(11) + " · " + Math.round(h.temp) + "°C · precip " +
      Math.round(wnum(h, "precipProb")) + "% · wind " + Math.round(h.wind) + " km/h " +
      windCardinalJs(h.windDir) + " · humidity " + Math.round(wnum(h, "humidity")) + "%",
      padL, 12
    );
  }
}

// ---------------------------------------------------------------------------
// Product search widget: shops, reviews and YouTube video reviews behind a
// ```product fence, fed by GET /api/product (agent-search per-shop queries).
// ---------------------------------------------------------------------------

const PRODUCT_VIEWS = [["shops", "Shops"], ["reviews", "Reviews"], ["videos", "Videos"]];

const productWidgets = new Map(); // message uid + ":" + query -> widget

// Parses a ```product fence: the first line is the product query.
function productSpec(b) {
  if ((b.lang || "").toLowerCase() !== "product") return null;
  const line = (b.code || "").trim().split("\n")[0].trim();
  if (!line || line.length > 80) return null;
  return { query: line };
}

// Queries already covered by a fence in the answer; the activity fallback
// must not render a second widget for them.
function productFenceQueries(content) {
  const set = new Set();
  const re = /```product[^\n]*\n([\s\S]*?)(?:```|$)/gi;
  let m;
  while ((m = re.exec(content || ""))) {
    const q = (m[1] || "").trim().split("\n")[0].trim();
    if (q) set.add(q.toLowerCase());
  }
  return set;
}

// Mounts the widgets for every product fence inside root. Cached widgets
// are moved, not rebuilt, so an open widget survives re-renders.
function mountProductEmbeds(root, m) {
  if (!root) return;
  for (const embed of root.querySelectorAll(".product-embed")) {
    const query = embed.dataset.query || "";
    if (!query) continue;
    const key = msgUid(m) + ":" + query;
    let w = productWidgets.get(key);
    if (!w) {
      w = createProductWidget(query, m);
      productWidgets.set(key, w);
    }
    w.msg = m;
    embed.replaceWith(w.el);
  }
}

// Fallback trigger: a product_search tool call whose query is not already
// fenced in the answer. Used once its result arrived.
function productActivity(m) {
  if (!m.activity) return null;
  const fenced = productFenceQueries(messageView(m).content);
  for (const a of m.activity) {
    if (a.name === "product_search" && a.args && a.args.query && a.result) {
      const q = String(a.args.query).toLowerCase();
      if (!fenced.has(q)) return a;
    }
  }
  return null;
}

function productWidgetFor(m) {
  const a = productActivity(m);
  if (!a) return null;
  const query = String(a.args.query);
  const key = msgUid(m) + ":" + query;
  let w = productWidgets.get(key);
  if (!w) {
    w = createProductWidget(query, m);
    productWidgets.set(key, w);
  }
  return w.el;
}

function productSaveView(w) {
  if (w.msg) {
    w.msg.productViews = w.msg.productViews || {};
    w.msg.productViews[w.query] = w.view;
    persist();
  }
}

// YouTube thumbnail for a watch/shorts/share URL, empty when unparseable.
function youtubeThumb(url) {
  const m = /(?:v=|youtu\.be\/|\/shorts\/)([\w-]{6,})/.exec(url || "");
  return m ? "https://img.youtube.com/vi/" + m[1] + "/mqdefault.jpg" : "";
}

function hostOf(url) {
  try {
    return new URL(url).hostname.replace(/^www\./, "");
  } catch (_e) {
    return "";
  }
}

function createProductWidget(query, msg) {
  const saved = (msg && msg.productViews && msg.productViews[query]) || "";
  const w = {
    query, msg,
    view: PRODUCT_VIEWS.some(([v]) => v === saved) ? saved : "shops",
    data: null, loadId: 0, err: "",
  };

  const el = document.createElement("div");
  el.className = "product-widget";

  const head = document.createElement("div");
  head.className = "product-head";
  const iconEl = document.createElement("span");
  iconEl.className = "product-icon";
  iconEl.textContent = "🛍️";
  const queryEl = document.createElement("span");
  queryEl.className = "product-query";
  queryEl.textContent = query;
  const countEl = document.createElement("span");
  countEl.className = "product-count";
  head.append(iconEl, queryEl, countEl);

  const bar = document.createElement("div");
  bar.className = "product-bar";
  const views = document.createElement("div");
  views.className = "product-views";
  for (const [val, label] of PRODUCT_VIEWS) {
    const b = document.createElement("button");
    b.type = "button";
    b.className = "product-view";
    b.textContent = label;
    b.dataset.view = val;
    b.addEventListener("click", () => {
      if (w.view === val) return;
      w.view = val;
      productSaveView(w);
      renderProductBody(w);
    });
    views.appendChild(b);
  }
  bar.appendChild(views);

  const body = document.createElement("div");
  body.className = "product-body";

  el.append(head, bar, body);
  w.el = el;
  w.head = { query: queryEl, count: countEl };
  w.body = body;

  productLoad(w);
  return w;
}

async function productLoad(w) {
  const id = ++w.loadId;
  w.err = "";
  try {
    const res = await fetch("/api/product?q=" + encodeURIComponent(w.query));
    if (!res.ok) throw new Error("HTTP " + res.status);
    const data = await res.json();
    if (id !== w.loadId) return;
    w.data = data;
  } catch (err) {
    if (id !== w.loadId) return;
    w.err = err.message || String(err);
  }
  renderProductBody(w);
}

function productRowEl(w, row, kind) {
  const rowEl = document.createElement("div");
  rowEl.className = "product-row";

  if (kind === "shops") {
    const badge = document.createElement("span");
    badge.className = "product-shop";
    badge.textContent = row.shop || "";
    rowEl.appendChild(badge);
  }

  if (kind === "videos") {
    const thumb = youtubeThumb(row.url);
    if (thumb) {
      const img = document.createElement("img");
      img.className = "product-thumb";
      img.src = thumb;
      img.alt = "";
      img.loading = "lazy";
      rowEl.appendChild(img);
    }
  }

  const link = document.createElement("a");
  link.className = "product-title";
  link.href = row.url;
  link.target = "_blank";
  link.rel = "noopener";
  link.textContent = row.title || row.url;
  rowEl.appendChild(link);

  const snippet = kind === "shops" ? row.snippet : (kind === "reviews" ? row.snippet : "");
  if (snippet) {
    const sn = document.createElement("div");
    sn.className = "product-snippet";
    sn.textContent = snippet;
    rowEl.appendChild(sn);
  }
  if (kind === "reviews") {
    const host = document.createElement("span");
    host.className = "product-host";
    host.textContent = hostOf(row.url);
    rowEl.appendChild(host);
  }
  return rowEl;
}

function renderProductBody(w) {
  const body = w.body;
  body.innerHTML = "";

  for (const b of w.el.querySelectorAll(".product-view")) {
    b.classList.toggle("active", b.dataset.view === w.view);
  }

  if (w.err && !w.data) {
    const e = document.createElement("div");
    e.className = "product-err";
    e.textContent = w.query + ": " + w.err;
    body.appendChild(e);
    return;
  }
  if (!w.data) {
    const l = document.createElement("div");
    l.className = "product-loading";
    l.textContent = "searching shops for " + w.query + "…";
    body.appendChild(l);
    return;
  }

  const counts = {
    shops: (w.data.offers || []).length,
    reviews: (w.data.reviews || []).length,
    videos: (w.data.videos || []).length,
  };
  w.head.count.textContent =
    counts.shops + " offers · " + counts.reviews + " reviews · " + counts.videos + " videos";

  if (w.view === "shops" && !counts.shops) {
    // no listings came back: offer a direct link per configured shop
    for (const shop of w.data.shops || []) {
      const rowEl = document.createElement("div");
      rowEl.className = "product-row";
      const badge = document.createElement("span");
      badge.className = "product-shop";
      badge.textContent = shop;
      const link = document.createElement("a");
      link.className = "product-title";
      link.href = "https://" + shop + "/";
      link.target = "_blank";
      link.rel = "noopener";
      link.textContent = "open " + shop;
      rowEl.append(badge, link);
      body.appendChild(rowEl);
    }
    return;
  }

  const rows = w.view === "shops" ? (w.data.offers || [])
    : w.view === "reviews" ? (w.data.reviews || [])
    : (w.data.videos || []);
  if (!rows.length) {
    const e = document.createElement("div");
    e.className = "product-loading";
    e.textContent = "nothing found in " + w.view + " for " + w.query + "…";
    body.appendChild(e);
    return;
  }
  const list = document.createElement("div");
  list.className = "product-list";
  for (const row of rows) list.appendChild(productRowEl(w, row, w.view));
  body.appendChild(list);
}

// ------------------------------------------------------------- checklists

// A ```checklist fence turns its body lines into a tickable list; the checked
// state persists per message, like the widget view state does.
function checklistSpec(b) {
  if ((b.lang || "").toLowerCase() !== "checklist") return null;
  const items = (b.code || "")
    .split("\n")
    .map((l) => l.replace(/^\s*(?:[-*+]|\d+[.)])\s+/, "").trim())
    .filter((l) => l);
  if (!items.length) return null;
  return { items: items.slice(0, 40) };
}

const checklistWidgets = new Map();

function createChecklistWidget(m, items) {
  const el = document.createElement("div");
  el.className = "check-widget";
  const head = document.createElement("div");
  head.className = "check-head";
  const title = document.createElement("span");
  title.className = "check-title";
  title.textContent = "Checklist";
  const clear = document.createElement("button");
  clear.type = "button";
  clear.className = "check-clear";
  head.append(title, clear);
  const list = document.createElement("div");
  list.className = "check-list";
  el.append(head, list);

  const w = { el, msg: m };
  if (!Array.isArray(m.checkState) || m.checkState.length !== items.length) {
    m.checkState = items.map(() => false);
  }
  const render = () => {
    list.innerHTML = "";
    items.forEach((item, i) => {
      const row = document.createElement("label");
      row.className = "check-row" + (m.checkState[i] ? " done" : "");
      const cb = document.createElement("input");
      cb.type = "checkbox";
      cb.checked = !!m.checkState[i];
      cb.addEventListener("change", () => {
        m.checkState[i] = cb.checked;
        persist();
        render();
      });
      const span = document.createElement("span");
      span.textContent = item;
      row.append(cb, span);
      list.appendChild(row);
    });
    const any = m.checkState.some(Boolean);
    clear.textContent = any ? "clear checked" : "nothing checked";
    clear.disabled = !any;
  };
  clear.addEventListener("click", () => {
    m.checkState = items.map(() => false);
    persist();
    render();
  });
  render();
  return w;
}

function mountChecklists(root, m) {
  if (!root) return;
  for (const embed of root.querySelectorAll(".checklist-embed")) {
    const items = (embed.dataset.items || "").split("\n").filter(Boolean);
    if (!items.length) continue;
    const key = msgUid(m) + ":check";
    let w = checklistWidgets.get(key);
    if (!w) {
      w = createChecklistWidget(m, items);
      checklistWidgets.set(key, w);
    }
    w.msg = m;
    embed.replaceWith(w.el);
  }
}

// ---------------------------------------------------------------- mermaid

// Diagram fences render through mermaid (loaded from a CDN in index.html).
// Renders are cached per source so streaming re-renders do not re-parse on
// every tick; applyTheme bumps the stamp and clears the cache so diagrams
// pick up the new colors.
const mermaidCache = new Map();
let mermaidStamp = 0;

function cssVar(name) {
  return getComputedStyle(document.documentElement).getPropertyValue(name).trim();
}

// Mermaid's color parser only understands hex/rgb/hsl, while the app themes
// with oklch; convert oklch(l c h [alpha]) to hex by hand so initialize()
// does not throw on every theme variable.
function oklchToHex(input) {
  const m = /^oklch\(\s*([\d.]+)\s+([\d.]+)\s+([\d.]+)(?:\s*\/\s*([\d.%]+))?\s*\)$/.exec(input || "");
  if (!m) return input;
  const L = parseFloat(m[1]);
  const C = parseFloat(m[2]);
  const H = parseFloat(m[3]);
  const alpha = m[4] ? (m[4].endsWith("%") ? parseFloat(m[4]) / 100 : parseFloat(m[4])) : 1;
  const hRad = (H * Math.PI) / 180;
  const a = C * Math.cos(hRad);
  const b = C * Math.sin(hRad);
  const l_ = L + 0.3963377774 * a + 0.2158037573 * b;
  const m_ = L - 0.1055613458 * a - 0.0638541728 * b;
  const s_ = L - 0.0894841775 * a - 1.2914855480 * b;
  const l3 = l_ * l_ * l_;
  const m3 = m_ * m_ * m_;
  const s3 = s_ * s_ * s_;
  const lin = [
    4.0767416621 * l3 - 3.3077115913 * m3 + 0.2309699292 * s3,
    -1.2684380046 * l3 + 2.6097574011 * m3 - 0.3413193965 * s3,
    -0.0041960863 * l3 - 0.7034186147 * m3 + 1.7076147010 * s3,
  ];
  const gamma = (v) => {
    v = Math.min(1, Math.max(0, v));
    return v <= 0.0031308 ? 12.92 * v : 1.055 * Math.pow(v, 1 / 2.4) - 0.055;
  };
  const byte = (v) => Math.round(gamma(v) * 255).toString(16).padStart(2, "0");
  const hex = "#" + byte(lin[0]) + byte(lin[1]) + byte(lin[2]);
  return alpha < 1 ? hex + byte(alpha) : hex;
}

function mermaidColor(name) {
  return oklchToHex(cssVar(name));
}

function mermaidTheme() {
  if (!window.mermaid) return;
  try {
    window.mermaid.initialize({
      startOnLoad: false,
      theme: "base",
      themeVariables: {
        background: mermaidColor("--surface"),
        primaryColor: mermaidColor("--surface"),
        primaryBorderColor: mermaidColor("--hairline"),
        primaryTextColor: mermaidColor("--text"),
        secondaryColor: mermaidColor("--code-bg"),
        tertiaryColor: mermaidColor("--code-bg"),
        lineColor: mermaidColor("--accent"),
        textColor: mermaidColor("--text"),
      },
    });
  } catch (_e) {
    // an unparseable theme variable must not kill init(): fall back to a
    // stock dark theme and keep the diagram working
    window.mermaid.initialize({ startOnLoad: false, theme: "dark" });
  }
}

function mountMermaid(root) {
  if (!root || !window.mermaid) return;
  for (const el of root.querySelectorAll(".mermaid-embed")) {
    const code = el.dataset.code || el.textContent;
    if (el.dataset.mermaid === String(mermaidStamp)) continue;
    const cached = mermaidCache.get(code);
    if (cached) {
      el.innerHTML = cached;
    } else {
      el.textContent = code;
      try {
        const p = window.mermaid.run({ nodes: [el] });
        if (p && p.then) {
          p.then(() => mermaidCache.set(code, el.innerHTML)).catch(() => {});
        } else {
          mermaidCache.set(code, el.innerHTML);
        }
      } catch (e) {
        // keep the source text as a readable fallback
      }
    }
    el.dataset.mermaid = String(mermaidStamp);
  }
}

// ---------------------------------------------------------------------------
// Batch widgets: world clock, recipes, wiki knowledge card, media search.
// Same fence-driven pattern as the product widget: codeBlock emits an embed
// div and the mount pass swaps it for a live widget.
// ---------------------------------------------------------------------------

function mountBatchEmbeds(root, m) {
  mountClockEmbeds(root, m);
  mountRecipeEmbeds(root, m);
  mountWikiEmbeds(root, m);
  mountMediaEmbeds(root, m);
  mountChartEmbeds(root, m);
}

// --- world clock -----------------------------------------------------------

const clockWidgets = new Map(); // message uid + ":clock:" + places -> widget

// Parses a ```clock fence: the first line is a comma-separated place list.
function clockSpec(b) {
  if ((b.lang || "").toLowerCase() !== "clock") return null;
  const line = (b.code || "").trim().split("\n")[0].trim();
  if (!line || line.length > 120) return null;
  return { places: line };
}

function mountClockEmbeds(root, m) {
  if (!root) return;
  for (const embed of root.querySelectorAll(".clock-embed")) {
    const places = embed.dataset.places || "";
    if (!places) continue;
    const key = msgUid(m) + ":clock:" + places.toLowerCase();
    let w = clockWidgets.get(key);
    if (w) {
      embed.replaceWith(w.el);
      continue;
    }
    w = createClockWidget(places);
    clockWidgets.set(key, w);
    embed.replaceWith(w.el);
  }
}

function createClockWidget(places) {
  const w = { places, data: null, timer: 0 };
  const el = document.createElement("div");
  el.className = "clock-widget";
  const head = document.createElement("div");
  head.className = "clock-head";
  const iconEl = document.createElement("span");
  iconEl.className = "clock-icon";
  iconEl.textContent = "🕒";
  const titleEl = document.createElement("span");
  titleEl.className = "clock-title";
  titleEl.textContent = "World clock";
  head.append(iconEl, titleEl);
  const body = document.createElement("div");
  body.className = "clock-body";
  body.innerHTML = '<div class="clock-loading">loading clocks…</div>';
  el.append(head, body);
  w.el = el;
  w.body = body;
  fetch("/api/clock?places=" + encodeURIComponent(places))
    .then((res) => {
      if (!res.ok) throw new Error("HTTP " + res.status);
      return res.json();
    })
    .then((data) => {
      w.data = data;
      renderClock(w);
    })
    .catch((err) => {
      body.innerHTML = '<div class="clock-err">' + esc(err.message || String(err)) + "</div>";
    });
  return w;
}

function renderClock(w) {
  if (w.timer) clearInterval(w.timer);
  w.body.innerHTML = "";
  const places = (w.data && w.data.places) || [];
  if (!places.length) {
    w.body.innerHTML = '<div class="clock-err">no zones resolved</div>';
    return;
  }
  for (const p of places) {
    const row = document.createElement("div");
    row.className = "clock-row";
    const iconEl = document.createElement("span");
    iconEl.className = "clock-day";
    iconEl.textContent = p.day ? "☀️" : "🌙";
    const labelEl = document.createElement("span");
    labelEl.className = "clock-label";
    labelEl.textContent = p.label + (p.country ? ", " + p.country : "") + " · " + p.timezone;
    const timeEl = document.createElement("span");
    timeEl.className = "clock-time";
    row.append(iconEl, labelEl, timeEl);
    w.body.appendChild(row);
    p.el = timeEl;
  }
  const tick = () => {
    const now = new Date();
    for (const p of places) {
      if (!p.el) continue;
      try {
        p.el.textContent = new Intl.DateTimeFormat(undefined, {
          hour: "2-digit", minute: "2-digit", second: "2-digit", timeZone: p.timezone,
        }).format(now);
      } catch (_e) {
        p.el.textContent = "";
      }
    }
  };
  tick();
  w.timer = setInterval(tick, 1000);
}

// --- recipes ---------------------------------------------------------------

const recipeWidgets = new Map(); // message uid + ":recipe:" + query -> widget

// Parses a ```recipe fence: the first line is the recipe query.
function recipeSpec(b) {
  if ((b.lang || "").toLowerCase() !== "recipe") return null;
  const line = (b.code || "").trim().split("\n")[0].trim();
  if (!line || line.length > 80) return null;
  return { query: line };
}

function mountRecipeEmbeds(root, m) {
  if (!root) return;
  for (const embed of root.querySelectorAll(".recipe-embed")) {
    const query = embed.dataset.query || "";
    if (!query) continue;
    const key = msgUid(m) + ":recipe:" + query.toLowerCase();
    let w = recipeWidgets.get(key);
    if (w) {
      embed.replaceWith(w.el);
      continue;
    }
    w = createRecipeWidget(query, m);
    recipeWidgets.set(key, w);
    embed.replaceWith(w.el);
  }
}

function createRecipeWidget(query, msg) {
  const w = { query, msg, data: null, detail: null, detailId: "", loadId: 0 };
  const el = document.createElement("div");
  el.className = "recipe-widget";
  const head = document.createElement("div");
  head.className = "recipe-head";
  const iconEl = document.createElement("span");
  iconEl.className = "recipe-icon";
  iconEl.textContent = "🍳";
  const queryEl = document.createElement("span");
  queryEl.className = "recipe-query";
  queryEl.textContent = query;
  const countEl = document.createElement("span");
  countEl.className = "recipe-count";
  head.append(iconEl, queryEl, countEl);
  const body = document.createElement("div");
  body.className = "recipe-body";
  body.innerHTML = '<div class="recipe-loading">searching recipes…</div>';
  body.addEventListener("click", (ev) => {
    const back = ev.target.closest(".recipe-back");
    if (back) {
      w.detail = null;
      w.detailId = "";
      renderRecipeBody(w);
      return;
    }
    const card = ev.target.closest("[data-meal]");
    if (card && card.dataset.meal) {
      w.detailId = card.dataset.meal;
      renderRecipeBody(w);
      recipeLoadDetail(w);
    }
  });
  el.append(head, body);
  w.el = el;
  w.head = { count: countEl };
  w.body = body;
  recipeLoad(w);
  return w;
}

async function recipeLoad(w) {
  const id = ++w.loadId;
  try {
    const res = await fetch("/api/recipe?q=" + encodeURIComponent(w.query));
    if (!res.ok) throw new Error("HTTP " + res.status);
    const data = await res.json();
    if (id !== w.loadId) return;
    w.data = data;
  } catch (err) {
    if (id !== w.loadId) return;
    w.data = null;
    w.err = err.message || String(err);
  }
  renderRecipeBody(w);
}

async function recipeLoadDetail(w) {
  const id = ++w.loadId;
  try {
    const res = await fetch("/api/recipe?id=" + encodeURIComponent(w.detailId));
    if (!res.ok) throw new Error("HTTP " + res.status);
    const detail = await res.json();
    if (id !== w.loadId) return;
    w.detail = detail;
  } catch (err) {
    if (id !== w.loadId) return;
    w.detail = null;
    w.err = err.message || String(err);
  }
  renderRecipeBody(w);
}

function renderRecipeBody(w) {
  w.body.innerHTML = "";
  if (w.detail) {
    const d = w.detail;
    const card = document.createElement("div");
    card.className = "recipe-detail";
    const bar = document.createElement("div");
    bar.className = "recipe-detail-bar";
    const back = document.createElement("button");
    back.type = "button";
    back.className = "recipe-back";
    back.textContent = "← back";
    const title = document.createElement("span");
    title.className = "recipe-detail-title";
    title.textContent = d.title || "";
    bar.append(back, title);
    card.appendChild(bar);
    if (d.thumb) {
      const img = document.createElement("img");
      img.className = "recipe-thumb";
      img.src = d.thumb;
      img.alt = d.title || "";
      img.loading = "lazy";
      card.appendChild(img);
    }
    if (d.ingredients && d.ingredients.length) {
      const ing = document.createElement("ul");
      ing.className = "recipe-ing";
      for (const it of d.ingredients) {
        const li = document.createElement("li");
        li.textContent = (it.measure ? it.measure + " " : "") + it.name;
        ing.appendChild(li);
      }
      card.appendChild(ing);
    }
    const steps = (d.instructions || "").split(/\r?\n+/).map((s) => s.trim()).filter(Boolean);
    if (steps.length) {
      const ol = document.createElement("ol");
      ol.className = "recipe-steps";
      for (const s of steps) {
        const li = document.createElement("li");
        li.textContent = s;
        ol.appendChild(li);
      }
      card.appendChild(ol);
    }
    if (d.source) {
      const a = document.createElement("a");
      a.className = "recipe-source";
      a.href = d.source;
      a.target = "_blank";
      a.rel = "noopener";
      a.textContent = "source: " + hostOf(d.source);
      card.appendChild(a);
    }
    w.body.appendChild(card);
    return;
  }
  const meals = (w.data && w.data.meals) || [];
  const web = (w.data && w.data.web) || [];
  if (w.err) {
    w.body.innerHTML = '<div class="recipe-err">' + esc(w.err) + "</div>";
    return;
  }
  if (!meals.length) {
    if (!web.length) {
      w.body.innerHTML = '<div class="recipe-err">no recipes found</div>';
      return;
    }
    // TheMealDB lacks the dish: show web recipe links instead of cards.
    w.head.count.textContent = web.length + " web recipes";
    const list = document.createElement("div");
    list.className = "recipe-links";
    for (const row of web) {
      const a = document.createElement("a");
      a.className = "recipe-link";
      a.href = row.url;
      a.target = "_blank";
      a.rel = "noopener";
      const t = document.createElement("span");
      t.className = "recipe-link-title";
      t.textContent = row.title || row.url;
      a.appendChild(t);
      if (row.snippet) {
        const sn = document.createElement("span");
        sn.className = "recipe-link-snippet";
        sn.textContent = row.snippet;
        a.appendChild(sn);
      }
      const host = document.createElement("span");
      host.className = "recipe-link-host";
      host.textContent = hostOf(row.url);
      a.appendChild(host);
      list.appendChild(a);
    }
    w.body.appendChild(list);
    return;
  }
  w.head.count.textContent = meals.length + " recipes";
  const grid = document.createElement("div");
  grid.className = "recipe-grid";
  for (const meal of meals) {
    const card = document.createElement("button");
    card.type = "button";
    card.className = "recipe-card";
    card.dataset.meal = meal.mealID || "";
    if (meal.thumb) {
      const img = document.createElement("img");
      img.className = "recipe-card-thumb";
      img.src = meal.thumb;
      img.alt = meal.title || "";
      img.loading = "lazy";
      card.appendChild(img);
    }
    const t = document.createElement("span");
    t.className = "recipe-card-title";
    t.textContent = meal.title || "";
    card.appendChild(t);
    const meta = document.createElement("span");
    meta.className = "recipe-card-meta";
    meta.textContent = [meal.category, meal.area].filter(Boolean).join(" · ");
    card.appendChild(meta);
    grid.appendChild(card);
  }
  w.body.appendChild(grid);
}

// --- wiki knowledge card ----------------------------------------------------

const wikiWidgets = new Map(); // message uid + ":wiki:" + query -> widget

// Parses a ```wiki fence: the first line is the article title.
function wikiSpec(b) {
  if ((b.lang || "").toLowerCase() !== "wiki") return null;
  const line = (b.code || "").trim().split("\n")[0].trim();
  if (!line || line.length > 80) return null;
  return { query: line };
}

function mountWikiEmbeds(root, m) {
  if (!root) return;
  for (const embed of root.querySelectorAll(".wiki-embed")) {
    const query = embed.dataset.query || "";
    if (!query) continue;
    const key = msgUid(m) + ":wiki:" + query.toLowerCase();
    let w = wikiWidgets.get(key);
    if (w) {
      embed.replaceWith(w.el);
      continue;
    }
    w = createWikiWidget(query);
    wikiWidgets.set(key, w);
    embed.replaceWith(w.el);
  }
}

function createWikiWidget(query) {
  const w = { query };
  const el = document.createElement("div");
  el.className = "wiki-widget";
  const head = document.createElement("div");
  head.className = "wiki-head";
  const iconEl = document.createElement("span");
  iconEl.className = "wiki-icon";
  iconEl.textContent = "📖";
  const titleEl = document.createElement("span");
  titleEl.className = "wiki-title";
  titleEl.textContent = query;
  head.append(iconEl, titleEl);
  const body = document.createElement("div");
  body.className = "wiki-body";
  body.innerHTML = '<div class="wiki-loading">looking up the article…</div>';
  el.append(head, body);
  w.el = el;
  w.body = body;
  fetch("/api/wiki?q=" + encodeURIComponent(query))
    .then((res) => {
      if (!res.ok) throw new Error("HTTP " + res.status);
      return res.json();
    })
    .then((data) => {
      body.innerHTML = "";
      if (data.thumb) {
        const img = document.createElement("img");
        img.className = "wiki-thumb";
        img.src = data.thumb;
        img.alt = data.title || query;
        img.loading = "lazy";
        body.appendChild(img);
      }
      const h = document.createElement("div");
      h.className = "wiki-article";
      h.textContent = data.title || query;
      body.appendChild(h);
      const ex = document.createElement("p");
      ex.className = "wiki-extract";
      ex.textContent = data.extract || "";
      body.appendChild(ex);
      if (data.url) {
        const a = document.createElement("a");
        a.className = "wiki-link";
        a.href = data.url;
        a.target = "_blank";
        a.rel = "noopener";
        a.textContent = "Read more on Wikipedia";
        body.appendChild(a);
      }
    })
    .catch((err) => {
      body.innerHTML = '<div class="wiki-err">' + esc(err.message || String(err)) + "</div>";
    });
  return w;
}

// --- media (books + series) -------------------------------------------------

const MEDIA_VIEWS = [["books", "Books"], ["series", "Series"]];

const mediaWidgets = new Map(); // message uid + ":media:" + query -> widget

// Parses a ```media fence: the first line is the media query.
function mediaSpec(b) {
  if ((b.lang || "").toLowerCase() !== "media") return null;
  const line = (b.code || "").trim().split("\n")[0].trim();
  if (!line || line.length > 80) return null;
  return { query: line };
}

function mountMediaEmbeds(root, m) {
  if (!root) return;
  for (const embed of root.querySelectorAll(".media-embed")) {
    const query = embed.dataset.query || "";
    if (!query) continue;
    const key = msgUid(m) + ":media:" + query.toLowerCase();
    let w = mediaWidgets.get(key);
    if (w) {
      embed.replaceWith(w.el);
      continue;
    }
    w = createMediaWidget(query, m);
    mediaWidgets.set(key, w);
    embed.replaceWith(w.el);
  }
}

function mediaSaveView(w) {
  if (w.msg) {
    w.msg.mediaViews = w.msg.mediaViews || {};
    w.msg.mediaViews[w.query] = w.view;
    persist();
  }
}

function createMediaWidget(query, msg) {
  const saved = (msg && msg.mediaViews && msg.mediaViews[query]) || "";
  const w = {
    query, msg,
    view: MEDIA_VIEWS.some(([v]) => v === saved) ? saved : "books",
    data: null, loadId: 0, err: "",
  };
  const el = document.createElement("div");
  el.className = "media-widget";
  const head = document.createElement("div");
  head.className = "media-head";
  const iconEl = document.createElement("span");
  iconEl.className = "media-icon";
  iconEl.textContent = "🎬";
  const queryEl = document.createElement("span");
  queryEl.className = "media-query";
  queryEl.textContent = query;
  const countEl = document.createElement("span");
  countEl.className = "media-count";
  head.append(iconEl, queryEl, countEl);
  const bar = document.createElement("div");
  bar.className = "media-bar";
  const views = document.createElement("div");
  views.className = "media-views";
  for (const [val, label] of MEDIA_VIEWS) {
    const b = document.createElement("button");
    b.type = "button";
    b.className = "media-view";
    b.textContent = label;
    b.dataset.view = val;
    b.addEventListener("click", () => {
      if (w.view === val) return;
      w.view = val;
      mediaSaveView(w);
      renderMediaBody(w);
    });
    views.appendChild(b);
  }
  bar.appendChild(views);
  const body = document.createElement("div");
  body.className = "media-body";
  body.innerHTML = '<div class="media-loading">searching books and series…</div>';
  el.append(head, bar, body);
  w.el = el;
  w.head = { count: countEl };
  w.body = body;
  mediaLoad(w);
  return w;
}

async function mediaLoad(w) {
  const id = ++w.loadId;
  w.err = "";
  try {
    const res = await fetch("/api/media?q=" + encodeURIComponent(w.query));
    if (!res.ok) throw new Error("HTTP " + res.status);
    const data = await res.json();
    if (id !== w.loadId) return;
    w.data = data;
  } catch (err) {
    if (id !== w.loadId) return;
    w.err = err.message || String(err);
  }
  renderMediaBody(w);
}

function renderMediaBody(w) {
  w.body.innerHTML = "";
  if (w.err) {
    w.body.innerHTML = '<div class="media-err">' + esc(w.err) + "</div>";
    return;
  }
  const books = (w.data && w.data.books) || [];
  const shows = (w.data && w.data.shows) || [];
  if (!books.length && !shows.length) {
    w.body.innerHTML = '<div class="media-err">nothing found</div>';
    return;
  }
  const rows = w.view === "books" ? books : shows;
  w.head.count.textContent = books.length + " books · " + shows.length + " series";
  const list = document.createElement("div");
  list.className = "media-list";
  for (const row of rows) {
    const a = document.createElement("a");
    a.className = "media-row";
    a.href = row.url || "#";
    a.target = "_blank";
    a.rel = "noopener";
    const img = row.url ? (w.view === "books" ? row.cover : row.image) : "";
    if (img) {
      const im = document.createElement("img");
      im.className = "media-thumb";
      im.src = img;
      im.alt = "";
      im.loading = "lazy";
      a.appendChild(im);
    }
    const col = document.createElement("span");
    col.className = "media-col";
    const t = document.createElement("span");
    t.className = "media-title";
    t.textContent = row.title || "";
    col.appendChild(t);
    const meta = document.createElement("span");
    meta.className = "media-meta";
    if (w.view === "books") {
      const authors = (row.authors || []).join(", ");
      const bits = [authors, row.year ? String(row.year) : "", row.rating ? "★ " + row.rating.toFixed(1) : ""].filter(Boolean);
      meta.textContent = bits.join(" · ");
    } else {
      const bits = [(row.genres || []).join(", "), row.language || ""].filter(Boolean);
      meta.textContent = bits.join(" · ");
    }
    col.appendChild(meta);
    a.appendChild(col);
    list.appendChild(a);
  }
  w.body.appendChild(list);
}

// ------------------------------------------------------- generic charts

// ```chart fences carry a JSON spec and render as a canvas chart widget:
// line/bar over categories or time (1-3 series), scatter, pie, sunburst,
// sankey and heatmap. codeBlock only emits the embed when the spec parses,
// so malformed JSON degrades to the plain code view.
const chartWidgets = new Map(); // message uid + ":chart:" + fence index -> widget
const CHART_TYPES = ["line", "bar", "scatter", "pie", "sunburst", "sankey", "heatmap"];
const CHART_TITLES = {
  line: "Line chart", bar: "Bar chart", scatter: "Scatter plot",
  pie: "Pie chart", sunburst: "Sunburst", sankey: "Sankey diagram", heatmap: "Heatmap",
};
const CHART_ICONS = { line: "\u{1F4C8}", bar: "\u{1F4CA}", scatter: "\u{1F50E}", pie: "\u{1F967}", sunburst: "\u2600\uFE0F", sankey: "\u{1F30A}", heatmap: "\u{1F525}" };

// Parses a ```chart fence: the whole body must be a JSON spec with a known
// type; anything else falls back to the code view.
function chartSpec(b) {
  if ((b.lang || "").toLowerCase() !== "chart") return null;
  let spec = null;
  try { spec = JSON.parse(b.code || ""); } catch (err) { return null; }
  if (!spec || typeof spec !== "object" || CHART_TYPES.indexOf(spec.type) < 0) return null;
  return spec;
}

// Series palette from the syntax-highlight vars so charts match the theme.
function chartColor(i) {
  const names = ["--accent", "--hl-string", "--hl-func", "--hl-type", "--hl-number", "--hl-attr"];
  return cssVar(names[i % names.length]) || "#8ab4f8";
}

// Series/slice display name: models use name, label, title or category
// depending on mood; fall back to a positional label.
function chartName(o, i, word) {
  if (o && typeof o === "object") {
    for (const k of ["name", "label", "title", "category"]) {
      if (typeof o[k] === "string" && o[k]) return o[k];
    }
  }
  return (word || "series") + " " + (i + 1);
}

// Compact number labels: 1.2B / 34M / 513k / 95.28 / 0.42
function chartNum(v) {
  const a = Math.abs(v);
  if (a >= 1e9) return (v / 1e9).toFixed(a >= 1e10 ? 0 : 1) + "B";
  if (a >= 1e6) return (v / 1e6).toFixed(a >= 1e7 ? 0 : 1) + "M";
  if (a >= 1e4) return Math.round(v / 1e3) + "k";
  if (a >= 100) return String(Math.round(v));
  if (a >= 1) return String(Math.round(v * 100) / 100);
  return String(Math.round(v * 1000) / 1000);
}

function createChartWidget(spec) {
  const el = document.createElement("div");
  el.className = "chart-widget";
  const head = document.createElement("div");
  head.className = "chart-head";
  const icon = document.createElement("span");
  icon.className = "chart-icon";
  icon.textContent = CHART_ICONS[spec.type] || "\u{1F4C8}";
  const title = document.createElement("span");
  title.className = "chart-title";
  title.textContent = spec.title || CHART_TITLES[spec.type] || "Chart";
  const hoverEl = document.createElement("span");
  hoverEl.className = "chart-hover";
  head.append(icon, title, hoverEl);
  el.appendChild(head);
  // one legend row whenever more than one series/slice is named
  const names = [];
  if (Array.isArray(spec.series)) spec.series.forEach((s, i) => names.push(chartName(s, i)));
  if (Array.isArray(spec.slices)) spec.slices.forEach((s, i) => names.push(chartName(s, i, "slice")));
  if (names.length > 1) {
    const lg = document.createElement("div");
    lg.className = "chart-legend";
    names.forEach((nm, i) => {
      const it = document.createElement("span");
      it.className = "chart-legend-item";
      const dot = document.createElement("i");
      dot.style.background = chartColor(i);
      it.append(dot, document.createTextNode(nm));
      lg.appendChild(it);
    });
    el.appendChild(lg);
  }
  const body = document.createElement("div");
  body.className = "chart-body";
  const wrap = document.createElement("div");
  wrap.className = "chart-canvas-wrap";
  const cv = document.createElement("canvas");
  cv.className = "chart-canvas";
  wrap.appendChild(cv);
  body.appendChild(wrap);
  el.appendChild(body);
  const w = { spec, el, canvas: cv, wrap, hoverEl, hover: null, geom: null, raf: 0 };
  w.redraw = () => drawChart(w);
  cv.addEventListener("pointermove", (e) => {
    w.hover = { x: e.offsetX, y: e.offsetY };
    w.redraw();
  });
  cv.addEventListener("pointerleave", () => {
    w.hover = null;
    w.redraw();
  });
  const ro = new ResizeObserver(() => {
    if (w.raf) cancelAnimationFrame(w.raf);
    w.raf = requestAnimationFrame(() => w.redraw());
  });
  ro.observe(wrap);
  requestAnimationFrame(() => w.redraw());
  return w;
}

function mountChartEmbeds(root, m) {
  if (!root) return;
  const embeds = root.querySelectorAll(".chart-embed");
  for (let i = 0; i < embeds.length; i++) {
    const embed = embeds[i];
    const spec = chartSpec({ lang: "chart", code: embed.dataset.code || "" });
    if (!spec) continue;
    const key = msgUid(m) + ":chart:" + i;
    let w = chartWidgets.get(key);
    if (!w) {
      w = createChartWidget(spec);
      chartWidgets.set(key, w);
    }
    embed.replaceWith(w.el);
  }
}

// --- chart drawing ---------------------------------------------------------

function chartEmpty(env, w) {
  const { g, W, H } = env;
  g.fillStyle = env.colMuted;
  g.textAlign = "center";
  g.textBaseline = "middle";
  g.fillText("no data", W / 2, H / 2);
  g.textAlign = "left";
  g.textBaseline = "alphabetic";
}

function drawChart(w) {
  const spec = w.spec;
  const cv = w.canvas, wrap = w.wrap;
  const dpr = window.devicePixelRatio || 1;
  const W = Math.max(280, wrap.clientWidth || 280), H = 320;
  cv.width = Math.round(W * dpr);
  cv.height = Math.round(H * dpr);
  cv.style.width = W + "px";
  cv.style.height = H + "px";
  const g = cv.getContext("2d");
  g.setTransform(dpr, 0, 0, dpr, 0, 0);
  g.clearRect(0, 0, W, H);
  g.font = "11px system-ui, sans-serif";
  w.geom = null;
  w.hoverEl.textContent = "";
  const env = {
    g, W, H, spec,
    colText: cssVar("--text") || "#e6e6e6",
    colMuted: cssVar("--text-muted") || "#9aa0a6",
    colHair: cssVar("--hairline") || "#333842",
    colSurface: cssVar("--surface") || "#14161c",
    colAccent: cssVar("--accent") || "#8ab4f8",
    colDown: cssVar("--danger") || "#e66",
  };
  switch (spec.type) {
    case "line": case "bar": drawChartXY(env, w, false); break;
    case "scatter": drawChartXY(env, w, true); break;
    case "pie": drawChartPie(env, w); break;
    case "sunburst": drawChartSunburst(env, w); break;
    case "sankey": drawChartSankey(env, w); break;
    case "heatmap": drawChartHeatmap(env, w); break;
  }
}

// line/bar/scatter share one axis engine; `scatter` switches to numeric x.
function drawChartXY(env, w, scatter) {
  const { g, W, H, spec } = env;
  const series = (Array.isArray(spec.series) ? spec.series : []).filter((s) => s);
  const padL = 48, padR = 12, padT = 12, padB = 26;
  const plotW = W - padL - padR, plotH = H - padT - padB;
  env.padL = padL; env.padT = padT;
  let xLabels = [], vals = [], pts = [];
  let xMin = 0, xMax = 1, yMin = 0, yMax = 1;
  if (scatter) {
    series.forEach((s, si) => {
      // accept points as [x, y] pairs, {x, y} objects or parallel x/y arrays
      const raw = Array.isArray(s.points) ? s.points
        : Array.isArray(s.x) && Array.isArray(s.y) ? s.x.map((xv, i) => [xv, s.y[i]])
          : [];
      for (const p of raw) {
        let x = null, y = null;
        if (Array.isArray(p)) { x = p[0]; y = p[1]; }
        else if (p && typeof p === "object") { x = p.x; y = p.y; }
        x = Number(x); y = Number(y);
        if (isFinite(x) && isFinite(y)) {
          pts.push({ si, x, y, name: chartName(s, si) });
        }
      }
    });
    if (!pts.length) { chartEmpty(env, w); return; }
    xMin = Math.min.apply(null, pts.map((p) => p.x));
    xMax = Math.max.apply(null, pts.map((p) => p.x));
    yMin = Math.min.apply(null, pts.map((p) => p.y));
    yMax = Math.max.apply(null, pts.map((p) => p.y));
    if (xMax === xMin) xMax = xMin + 1;
    if (yMax === yMin) yMax = yMin + 1;
    const xPad = (xMax - xMin) * 0.06, yPad = (yMax - yMin) * 0.08;
    xMin -= xPad; xMax += xPad; yMin -= yPad; yMax += yPad;
  } else {
    xLabels = (Array.isArray(spec.x) ? spec.x : []).map(String);
    const n = xLabels.length;
    if (!n || !series.length) { chartEmpty(env, w); return; }
    for (const s of series) {
      const data = Array.isArray(s.data) ? s.data
        : Array.isArray(s.values) ? s.values
          : Array.isArray(s.y) ? s.y : [];
      data.forEach((v, xi) => {
        if (xi < n && typeof v === "number" && isFinite(v)) vals.push(v);
      });
    }
    if (!vals.length) { chartEmpty(env, w); return; }
    yMin = Math.min(0, Math.min.apply(null, vals));
    yMax = Math.max.apply(null, vals);
    if (yMax === yMin) yMax = yMin + 1;
  }
  const n = scatter ? 0 : xLabels.length;
  const yStep = stockNiceStep(yMax - yMin, 5);
  const yAt = (v) => padT + plotH - ((v - yMin) / (yMax - yMin)) * plotH;
  const xAtNum = (v) => padL + ((v - xMin) / (xMax - xMin)) * plotW;
  const xAtCat = (i) => padL + ((i + 0.5) / n) * plotW;
  // gridlines + y labels
  g.strokeStyle = env.colHair;
  g.fillStyle = env.colMuted;
  g.textAlign = "right";
  g.textBaseline = "middle";
  g.lineWidth = 1;
  for (let v = Math.ceil(yMin / yStep) * yStep; v <= yMax + 1e-9; v += yStep) {
    const y = yAt(v);
    g.beginPath();
    g.moveTo(padL, y);
    g.lineTo(W - padR, y);
    g.stroke();
    g.fillText(chartNum(v), padL - 6, y);
  }
  // x labels
  g.textAlign = "center";
  g.textBaseline = "top";
  if (scatter) {
    const xStep = stockNiceStep(xMax - xMin, 6);
    for (let v = Math.ceil(xMin / xStep) * xStep; v <= xMax + 1e-9; v += xStep) {
      g.fillText(chartNum(v), xAtNum(v), H - padB + 6);
    }
  } else {
    const every = Math.max(1, Math.ceil(n / 6));
    for (let i = 0; i < n; i += every) {
      g.fillText(xLabels[i], xAtCat(i), H - padB + 6);
    }
  }
  if (spec.xLabel) {
    g.fillText(spec.xLabel, padL + plotW / 2, H - 12);
  }
  // hover state
  let hoverText = "";
  let hoverIdx = -1;
  let hoverPt = null;
  if (w.hover) {
    if (scatter) {
      let best = 12;
      pts.forEach((p, pi) => {
        const dx = xAtNum(p.x) - w.hover.x, dy = yAt(p.y) - w.hover.y;
        const d = Math.sqrt(dx * dx + dy * dy);
        if (d < best) { best = d; hoverPt = { p, pi }; }
      });
      if (hoverPt) hoverText = hoverPt.p.name + "  (" + chartNum(hoverPt.p.x) + ", " + chartNum(hoverPt.p.y) + ")";
    } else {
      hoverIdx = Math.max(0, Math.min(n - 1, Math.floor((w.hover.x - padL) / (plotW / n))));
      const parts = [xLabels[hoverIdx]];
      series.forEach((s, si) => {
        const arr = Array.isArray(s.data) ? s.data
          : Array.isArray(s.values) ? s.values
            : Array.isArray(s.y) ? s.y : [];
        const v = arr[hoverIdx];
        if (typeof v === "number") parts.push(chartName(s, si) + " " + chartNum(v));
      });
      hoverText = parts.join("  \u00b7  ");
    }
  }
  // series
  w.geom = { padL, plotW, n, scatter };
  if (scatter) {
    pts.forEach((p) => {
      g.fillStyle = chartColor(p.si);
      g.globalAlpha = hoverPt && hoverPt.p === p ? 1 : 0.8;
      g.beginPath();
      g.arc(xAtNum(p.x), yAt(p.y), hoverPt && hoverPt.p === p ? 5 : 3.5, 0, Math.PI * 2);
      g.fill();
    });
    g.globalAlpha = 1;
  } else if (spec.type === "bar") {
    const gw = plotW / n;
    const bw = (gw * 0.72) / series.length;
    const y0 = yAt(Math.max(yMin, Math.min(yMax, 0)));
    series.forEach((s, si) => {
      g.fillStyle = chartColor(si);
      g.globalAlpha = 0.88;
      (s.data || []).forEach((v, xi) => {
        if (xi >= n || typeof v !== "number" || !isFinite(v)) return;
        const x = padL + xi * gw + gw * 0.14 + si * bw;
        const y = yAt(v);
        g.fillRect(x, Math.min(y, y0), bw - Math.min(2, bw * 0.15), Math.max(1, Math.abs(y0 - y)));
      });
    });
    g.globalAlpha = 1;
    if (hoverIdx >= 0) {
      g.strokeStyle = env.colMuted;
      g.setLineDash([4, 4]);
      g.beginPath();
      g.moveTo(xAtCat(hoverIdx), padT);
      g.lineTo(xAtCat(hoverIdx), padT + plotH);
      g.stroke();
      g.setLineDash([]);
    }
  } else {
    series.forEach((s, si) => {
      g.strokeStyle = chartColor(si);
      g.lineWidth = 2;
      g.beginPath();
      let pen = false;
      (s.data || []).forEach((v, xi) => {
        if (xi >= n || typeof v !== "number" || !isFinite(v)) { pen = false; return; }
        const x = xAtCat(xi), y = yAt(v);
        if (pen) g.lineTo(x, y);
        else { g.moveTo(x, y); pen = true; }
      });
      g.stroke();
      g.lineWidth = 1;
    });
    if (hoverIdx >= 0) {
      g.strokeStyle = env.colMuted;
      g.setLineDash([4, 4]);
      g.beginPath();
      g.moveTo(xAtCat(hoverIdx), padT);
      g.lineTo(xAtCat(hoverIdx), padT + plotH);
      g.stroke();
      g.setLineDash([]);
      series.forEach((s, si) => {
        const v = (s.data || [])[hoverIdx];
        if (typeof v !== "number") return;
        g.fillStyle = chartColor(si);
        g.beginPath();
        g.arc(xAtCat(hoverIdx), yAt(v), 3.5, 0, Math.PI * 2);
        g.fill();
      });
    }
  }
  // readout line, like the stock chart's OHLC legend
  if (hoverText) {
    g.fillStyle = env.colText;
    g.textAlign = "left";
    g.textBaseline = "middle";
    g.fillText(hoverText, padL, padT + 2);
  }
}

function drawChartPie(env, w) {
  const { g, W, H, spec } = env;
  env.padL = 8; env.padT = 8;
  const slices = (Array.isArray(spec.slices) ? spec.slices : [])
    .filter((s) => s && isFinite(s.value) && s.value > 0);
  if (!slices.length) { chartEmpty(env, w); return; }
  const total = slices.reduce((a, s) => a + s.value, 0);
  const cx = W / 2, cy = H / 2;
  const rO = Math.min(W, H) / 2 - 14, rI = rO * 0.55;
  let a0 = -Math.PI / 2;
  let hoverIdx = -1;
  if (w.hover) {
    const dx = w.hover.x - cx, dy = w.hover.y - cy;
    const r = Math.sqrt(dx * dx + dy * dy);
    if (r >= rI - 4 && r <= rO + 8) {
      let a = Math.atan2(dy, dx);
      if (a < -Math.PI / 2) a += Math.PI * 2;
      let acc = -Math.PI / 2;
      slices.forEach((s, i) => {
        const span = (s.value / total) * Math.PI * 2;
        if (hoverIdx < 0 && a >= acc && a < acc + span) hoverIdx = i;
        acc += span;
      });
    }
  }
  slices.forEach((s, i) => {
    const span = (s.value / total) * Math.PI * 2;
    const grow = i === hoverIdx ? 6 : 0;
    g.fillStyle = chartColor(i);
    g.globalAlpha = i === hoverIdx ? 1 : 0.9;
    g.beginPath();
    g.arc(cx, cy, rO + grow, a0, a0 + span);
    g.arc(cx, cy, rI, a0 + span, a0, true);
    g.closePath();
    g.fill();
    if (span > 0.22) {
      const mid = a0 + span / 2, rm = (rI + rO) / 2;
      g.fillStyle = env.colSurface;
      g.textAlign = "center";
      g.textBaseline = "middle";
      g.fillText(Math.round((s.value / total) * 100) + "%", cx + rm * Math.cos(mid), cy + rm * Math.sin(mid));
    }
    a0 += span;
  });
  g.globalAlpha = 1;
  if (hoverIdx >= 0) {
    const s = slices[hoverIdx];
    w.hoverEl.textContent = chartName(s, hoverIdx, "slice") + "  \u00b7  " + chartNum(s.value) + " (" + Math.round((s.value / total) * 100) + "%)";
  }
  w.geom = { kind: "pie" };
}

function drawChartSunburst(env, w) {
  const { g, W, H, spec } = env;
  env.padL = 8; env.padT = 8;
  const root = spec.tree;
  if (!root || !Array.isArray(root.children) || !root.children.length) { chartEmpty(env, w); return; }
  // flatten into angular segments; leaf weight = own value or subtree sum
  const segs = [];
  const walk = (node, depth, a0, parentPath) => {
    const kids = node.children || [];
    let span = 0;
    const weights = kids.map((k) => {
      const leaf = !Array.isArray(k.children) || !k.children.length;
      const v = leaf ? (isFinite(k.value) ? k.value : 0) : subtree(k);
      span += v;
      return v;
    });
    let a = a0;
    kids.forEach((k, i) => {
      const s0 = a, s1 = a + (span ? (weights[i] / span) : 0) * Math.PI * 2;
      a = s1;
      const path = parentPath ? parentPath + " / " + (k.name || "?") : (k.name || "?");
      segs.push({ a0: s0, a1: s1, depth, name: k.name || "?", value: weights[i], path, top: parentPath ? -1 : i });
      if (depth < 2 && Array.isArray(k.children) && k.children.length) walk(k, depth + 1, s0, path);
    });
    return span;
  };
  function subtree(node) {
    if (!Array.isArray(node.children) || !node.children.length) return isFinite(node.value) ? node.value : 0;
    return node.children.reduce((a2, k) => a2 + subtree(k), 0);
  }
  walk(root, 0, -Math.PI / 2, "");
  const depths = segs.reduce((a, s) => Math.max(a, s.depth), 0) + 1;
  const cx = W / 2, cy = H / 2;
  const rMax = Math.min(W, H) / 2 - 12;
  const ring = (rMax - 26) / depths;
  // color per top-level branch; nested rings fade
  let hoverSeg = null;
  if (w.hover) {
    const dx = w.hover.x - cx, dy = w.hover.y - cy;
    const r = Math.sqrt(dx * dx + dy * dy);
    let a = Math.atan2(dy, dx);
    if (a < -Math.PI / 2) a += Math.PI * 2;
    for (const s of segs) {
      const r0 = 26 + s.depth * ring, r1 = r0 + ring - 2;
      if (r >= r0 && r <= r1 && a >= s.a0 && a < s.a1) { hoverSeg = s; break; }
    }
  }
  segs.forEach((s) => {
    const r0 = 26 + s.depth * ring, r1 = r0 + ring - 2;
    let top = s.top;
    if (top < 0) {
      // inherit the top-level branch by walking the path prefix
      const p = s.path.split(" / ")[0];
      let i = 0;
      for (const k of root.children) { if ((k.name || "?") === p) break; i++; }
      top = i;
    }
    g.fillStyle = chartColor(top);
    g.globalAlpha = s === hoverSeg ? 1 : Math.max(0.35, 0.85 - s.depth * 0.25);
    g.beginPath();
    g.arc(cx, cy, r1, s.a0, s.a1);
    g.arc(cx, cy, r0, s.a1, s.a0, true);
    g.closePath();
    g.fill();
  });
  g.globalAlpha = 1;
  if (hoverSeg) w.hoverEl.textContent = hoverSeg.path + "  \u00b7  " + chartNum(hoverSeg.value);
  w.geom = { kind: "sunburst" };
}

function drawChartSankey(env, w) {
  const { g, W, H, spec } = env;
  env.padL = 8; env.padT = 10;
  const names = (Array.isArray(spec.nodes) ? spec.nodes : []).map(String);
  const links = (Array.isArray(spec.links) ? spec.links : []).filter((l) => l && isFinite(l.value) && l.value > 0);
  if (!names.length || !links.length) { chartEmpty(env, w); return; }
  const idx = new Map(names.map((nm, i) => [nm, i]));
  const ls = links.map((l) => ({
    s: typeof l.source === "number" ? l.source : idx.get(String(l.source)),
    t: typeof l.target === "number" ? l.target : idx.get(String(l.target)),
    v: l.value,
  })).filter((l) => l.s != null && l.t != null && l.s !== l.t);
  if (!ls.length) { chartEmpty(env, w); return; }
  // depth = longest path from sources
  const depth = new Array(names.length).fill(0);
  for (let pass = 0; pass < names.length; pass++) {
    let changed = false;
    ls.forEach((l) => {
      if (depth[l.t] < depth[l.s] + 1) { depth[l.t] = depth[l.s] + 1; changed = true; }
    });
    if (!changed) break;
  }
  const maxDepth = Math.max.apply(null, depth);
  const sums = names.map((_, i) => {
    let inV = 0, outV = 0;
    ls.forEach((l) => { if (l.t === i) inV += l.v; if (l.s === i) outV += l.v; });
    return Math.max(inV, outV, 0.0001);
  });
  const nodeH = sums;
  const scale = (H - 60) / Math.max.apply(null, sums);
  const xs = (d) => 10 + (d * (W - 90)) / Math.max(1, maxDepth);
  // stack nodes per column
  const pos = new Array(names.length);
  for (let d = 0; d <= maxDepth; d++) {
    const items = names.map((_, i) => i).filter((i) => depth[i] === d);
    let y = 20;
    items.forEach((i) => {
      const h = Math.max(4, nodeH[i] * scale);
      pos[i] = { x: xs(d), y, h };
      y += h + 14;
    });
  }
  // ribbons
  const outOff = new Array(names.length).fill(0);
  const inOff = new Array(names.length).fill(0);
  const ribbons = ls.map((l) => {
    const ps = pos[l.s], pt = pos[l.t];
    const hs = ps.h * (l.v / sums[l.s]), ht = pt.h * (l.v / sums[l.t]);
    const y0 = ps.y + outOff[l.s], y1 = pt.y + inOff[l.t];
    outOff[l.s] += hs; inOff[l.t] += ht;
    return { l, x0: ps.x + 10, x1: pt.x, y0, y1, hs, ht };
  });
  let hoverR = null;
  if (w.hover) {
    ribbons.forEach((r) => {
      const midX = (r.x0 + r.x1) / 2;
      for (let t = 0; t <= 1; t += 0.05) {
        const x = r.x0 + (r.x1 - r.x0) * t;
        const y = r.y0 + (r.y1 - r.y0) * (t * t * (3 - 2 * t));
        const dx = w.hover.x - x, dy = w.hover.y - y;
        if (dx * dx + dy * dy < 49) { hoverR = r; break; }
      }
    });
  }
  ribbons.forEach((r) => {
    g.fillStyle = chartColor(Math.min(depth[r.l.s], 5));
    g.globalAlpha = r === hoverR ? 0.65 : 0.32;
    const midX = (r.x0 + r.x1) / 2;
    g.beginPath();
    g.moveTo(r.x0, r.y0);
    g.bezierCurveTo(midX, r.y0, midX, r.y1, r.x1, r.y1);
    g.lineTo(r.x1, r.y1 + r.ht);
    g.bezierCurveTo(midX, r.y1 + r.ht, midX, r.y0 + r.hs, r.x0, r.y0 + r.hs);
    g.closePath();
    g.fill();
  });
  g.globalAlpha = 1;
  // nodes + labels
  names.forEach((nm, i) => {
    const p = pos[i];
    g.fillStyle = env.colText;
    g.fillRect(p.x, p.y, 10, p.h);
    g.fillStyle = env.colMuted;
    g.textBaseline = "middle";
    if (depth[i] === maxDepth) {
      g.textAlign = "right";
      g.fillText(nm, p.x - 4, p.y + p.h / 2);
    } else {
      g.textAlign = "left";
      g.fillText(nm, p.x + 14, p.y + p.h / 2);
    }
  });
  if (hoverR) w.hoverEl.textContent = names[hoverR.l.s] + "  \u2192  " + names[hoverR.l.t] + "  \u00b7  " + chartNum(hoverR.l.v);
  w.geom = { kind: "sankey" };
}

function drawChartHeatmap(env, w) {
  const { g, W, H, spec } = env;
  const rows = (Array.isArray(spec.rows) ? spec.rows : []).map(String);
  const cols = (Array.isArray(spec.cols) ? spec.cols : []).map(String);
  const m = Array.isArray(spec.matrix) ? spec.matrix : [];
  env.padL = 8; env.padT = 8;
  if (!rows.length || !cols.length || !m.length) { chartEmpty(env, w); return; }
  let maxAbs = 0;
  m.forEach((r) => (r || []).forEach((v) => { if (isFinite(v)) maxAbs = Math.max(maxAbs, Math.abs(v)); }));
  if (maxAbs <= 0) { chartEmpty(env, w); return; }
  g.font = "10px system-ui, sans-serif";
  const labW = Math.min(110, rows.reduce((a, r) => Math.max(a, g.measureText(r).width), 0) + 12);
  const labH = 20;
  const padL = labW, padT = 8, padB = labH;
  const cw = (W - padL - 8) / cols.length;
  const ch = (H - padT - padB) / rows.length;
  let hoverCell = null;
  for (let r = 0; r < rows.length; r++) {
    for (let c = 0; c < cols.length; c++) {
      const x = padL + c * cw, y = padT + r * ch;
      if (w.hover && w.hover.x >= x && w.hover.x < x + cw && w.hover.y >= y && w.hover.y < y + ch) hoverCell = { r, c };
    }
  }
  for (let r = 0; r < rows.length; r++) {
    g.fillStyle = env.colMuted;
    g.textAlign = "right";
    g.textBaseline = "middle";
    g.fillText(rows[r], padL - 6, padT + r * ch + ch / 2);
    for (let c = 0; c < cols.length; c++) {
      const v = (m[r] || [])[c];
      const x = padL + c * cw, y = padT + r * ch;
      const t = isFinite(v) ? Math.abs(v) / maxAbs : 0;
      g.fillStyle = v < 0 ? env.colDown : env.colAccent;
      g.globalAlpha = 0.12 + 0.78 * t;
      g.fillRect(x + 1, y + 1, cw - 2, ch - 2);
      g.globalAlpha = 1;
      if (hoverCell && hoverCell.r === r && hoverCell.c === c) {
        g.strokeStyle = env.colText;
        g.strokeRect(x + 1, y + 1, cw - 2, ch - 2);
      }
      if (cw > 34 && ch > 16 && isFinite(v)) {
        g.fillStyle = env.colText;
        g.textAlign = "center";
        g.fillText(chartNum(v), x + cw / 2, y + ch / 2);
      }
    }
  }
  g.fillStyle = env.colMuted;
  g.textAlign = "center";
  g.textBaseline = "top";
  for (let c = 0; c < cols.length; c++) {
    g.fillText(cols[c], padL + c * cw + cw / 2, H - padB + 4);
  }
  if (hoverCell) {
    const v = (m[hoverCell.r] || [])[hoverCell.c];
    w.hoverEl.textContent = rows[hoverCell.r] + " / " + cols[hoverCell.c] + "  \u00b7  " + (isFinite(v) ? chartNum(v) : "\u2014");
  }
  w.geom = { kind: "heatmap" };
}

function buildThoughts(m, reasoning) {
  const det = document.createElement("details");
  det.className = "thoughts";
  if (m.thoughtsOpen) det.open = true;
  const sum = document.createElement("summary");
  sum.textContent = reasoning ? "Thoughts" : "Thinking...";
  const body = document.createElement("div");
  body.className = "thoughts-body";
  body.innerHTML = renderMarkdown(reasoning);
  det.addEventListener("toggle", () => {
    m.thoughtsOpen = det.open;
  });
  det.append(sum, body);
  return det;
}

function renderChat() {
  const chat = $("#chat");
  const convo = currentConvo();
  const nearBottom = chat.scrollHeight - chat.scrollTop - chat.clientHeight < 80;
  chat.innerHTML = "";

  if (!convo || !convo.messages.length) {
    const empty = document.createElement("div");
    empty.className = "empty";
    empty.innerHTML = "<h1>WebAI</h1><p>Chat with any OpenAI-compatible engine.<br>Pick a model above and say something.</p>";
    chat.appendChild(empty);
    return;
  }

  convo.messages.forEach((m, i) => {
    const art = document.createElement("article");
    art.dataset.idx = i;
    art.className = "msg " + m.role + (m.pending ? " pending" : "") + (m.aborted ? " aborted" : "");

    const view = messageView(m);

    // action bar: hover-revealed, sits just above the message
    const bar = document.createElement("div");
    bar.className = "msg-bar";
    if (!m.pending) {
      if (m.role === "assistant") {
        const speakBtn = document.createElement("button");
        speakBtn.className = "msg-act msg-speak";
        speakBtn.type = "button";
        speakBtn.title = "Read this answer aloud";
        speakBtn.textContent = "speak";
        speakBtn.dataset.idx = i;
        bar.append(speakBtn);
        const retryBtn = document.createElement("button");
        retryBtn.className = "msg-act msg-retry";
        retryBtn.type = "button";
        retryBtn.title = "Regenerate this answer";
        retryBtn.textContent = "retry";
        retryBtn.dataset.idx = i;
        bar.append(retryBtn);
      }
      if (m.role === "user") {
        const resendBtn = document.createElement("button");
        resendBtn.className = "msg-act msg-resend";
        resendBtn.type = "button";
        resendBtn.title = "Re-send this question";
        resendBtn.textContent = "resend";
        resendBtn.dataset.idx = i;
        bar.append(resendBtn);
        const editBtn = document.createElement("button");
        editBtn.className = "msg-act msg-edit";
        editBtn.type = "button";
        editBtn.title = "Edit and re-send";
        editBtn.textContent = "edit";
        editBtn.dataset.idx = i;
        bar.append(editBtn);
      }
      const delBtn = document.createElement("button");
      delBtn.className = "msg-act msg-del";
      delBtn.type = "button";
      delBtn.title = "Delete message";
      delBtn.textContent = "delete";
      delBtn.dataset.idx = i;
      bar.append(delBtn);
    }
    const copyBtn = document.createElement("button");
    copyBtn.className = "msg-act copy-msg";
    copyBtn.type = "button";
    copyBtn.title = "Copy message";
    copyBtn.textContent = "copy";
    copyBtn.dataset.text = m.role === "user" ? m.content : view.content;
    bar.append(copyBtn);
    art.append(bar);

    if (m.role === "assistant" && (view.reasoning || m.pending)) {
      art.append(buildThoughts(m, view.reasoning));
    }

    // Deep research job card: spinner + live steps until the report lands.
    if (m.research && m.research.status !== "done") {
      art.append(researchCard(m));
    }

    // Files produced by run_python: download cards (images inline).
    const produced = producedFiles(m);
    if (produced.length) {
      const box = document.createElement("div");
      box.className = "produced-files";
      for (const f of produced) {
        const serverUrl = "/api/files/" + f.id;
        if ((f.mime || "").startsWith("image/")) {
          const im = document.createElement("img");
          im.src = serverUrl;
          im.alt = f.name;
          im.className = "produced-img";
          im.addEventListener("click", async () => {
            const url = await fileCacheUrl(f.id, serverUrl);
            openOverlay('<img src="' + url + '" alt="">');
          });
          box.appendChild(im);
          // Swap to the browser's cached copy once it resolves; this both
          // hydrates and lazily caches the file.
          fileCacheUrl(f.id, "").then((u) => {
            if (u && u !== serverUrl) im.src = u;
          });
        } else {
          const a = document.createElement("a");
          a.className = "produced-card";
          a.href = serverUrl;
          a.download = f.name;
          const label = document.createElement("span");
          label.className = "produced-name";
          label.textContent = f.name;
          const meta = document.createElement("span");
          meta.className = "produced-size";
          meta.textContent = fmtSize(f.size || 0);
          a.append(label, meta);
          box.appendChild(a);
          fileCacheUrl(f.id, "").then((u) => {
            if (u && u !== serverUrl) a.href = u;
          });
        }
      }
      const body = art.querySelector(".msg-body") || art.querySelector(".content");
      if (body) art.insertBefore(box, body);
      else art.append(box);
    }

    if (m.role === "assistant") {
      const tools = toolActivity(m);
      if (tools) art.append(tools);
      const sw = stockWidgetFor(m);
      if (sw) {
        const body = art.querySelector(".msg-body");
        if (body) art.insertBefore(sw, body);
        else art.append(sw);
      }
      const ww = weatherWidgetFor(m);
      if (ww) {
        const body = art.querySelector(".msg-body");
        if (body) art.insertBefore(ww, body);
        else art.append(ww);
      }
      const pw = productWidgetFor(m);
      if (pw) {
        const body = art.querySelector(".msg-body");
        if (body) art.insertBefore(pw, body);
        else art.append(pw);
      }
    }

    if (m.role === "user" && m.images && m.images.length) {
      const imgs = document.createElement("div");
      imgs.className = "msg-images";
      for (const u of m.images) {
        const im = document.createElement("img");
        im.src = u;
        im.alt = "attached image";
        im.addEventListener("click", () => openOverlay('<img src="' + u + '" alt="">'));
        imgs.appendChild(im);
      }
      art.insertBefore(imgs, art.querySelector(".content"));
    }

    const content = document.createElement("div");
    content.className = "content";
    content.innerHTML = renderMarkdown(view.content);
    mountStockEmbeds(content, m);
    mountWeatherEmbeds(content, m);
    mountProductEmbeds(content, m);
    mountMermaid(content);
    mountChecklists(content, m);
    mountBatchEmbeds(content, m);

    if (m.role === "user") {
      // user messages: plain right-aligned text, no bubble, no label.
      // The one being edited is replaced by an inline textarea instead.
      if (m.uid && m.uid === editingUid) {
        art.append(buildEditBox(m, i));
      } else {
        art.append(content);
      }
    } else {
      const body = document.createElement("div");
      body.className = "msg-body";
      const role = document.createElement("div");
      role.className = "role";
      const name = document.createElement("span");
      name.textContent = "AI";
      role.append(name);
      body.append(role, content);
      art.append(body);
    }

    const statsText = m.role === "assistant" ? msgStats(m) : "";
    if (statsText) {
      const st = document.createElement("div");
      st.className = "stats";
      st.textContent = statsText;
      art.append(st);
    }

    if (m.role === "assistant" && m.followups && m.followups.length && !m.pending) {
      const box = document.createElement("div");
      box.className = "followups";
      for (const q of m.followups) {
        const chip = document.createElement("button");
        chip.className = "followup";
        chip.type = "button";
        chip.textContent = q;
        box.appendChild(chip);
      }
      art.append(box);
    }

    chat.appendChild(art);
  });

  if (nearBottom) chat.scrollTop = chat.scrollHeight;
  updateSpeakButtons();
  applySpeakHighlight();
}

let renderQueued = false;
function scheduleRender() {
  if (renderQueued) return;
  renderQueued = true;
  requestAnimationFrame(() => {
    renderQueued = false;
    // no active stream (e.g. deep research polls): fall back to a full render
    if (!activeStream) renderChat();
    else renderStreamingMsg();
  });
}

// contentAnchor is the direct child of the article that the thoughts block
// and the tool rows are inserted before: the .content div for user messages
// (appended straight to the article), the .msg-body wrapper for assistant
// messages (content is nested inside it). insertBefore throws when the
// reference node is not a direct child, so resolve the anchor per shape.
function contentAnchor(art) {
  return art.querySelector(":scope > .content") || art.querySelector(":scope > .msg-body");
}

// Updates the streaming message in place. Rebuilding the whole chat on every
// chunk would destroy the <details> element between mousedown and mouseup,
// eating the clicks that expand it.
function renderStreamingMsg() {
  if (!activeStream || currentConvo() !== activeStream.convo) return;
  const { convo, msg } = activeStream;
  const chat = $("#chat");
  const art = chat.querySelector('article[data-idx="' + convo.messages.indexOf(msg) + '"]');
  if (!art) {
    renderChat();
    return;
  }
  const nearBottom = chat.scrollHeight - chat.scrollTop - chat.clientHeight < 80;
  const view = messageView(msg);

  let det = art.querySelector(".thoughts");
  if (view.reasoning || msg.pending) {
    if (!det) {
      det = buildThoughts(msg, view.reasoning);
      art.insertBefore(det, contentAnchor(art));
    }
    det.querySelector("summary").textContent = view.reasoning ? "Thoughts" : "Thinking...";
    det.querySelector(".thoughts-body").innerHTML = renderMarkdown(view.reasoning);
  } else if (det) {
    det.remove();
  }

  let tb = art.querySelector(".tools-used");
  const freshTools = toolActivity(msg);
  if (freshTools) {
    if (tb) {
      tb.replaceWith(freshTools);
    } else {
      art.insertBefore(freshTools, contentAnchor(art));
    }
  } else if (tb) {
    tb.remove();
  }

  // stock widget: create/move once, never redraw here (it owns its canvas)
  let sw = art.querySelector(":scope > .stock-widget");
  const freshWidget = stockWidgetFor(msg);
  if (freshWidget) {
    if (sw !== freshWidget) {
      if (sw) sw.replaceWith(freshWidget);
      else {
        const body = art.querySelector(".msg-body");
        if (body) art.insertBefore(freshWidget, body);
        else art.append(freshWidget);
      }
    }
  } else if (sw) {
    sw.remove();
  }

  // weather widget: same lifecycle as the stock widget
  let wwi = art.querySelector(":scope > .weather-widget");
  const freshWeather = weatherWidgetFor(msg);
  if (freshWeather) {
    if (wwi !== freshWeather) {
      if (wwi) wwi.replaceWith(freshWeather);
      else {
        const body = art.querySelector(".msg-body");
        if (body) art.insertBefore(freshWeather, body);
        else art.append(freshWeather);
      }
    }
  } else if (wwi) {
    wwi.remove();
  }

  // product widget: same lifecycle as the stock and weather widgets
  let pwi = art.querySelector(":scope > .product-widget");
  const freshProduct = productWidgetFor(msg);
  if (freshProduct) {
    if (pwi !== freshProduct) {
      if (pwi) pwi.replaceWith(freshProduct);
      else {
        const body = art.querySelector(".msg-body");
        if (body) art.insertBefore(freshProduct, body);
        else art.append(freshProduct);
      }
    }
  } else if (pwi) {
    pwi.remove();
  }

  art.querySelector(".content").innerHTML = renderMarkdown(view.content);
  mountStockEmbeds(art.querySelector(".content"), msg);
  mountWeatherEmbeds(art.querySelector(".content"), msg);
  mountProductEmbeds(art.querySelector(".content"), msg);
  mountMermaid(art.querySelector(".content"));
  mountChecklists(art.querySelector(".content"), msg);
  mountBatchEmbeds(art.querySelector(".content"), msg);

  const copyBtn = art.querySelector(".copy-msg");
  if (copyBtn) copyBtn.dataset.text = view.content;

  let st = art.querySelector(".stats");
  const statsText = msgStats(msg);
  if (statsText) {
    if (!st) {
      st = document.createElement("div");
      st.className = "stats";
      art.append(st);
    }
    st.textContent = statsText;
  } else if (st) {
    st.remove();
  }

  if (nearBottom) chat.scrollTop = chat.scrollHeight;
}

function showNotice(text) {
  const n = $("#notice");
  n.textContent = text;
  n.hidden = false;
}

function hideNotice() {
  $("#notice").hidden = true;
}

function setStreamingUI(on) {
  const btn = $("#send");
  btn.classList.toggle("stop", on);
  btn.title = on ? "Stop" : "Send";
  btn.innerHTML = on ? STOP_ICON : SEND_ICON;
}

function closeSidebar() {
  document.body.classList.remove("sidebar-open");
}

// --------------------------------------------------------------- engine

let modelCache = [];

async function loadModels() {
  try {
    const res = await fetch("/api/models", { headers: engineHeaders() });
    if (!res.ok) {
      if (res.status === 401) askForKey("The engine asked for an API key.", null);
      return;
    }
    const data = await res.json();
    modelCache = data.models || [];
  } catch {
    // engine offline; the popover just offers Default
  }
  // keep the saved model when the engine still offers it; otherwise fall
  // back to the first model offered (sorted a-z) — the engine only honors
  // an explicit id, so "Default" breaks with more than one model loaded
  const saved = settings.model || "";
  const offered = modelCache.some((id) => id === saved);
  if (saved && offered) setModel(saved);
  else if (modelCache.length) setModel([...modelCache].sort((a, b) => a.localeCompare(b))[0]);
  else setModel("");
  if (modelPopOpen()) renderModelList($("#model-search").value);
}

// renders the popover list, filtered by the quick-search box
function renderModelList(query) {
  const list = $("#model-list");
  const q = (query || "").trim().toLowerCase();
  list.innerHTML = "";

  const addOpt = (id, label) => {
    const selected = modelValue() === id;
    const opt = document.createElement("button");
    opt.type = "button";
    opt.className = "model-opt" + (selected ? " selected" : "");
    opt.setAttribute("role", "option");
    opt.setAttribute("aria-selected", selected ? "true" : "false");
    opt.dataset.model = id;
    const name = document.createElement("span");
    name.className = "model-name";
    name.textContent = label;
    opt.appendChild(name);
    if (selected) {
      const check = document.createElement("span");
      check.className = "model-check";
      check.textContent = "\u2713";
      check.setAttribute("aria-hidden", "true");
      opt.appendChild(check);
    }
    list.appendChild(opt);
  };

  addOpt("", "Default");
  let shown = 0;
  for (const id of modelCache) {
    if (q && !id.toLowerCase().includes(q)) continue;
    addOpt(id, id);
    shown++;
  }
  if (!shown && q) {
    const empty = document.createElement("div");
    empty.className = "model-empty";
    empty.textContent = "no models match";
    list.appendChild(empty);
  }
}

function modelPopOpen() {
  return !$("#model-pop").hidden;
}

function openModelPop() {
  $("#model-pop").hidden = false;
  const chip = $("#model");
  chip.classList.add("active");
  chip.setAttribute("aria-expanded", "true");
  const search = $("#model-search");
  search.value = "";
  renderModelList("");
  // touch: do not auto-focus, the keyboard would cover the list; the search
  // box is one tap away and --app-height keeps the panel above the keyboard.
  // fine pointers keep the old behavior.
  const coarse = window.matchMedia && window.matchMedia("(pointer: coarse)").matches;
  if (!coarse) {
    // focus on the next tick: the opening click would otherwise bubble to the
    // document listener and close the popover right away
    setTimeout(() => search.focus(), 0);
  }
}

function closeModelPop() {
  $("#model-pop").hidden = true;
  const chip = $("#model");
  chip.classList.remove("active");
  chip.setAttribute("aria-expanded", "false");
}

$("#model").addEventListener("click", () => {
  if (modelPopOpen()) closeModelPop();
  else openModelPop();
});

$("#model-search").addEventListener("input", (e) => renderModelList(e.target.value));
$("#model-search").addEventListener("keydown", (e) => {
  if (e.key === "Escape") closeModelPop();
});

$("#model-list").addEventListener("click", (e) => {
  const opt = e.target.closest(".model-opt");
  if (!opt) return;
  setModel(opt.dataset.model);
  renderModelList($("#model-search").value);
  closeModelPop();
});

document.addEventListener("click", (e) => {
  if (modelPopOpen() && !$("#model-wrap").contains(e.target)) closeModelPop();
});

// Escape closes the popover from anywhere
document.addEventListener("keydown", (e) => {
  if (e.key === "Escape" && modelPopOpen()) closeModelPop();
});

async function loadCaps() {
  try {
    const res = await fetch("/api/caps", { headers: engineHeaders() });
    if (res.ok) {
      const data = await res.json();
      capsLevels = data.reasoning_effort_levels || [];
      ctxSize = data.context_size || 0;
    } else {
      capsLevels = [];
      ctxSize = 0;
    }
  } catch {
    capsLevels = [];
    ctxSize = 0;
  }
  renderThinkingControl();
  renderChat(); // stats lines may need the new context size
}

// The engine tells us which reasoning_effort levels it knows (llama-server
// does, most others don't). With levels we offer a dropdown, otherwise a
// free-text field so any engine can still receive a value.
function renderThinkingControl() {
  const box = $("#thinking-control");
  box.innerHTML = "";
  if (capsLevels.length) {
    const sel = document.createElement("select");
    sel.id = "set-thinking";
    const addOpt = (val, text) => {
      const o = document.createElement("option");
      o.value = val;
      o.textContent = text;
      sel.appendChild(o);
    };
    addOpt("", "engine default");
    addOpt("off", "off");
    for (const l of capsLevels) addOpt(l, l);
    if (settings.thinking === "" || settings.thinking === "off" || capsLevels.includes(settings.thinking)) {
      sel.value = settings.thinking;
    }
    box.appendChild(sel);
  } else {
    const inp = document.createElement("input");
    inp.id = "set-thinking-text";
    inp.type = "text";
    inp.placeholder = "reasoning_effort, e.g. high";
    inp.value = settings.thinking;
    box.appendChild(inp);
  }
}

function askForKey(message, retry) {
  $("#key-error").textContent = message || "The engine asked for an API key.";
  $("#key-input").value = settings.apiKey || "";
  keyRetry = retry || null;
  keyDialog.returnValue = "";
  keyDialog.showModal();
}

keyDialog.addEventListener("close", () => {
  if (keyDialog.returnValue !== "save") {
    keyRetry = null;
    return;
  }
  settings.apiKey = $("#key-input").value.trim();
  saveSettings();
  const retry = keyRetry;
  keyRetry = null;
  loadModels();
  loadCaps();
  if (retry) retry();
});

// ----------------------------------------------------------------- chat

function reasoningText(v) {
  if (typeof v === "string") return v;
  if (v && typeof v.text === "string") return v.text;
  return "";
}

function fmtNum(n) {
  return n >= 1000 ? (n / 1000).toFixed(1).replace(/\.0$/, "") + "k" : String(n);
}

// Stats line under an assistant message. Requires usage from the engine
// (stream_options.include_usage); context left needs the context size from
// /api/caps (llama-server exposes n_ctx).
function msgStats(m) {
  if (!m.usage || !m.elapsedMs) return "";
  const parts = [];
  const secs = m.elapsedMs / 1000;
  if (secs > 0 && m.usage.completion) {
    parts.push(Math.round(m.usage.completion / secs) + " tok/s");
  }
  if (m.usage.completion) parts.push(fmtNum(m.usage.completion) + " tokens");
  if (ctxSize) {
    const used = (m.usage.prompt || 0) + (m.usage.completion || 0);
    parts.push(fmtNum(Math.max(0, ctxSize - used)) + " ctx left");
  }
  return parts.join(" \u00b7 ");
}

// Rebuilds the messages sent to the engine. Assistant messages that used
// web tools are sent back with their tool_calls and the tool results, so
// the engine sees the full exchange on follow-up questions.
function userContent(m) {
  if (!m.images || !m.images.length) return m.content;
  const parts = [];
  if (m.content) parts.push({ type: "text", text: m.content });
  for (const u of m.images) parts.push({ type: "image_url", image_url: { url: u } });
  return parts;
}

// lastUserFiles returns the data files attached to the most recent user
// message: the server stores them per session so run_python can use them.
function lastUserFiles(convo) {
  for (let i = convo.messages.length - 1; i >= 0; i--) {
    const m = convo.messages[i];
    if (m.role === "user" && m.files && m.files.length) return m.files;
    if (m.role === "user") return [];
  }
  return [];
}

// lastUserImages returns the image data URLs of the most recent user
// message. Like the data files they ride along in body.files so the server
// stores them in the session store and run_python/list_files can reach
// them (e.g. "make this image grayscale").
function lastUserImages(convo) {
  for (let i = convo.messages.length - 1; i >= 0; i--) {
    const m = convo.messages[i];
    if (m.role === "user" && m.images && m.images.length) return m.images;
    if (m.role === "user") return [];
  }
  return [];
}

function imageMime(dataUrl) {
  const m = /^data:([^;,]+)/.exec(dataUrl || "");
  return m ? m[1] : "image/jpeg";
}

function imageExt(dataUrl) {
  switch (imageMime(dataUrl)) {
    case "image/png":
      return "png";
    case "image/webp":
      return "webp";
    case "image/gif":
      return "gif";
    default:
      return "jpg";
  }
}

function messageOut(m) {
  if (m.role === "assistant" && m.activity && m.activity.length) {
    const out = {
      role: "assistant",
      tool_calls: m.activity.map((a) => ({
        id: a.id,
        type: "function",
        function: { name: a.name, arguments: JSON.stringify(a.args || {}) },
      })),
    };
    if (m.content) out.content = m.content;
    const toolMsgs = m.activity.map((a) => ({
      role: "tool",
      tool_call_id: a.id,
      content: a.result || "",
    }));
    return [out].concat(toolMsgs);
  }
  return [{ role: m.role, content: m.role === "user" ? userContent(m) : m.content }];
}

function buildMessages(convo) {
  const msgs = [];
  const sys = settings.systemPrompt.trim();
  if (sys) msgs.push({ role: "system", content: sys });
  for (const m of convo.messages) {
    const hasActivity = m.role === "assistant" && m.activity && m.activity.length;
    if (m.role === "assistant" && !m.content && !hasActivity) continue;
    msgs.push.apply(msgs, messageOut(m));
  }
  return msgs;
}

// Re-send a user question: the turns after it were built on the old
// exchange, so they are dropped and the model answers again from this point.
function resendMessage(convo, idx) {
  if (!convo || activeStream) return;
  const msg = convo.messages[idx];
  if (!msg || msg.role !== "user" || msg.pending) return;
  convo.messages.length = idx + 1;
  editingUid = null;
  const reply = { uid: uid(), role: "assistant", content: "", pending: true };
  convo.messages.push(reply);
  touchConvo(convo);
  renderChat();
  persist();
  chat(convo, reply);
}

// startEdit swaps a user message for an inline textarea (see buildEditBox).
function startEdit(convo, idx) {
  if (!convo || activeStream) return;
  const msg = convo.messages[idx];
  if (!msg || msg.role !== "user" || msg.pending) return;
  editingUid = msgUid(msg);
  renderChat();
  const ta = $("#chat").querySelector(".edit-box textarea");
  if (ta) {
    ta.focus();
    ta.setSelectionRange(ta.value.length, ta.value.length);
  }
}

// Saves the edited text. The turns that followed were built on the old text,
// so they are dropped and the model answers again; an unchanged save just
// closes the editor.
function saveEdit(idx) {
  const convo = currentConvo();
  const msg = convo && convo.messages[idx];
  if (!msg) return;
  const ta = $("#chat").querySelector(".edit-box textarea");
  const text = (ta ? ta.value : msg.content).replace(/\s+$/, "");
  editingUid = null;
  if (text && text !== msg.content) {
    msg.content = text;
    convo.messages.length = idx + 1;
    const reply = { uid: uid(), role: "assistant", content: "", pending: true };
    convo.messages.push(reply);
    touchConvo(convo);
    renderChat();
    persist();
    chat(convo, reply);
  } else {
    touchConvo(convo);
    renderChat();
    persist();
  }
}

function cancelEdit() {
  editingUid = null;
  renderChat();
}

// The inline editor for a user message: textarea plus save/cancel. Save
// (button, Enter, or Cmd/Ctrl+Enter) rewrites the message and re-sends it;
// Shift+Enter inserts a newline; Escape cancels. The textarea grows with
// its content.
function buildEditBox(m, idx) {
  const box = document.createElement("div");
  box.className = "edit-box";
  const ta = document.createElement("textarea");
  ta.value = m.content || "";
  ta.rows = Math.min(12, Math.max(2, (m.content || "").split("\n").length));
  const grow = () => {
    ta.style.height = "auto";
    ta.style.height = Math.min(window.innerHeight * 0.5, ta.scrollHeight) + "px";
  };
  ta.addEventListener("input", grow);
  ta.addEventListener("keydown", (e) => {
    if ((e.metaKey || e.ctrlKey) && e.key === "Enter") {
      e.preventDefault();
      saveEdit(idx);
    } else if (e.key === "Enter" && !e.shiftKey) {
      e.preventDefault();
      saveEdit(idx);
    } else if (e.key === "Escape") {
      e.preventDefault();
      cancelEdit();
    }
  });
  const actions = document.createElement("div");
  actions.className = "edit-actions";
  const cancel = document.createElement("button");
  cancel.type = "button";
  cancel.className = "msg-act edit-cancel";
  cancel.title = "Cancel editing";
  cancel.textContent = "cancel";
  const save = document.createElement("button");
  save.type = "button";
  save.className = "msg-act edit-save";
  save.title = "Save and re-send";
  save.textContent = "save";
  save.dataset.idx = idx;
  actions.append(cancel, save);
  box.append(ta, actions);
  requestAnimationFrame(grow);
  return box;
}

function deleteMessage(convo, idx) {
  if (!convo || idx < 0 || idx >= convo.messages.length) return;
  dropConvoFiles({ messages: [convo.messages[idx]] });
  convo.messages.splice(idx, 1);
  if (!convo.messages.length) {
    convos = convos.filter((c) => c.id !== convo.id);
    currentId = convos.length ? convos[0].id : null;
  } else {
    touchConvo(convo);
  }
  persist();
  syncDeepFromConvo();
  renderSidebar();
  renderChat();
}

// Regenerate an assistant answer. Later turns were built on the old one,
// so they are dropped and the answer is redone from that point.
function retryMessage(convo, idx) {
  if (!convo || activeStream) return;
  const msg = convo.messages[idx];
  if (!msg || msg.role !== "assistant" || msg.pending) return;
  convo.messages.length = idx + 1;
  msg.content = "";
  msg.reasoning = "";
  msg.activity = null;
  msg.usage = null;
  msg.followups = null;
  if (msg.uid) narratedCache.delete(msg.uid); // regenerate also redoes the narration
  msg.aborted = false;
  msg.elapsedMs = 0;
  msg.thoughtsOpen = false;
  msg.pending = true;
  renderChat();
  persist();
  chat(convo, msg);
}

async function send() {
  const text = $("#input").value.trim();
  if ((!text && !attachments.length && !dataFiles.length) || activeStream) return;

  const convo = ensureConvo();
  const hadTitle = !!convo.title;
  const userMsg = { uid: uid(), role: "user", content: text };
  if (attachments.length) userMsg.images = attachments.slice();
  if (dataFiles.length) userMsg.files = dataFiles.map((f) => ({ name: f.name, mime: f.mime, dataUrl: f.dataUrl, size: f.size }));
  convo.messages.push(userMsg);
  // Placeholder title from the prompt; once the answer arrives,
  // maybeTitle() replaces it with a model-written title built from both
  // messages. Follow-up turns keep the existing title.
  if (!hadTitle) {
    convo.title = (text || "media").replace(/\s+/g, " ").slice(0, 48);
  }
  touchConvo(convo);

  $("#input").value = "";
  autoGrow();
  attachments = [];
  dataFiles = [];
  renderAttachments();
  autoGrow();
  hideNotice();

  const msg = { uid: uid(), role: "assistant", content: "", pending: true };
  convo.messages.push(msg);
  renderChat();
  persist();

  if (deepResearch) {
    await deepResearchRun(convo, userMsg, msg);
    return;
  }
  await chat(convo, msg);
}

// deepResearchRun posts the question to /api/research and polls the job
// until it finishes; the report lands in the assistant message. The job is
// independent of the chat stream, so the user can keep chatting meanwhile.
async function deepResearchRun(convo, userMsg, msg) {
  const researchText = userMsg.content || (userMsg.files && userMsg.files.length ? "Research the attached files." : "");
  msg.research = { id: null, status: "queued", steps: [] };
  scheduleRender();
  let jobId = null;
  try {
    const body = { query: researchText, model: modelValue() || undefined };
    // Attached documents ride along so the research is grounded in them.
    if (userMsg.files && userMsg.files.length) {
      body.files = userMsg.files.map((f) => ({
        name: f.name,
        mime: f.mime,
        data_b64: f.dataUrl.slice(f.dataUrl.indexOf(",") + 1),
      }));
    }
    const res = await fetch("/api/research", {
      method: "POST",
      headers: Object.assign({ "Content-Type": "application/json" }, engineHeaders()),
      body: JSON.stringify(body),
    });
    if (!res.ok) {
      const data = await res.json().catch(() => ({}));
      throw new Error((data.error && data.error.message) || "HTTP " + res.status);
    }
    jobId = (await res.json()).id;
    msg.research.id = jobId;
  } catch (err) {
    msg.research.status = "error";
    msg.research.error = String(err.message || err);
    msg.pending = false;
    scheduleRender();
    return;
  }

  const poll = async () => {
    let job = null;
    try {
      const res = await fetch("/api/research/" + encodeURIComponent(jobId), { headers: engineHeaders() });
      if (!res.ok) throw new Error("HTTP " + res.status);
      job = await res.json();
    } catch (err) {
      // transient poll failures are retried on the next tick
      msg.research.error = String(err.message || err);
      setTimeout(poll, 4000);
      return;
    }
    msg.research.status = job.status;
    msg.research.steps = job.steps || [];
    msg.research.error = job.error || "";
    if (job.status === "done") {
      msg.content = job.report || "(empty report)";
      msg.pending = false;
      scheduleRender();
      maybeTitle(convo);
      persist();
      loadFollowups(convo, msg);
      return;
    }
    if (job.status === "error") {
      msg.content = "Research failed: " + (job.error || "unknown error");
      msg.pending = false;
      scheduleRender();
      persist();
      return;
    }
    scheduleRender();
    setTimeout(poll, 2000);
  };
  poll();
}

async function chat(convo, msg) {
  const body = { stream: true, messages: buildMessages(convo) };
  const model = modelValue();
  if (model) body.model = model;
  if (settings.temperature !== "") body.temperature = Number(settings.temperature);
  if (settings.maxTokens !== "") body.max_tokens = Number(settings.maxTokens);
  if (settings.thinking) body.reasoning_effort = settings.thinking;
  body.stream_options = { include_usage: true };
  // Data files and images attached to the LAST user message ride along, so
  // the server stores them in the conversation's file store for the code
  // interpreter (run_python and list_files see them as ordinary files).
  if (hasPybox) {
    const entries = lastUserFiles(convo).map((f) => ({
      name: f.name,
      mime: f.mime,
      data_b64: f.dataUrl.slice(f.dataUrl.indexOf(",") + 1),
    }));
    lastUserImages(convo).forEach((u, i) => {
      entries.push({
        name: "image_" + (i + 1) + "." + imageExt(u),
        mime: imageMime(u),
        data_b64: u.slice(u.indexOf(",") + 1),
      });
    });
    if (entries.length) body.files = entries;
  }

  const controller = new AbortController();
  activeStream = { controller, convo, msg };
  setStreamingUI(true);
  const t0 = performance.now();

  try {
    const res = await fetch("/api/chat", {
      method: "POST",
      headers: Object.assign({ "Content-Type": "application/json" }, engineHeaders()),
      body: JSON.stringify(body),
      signal: controller.signal,
    });

    if (res.status === 401) {
      const data = await res.json().catch(() => ({}));
      convo.messages = convo.messages.filter((m) => m !== msg);
      askForKey(data.error && data.error.message, () => {
        const m = { uid: uid(), role: "assistant", content: "", pending: true };
        convo.messages.push(m);
        renderChat();
        chat(convo, m);
      });
      return;
    }

    if (!res.ok || !res.body) {
      const data = await res.json().catch(() => ({}));
      throw new Error((data.error && data.error.message) || "HTTP " + res.status);
    }

    // engines that ignore stream:true answer with plain JSON
    if ((res.headers.get("Content-Type") || "").includes("application/json")) {
      const data = await res.json();
      const choice = data.choices && data.choices[0];
      const text = choice && choice.message && choice.message.content;
      if (text) msg.content = text;
      const reasoning = choice && choice.message && reasoningText(choice.message.reasoning_content || choice.message.reasoning);
      if (reasoning) msg.reasoning = reasoning;
      if (data.usage) {
        msg.usage = {
          prompt: data.usage.prompt_tokens || 0,
          completion: data.usage.completion_tokens || 0,
        };
      }
      return;
    }

    const reader = res.body.getReader();
    const decoder = new TextDecoder();
    let buf = "";
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      buf += decoder.decode(value, { stream: true });
      let sep;
      while ((sep = buf.indexOf("\n\n")) !== -1) {
        const event = buf.slice(0, sep);
        buf = buf.slice(sep + 2);
        for (const line of event.split("\n")) {
          if (!line.startsWith("data:")) continue;
          const payload = line.slice(5).trim();
          if (!payload || payload === "[DONE]") continue;
          try {
            const j = JSON.parse(payload);
            const delta = j.choices && j.choices[0] && j.choices[0].delta;
            if (delta) {
              if (typeof delta.content === "string" && delta.content) {
                msg.content += delta.content;
                scheduleRender();
              }
              let reasoning = delta.reasoning_content || delta.reasoning || delta.thinking;
              if (reasoning && typeof reasoning === "object") reasoning = reasoning.text;
              if (typeof reasoning === "string" && reasoning) {
                msg.reasoning = (msg.reasoning || "") + reasoning;
                scheduleRender();
              }
            }
            if (j.usage) {
              msg.usage = {
                prompt: j.usage.prompt_tokens || 0,
                completion: j.usage.completion_tokens || 0,
              };
              scheduleRender();
            }
            if (j.tool) {
              const t = j.tool;
              msg.activity = msg.activity || [];
              let entry = null;
              for (const a of msg.activity) {
                if (a.id === t.id) entry = a;
              }
              if (!entry) {
                entry = { id: t.id, name: t.name, args: t.args || {}, result: "" };
                msg.activity.push(entry);
              }
              if (t.phase === "result") entry.result = t.result || "";
              scheduleRender();
            }
          } catch {
            // keep-alive comment or non-JSON line; ignore
          }
        }
      }
    }
  } catch (err) {
    if (err.name !== "AbortError") showNotice(err.message || String(err));
    if (!msg.content) msg.aborted = true;
  } finally {
    msg.pending = false;
    msg.elapsedMs = Math.max(1, Math.round(performance.now() - t0));
    activeStream = null;
    setStreamingUI(false);
    touchConvo(convo);
    maybeTitle(convo);
    renderChat();
    renderSidebar();
    persist();
    if (msg.content && !msg.aborted) loadFollowups(convo, msg);
    if (settings.speak && msg.content && !msg.aborted) {
      speakAt(convo.messages.indexOf(msg));
    }
  }
}

// Asks the engine for clickable follow-up questions for the last answer.
// Best effort: failures are ignored, the chips just never appear.
async function loadFollowups(convo, msg) {
  try {
    const body = { messages: buildMessages(convo) };
    const model = modelValue();
    if (model) body.model = model;
    const res = await fetch("/api/followups", {
      method: "POST",
      headers: Object.assign({ "Content-Type": "application/json" }, engineHeaders()),
      body: JSON.stringify(body),
    });
    if (!res.ok) return;
    const j = await res.json();
    if (j.followups && j.followups.length) {
      msg.followups = j.followups;
      persist();
      renderChat();
    }
  } catch {
    // follow-ups are best effort
  }
}

// --------------------------------------------------------------- events

function autoGrow() {
  const el = $("#input");
  el.style.height = "auto";
  // scrollHeight excludes the border; box-sizing is border-box, add it back
  const h = el.scrollHeight + (el.offsetHeight - el.clientHeight);
  // prefer visualViewport.height (updates live during pull-to-refresh)
  const vh = window.visualViewport ? window.visualViewport.height : window.innerHeight;
  el.style.height = Math.min(h, Math.floor(vh * 0.6)) + "px";
}

function applyTheme() {
  document.documentElement.dataset.theme = settings.theme;
  $("#toggle-theme").textContent = settings.theme === "dark" ? "Light mode" : "Dark mode";
  // charts read their colors from CSS vars at draw time; repaint on switch
  for (const w of stockWidgets.values()) {
    if (w.geom) w.redraw();
  }
  for (const w of weatherWidgets.values()) {
    w.redraw();
  }
  for (const w of chartWidgets.values()) {
    if (w.geom) w.redraw();
  }
  // mermaid reads the theme vars at render time; re-render every diagram
  mermaidStamp++;
  mermaidCache.clear();
  mermaidTheme();
  mountMermaid($("#chat"));
}

$("#send").addEventListener("click", () => {
  if (activeStream) activeStream.controller.abort();
  else send();
});

$("#input").addEventListener("input", autoGrow);

$("#input").addEventListener("keydown", (e) => {
  if (e.key === "Enter" && !e.shiftKey) {
    e.preventDefault();
    if (activeStream) activeStream.controller.abort();
    else send();
  }
});

$("#new-chat").addEventListener("click", () => {
  currentId = null;
  deepResearch = false;
  syncDeepBtn();
  renderSidebar();
  renderChat();
  closeSidebar();
  $("#input").focus();
});

$("#open-sidebar").addEventListener("click", () => document.body.classList.add("sidebar-open"));
$("#close-sidebar").addEventListener("click", closeSidebar);
$("#backdrop").addEventListener("click", closeSidebar);

$("#toggle-fullscreen").addEventListener("click", () => {
  if (!document.fullscreenElement) {
    document.documentElement.requestFullscreen();
  } else {
    document.exitFullscreen();
  }
});

// the export menu opens under the topbar button and closes on any outside
// click or menu pick
const exportBtn = $("#export");
const exportMenu = $("#export-menu");
exportBtn.addEventListener("click", (e) => {
  e.stopPropagation();
  exportMenu.hidden = !exportMenu.hidden;
  exportBtn.setAttribute("aria-expanded", String(!exportMenu.hidden));
});
document.addEventListener("click", (e) => {
  if (!exportMenu.contains(e.target) && e.target !== exportBtn) {
    exportMenu.hidden = true;
    exportBtn.setAttribute("aria-expanded", "false");
  }
});
exportMenu.addEventListener("click", (e) => {
  const item = e.target.closest("[data-fmt]");
  if (!item) return;
  exportMenu.hidden = true;
  exportBtn.setAttribute("aria-expanded", "false");
  exportConvo(item.dataset.fmt);
});

$("#toggle-theme").addEventListener("click", () => {
  settings.theme = settings.theme === "dark" ? "light" : "dark";
  saveSettings();
  applyTheme();
});

$("#open-settings").addEventListener("click", () => {
  $("#set-engine").value = settings.engineUrl;
  $("#set-key").value = settings.apiKey;
  $("#set-system").value = settings.systemPrompt;
  $("#set-temp").value = settings.temperature;
  $("#set-maxtok").value = settings.maxTokens;
  const wt = $("#set-webtools");
  wt.disabled = !hasSearch;
  wt.checked = hasSearch && settings.webTools !== false;
  $("#set-speak").checked = settings.speak === true;
  $("#set-tts-engine").value = settings.ttsEngine === "kokoro" ? "kokoro" : "browser";
  $("#set-tts-key").value = settings.ttsKey;
  $("#set-tts-voice").value = settings.ttsVoice || "";
  $("#set-stt-engine").value = settings.sttEngine === "wyoming" ? "wyoming" : "browser";
  $("#set-stt-url").value = settings.sttUrl || "";
  $("#set-memento-key").value = settings.mementoKey || "";
  updateTtsKeyState();
  updateSttUrlState();
  settingsDialog.showModal();
});

// the kokoro key and voice only matter when kokoro is the read-aloud engine
function updateTtsKeyState() {
  const kokoro = $("#set-tts-engine").value === "kokoro";
  $("#set-tts-key-label").hidden = !kokoro;
  $("#set-tts-voice-label").hidden = !kokoro;
  if (kokoro) loadKokoroVoices();
}

// The voice list comes from the kokoro server so installs with custom voices
// see them; KOKORO_FALLBACK_VOICES is only used when the fetch fails.
// Fetched once per session — the voice list rarely changes.
const KOKORO_FALLBACK_VOICES = [
  "af_heart", "af_bella", "af_nicole", "af_sarah", "af_sky",
  "am_adam", "am_michael", "am_fenrir", "am_liam",
  "bf_emma", "bf_isabella", "bf_lily",
  "bm_daniel", "bm_finn", "bm_george", "bm_lewis",
];
let kokoroVoices = null;
let kokoroVoicesLoaded = false;
async function loadKokoroVoices() {
  if (kokoroVoicesLoaded) return;
  kokoroVoicesLoaded = true;
  try {
    const headers = {};
    if (settings.ttsKey) headers["X-Web-Tts-Key"] = settings.ttsKey;
    const res = await fetch("/api/tts/voices", { headers });
    if (!res.ok) return;
    const j = await res.json().catch(() => ({}));
    const voices = (j.voices || []).filter((v) => typeof v === "string" && v);
    if (voices.length) {
      kokoroVoices = voices;
      renderVoiceList(); // refresh if the list is open
    }
  } catch {
    // keep the fallback list
  }
}

// Voice picker: a filtered dropdown over the kokoro voices. Typing any other
// name is fine too — the input value is what gets used, the list only helps.
function renderVoiceList() {
  const input = $("#set-tts-voice");
  const list = $("#kokoro-voice-list");
  if (!input || !list || list.hidden) return;
  const q = input.value.trim().toLowerCase();
  const voices = (kokoroVoices || KOKORO_FALLBACK_VOICES).filter((v) => !q || v.toLowerCase().includes(q));
  list.textContent = "";
  for (const v of voices) {
    const o = document.createElement("div");
    o.className = "combo-item";
    o.setAttribute("role", "option");
    o.textContent = v;
    o.addEventListener("mousedown", (e) => { // mousedown so it beats blur
      e.preventDefault();
      input.value = v;
      hideVoiceList();
    });
    list.append(o);
  }
  if (!voices.length) {
    const empty = document.createElement("div");
    empty.className = "combo-item combo-empty";
    empty.textContent = q ? "no match — Enter uses \u201c" + input.value.trim() + "\u201d" : "no voices found";
    list.append(empty);
  }
}

function showVoiceList() {
  $("#kokoro-voice-list").hidden = false;
  $("#set-tts-voice").setAttribute("aria-expanded", "true");
  renderVoiceList();
}

function hideVoiceList() {
  $("#kokoro-voice-list").hidden = true;
  $("#set-tts-voice").setAttribute("aria-expanded", "false");
}

$("#set-tts-voice").addEventListener("focus", showVoiceList);
$("#set-tts-voice").addEventListener("input", showVoiceList);
$("#set-tts-voice").addEventListener("blur", hideVoiceList);
$("#set-tts-voice").addEventListener("keydown", (e) => {
  if (e.key === "Escape") hideVoiceList();
});

// the wyoming URL only matters when wyoming is the speech-to-text engine
function updateSttUrlState() {
  $("#set-stt-url-label").hidden = $("#set-stt-engine").value !== "wyoming";
}

$("#set-tts-engine").addEventListener("change", updateTtsKeyState);
$("#set-stt-engine").addEventListener("change", updateSttUrlState);

settingsDialog.addEventListener("close", () => {
  if (settingsDialog.returnValue === "share") {
    openShareDialog(); // shares the saved settings
    return;
  }
  if (settingsDialog.returnValue !== "save") return;
  settings.engineUrl = $("#set-engine").value.trim();
  settings.apiKey = $("#set-key").value.trim();
  settings.systemPrompt = $("#set-system").value;
  settings.temperature = $("#set-temp").value.trim();
  settings.maxTokens = $("#set-maxtok").value.trim();
  settings.webTools = $("#set-webtools").checked && hasSearch;
  settings.speak = $("#set-speak").checked;
  settings.ttsEngine = $("#set-tts-engine").value === "kokoro" ? "kokoro" : "browser";
  settings.ttsKey = $("#set-tts-key").value.trim();
  settings.ttsVoice = $("#set-tts-voice").value.trim();
  settings.sttEngine = $("#set-stt-engine").value === "wyoming" ? "wyoming" : "browser";
  settings.sttUrl = $("#set-stt-url").value.trim();
  settings.mementoKey = $("#set-memento-key").value.trim();
  updateMicState();
  const tsel = $("#set-thinking");
  const ttext = $("#set-thinking-text");
  if (tsel) settings.thinking = tsel.value;
  else if (ttext) settings.thinking = ttext.value.trim();
  saveSettings();
  loadModels();
  loadCaps();
});

// ------------------------------------------------------- share via QR

// Settings travel to another device as an encrypted URL fragment: the QR
// carries only ciphertext; the short numeric key is typed on the receiving
// device, so it never appears in the QR (or the URL history).
const shareDialog = $("#share-dialog");
const importDialog = $("#import-dialog");
let shareKey = "";

function randomShareKey() {
  const d = crypto.getRandomValues(new Uint8Array(8));
  return [...d].map((n) => String(n % 10)).join("");
}

function b64url(bytes) {
  let s = "";
  for (const b of bytes) s += String.fromCharCode(b);
  return btoa(s).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

function unb64url(s) {
  s = s.replace(/-/g, "+").replace(/_/g, "/");
  while (s.length % 4) s += "=";
  const bin = atob(s);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i += 1) out[i] = bin.charCodeAt(i);
  return out;
}

async function deriveShareKey(key, salt) {
  const material = await crypto.subtle.importKey("raw", new TextEncoder().encode(key), "PBKDF2", false, ["deriveKey"]);
  return crypto.subtle.deriveKey(
    { name: "PBKDF2", salt, iterations: 150000, hash: "SHA-256" },
    material,
    { name: "AES-GCM", length: 256 },
    false,
    ["encrypt", "decrypt"]
  );
}

async function renderShareQr() {
  const salt = crypto.getRandomValues(new Uint8Array(16));
  const iv = crypto.getRandomValues(new Uint8Array(12));
  const k = await deriveShareKey(shareKey, salt);
  const ct = new Uint8Array(
    await crypto.subtle.encrypt({ name: "AES-GCM", iv }, k, new TextEncoder().encode(JSON.stringify(settings)))
  );
  const all = new Uint8Array(salt.length + iv.length + ct.length);
  all.set(salt, 0);
  all.set(iv, salt.length);
  all.set(ct, salt.length + iv.length);
  const url = location.origin + "/#cfg=" + b64url(all);
  const qr = qrcode(0, "M");
  qr.addData(url);
  qr.make();
  $("#share-qr").innerHTML = qr.createSvgTag({ cellSize: 4, margin: 2, scalable: true });
}

async function openShareDialog() {
  if (!crypto.subtle) {
    showNotice("Share needs a secure context (WebCrypto).");
    return;
  }
  shareKey = randomShareKey();
  $("#share-key").textContent = shareKey;
  await renderShareQr();
  shareDialog.showModal();
}

$("#share-regen").addEventListener("click", async () => {
  shareKey = randomShareKey();
  $("#share-key").textContent = shareKey;
  await renderShareQr();
});

// Import: a #cfg=<payload> fragment in the URL opens the key dialog.
let pendingCfg = null;

async function importFromUrl() {
  const m = location.hash.match(/^#cfg=(.+)$/);
  if (!m) return;
  pendingCfg = m[1];
  $("#import-error").hidden = true;
  $("#import-key").value = "";
  importDialog.showModal();
}

importDialog.addEventListener("close", async () => {
  if (importDialog.returnValue !== "import" || !pendingCfg) return;
  const err = $("#import-error");
  let imported;
  try {
    const all = unb64url(pendingCfg);
    const salt = all.slice(0, 16);
    const iv = all.slice(16, 28);
    const ct = all.slice(28);
    const k = await deriveShareKey($("#import-key").value.trim(), salt);
    const pt = await crypto.subtle.decrypt({ name: "AES-GCM", iv }, k, ct);
    imported = JSON.parse(new TextDecoder().decode(pt));
  } catch {
    err.textContent = "Wrong key?";
    err.hidden = false;
    importDialog.showModal(); // let them retry; pendingCfg stays for another try
    return;
  }
  pendingCfg = null;
  Object.assign(settings, imported);
  saveSettings();
  applyTheme();
  loadModels();
  loadCaps();
  history.replaceState(null, "", location.pathname + location.search);
  showNotice("Settings imported.");
});

// Full-page overlay for big SVGs and images.
function openOverlay(html) {
  const overlay = $("#svg-overlay");
  overlay.querySelector(".svg-overlay-body").innerHTML = html;
  overlay.hidden = false;
}

function openSvgOverlay(code) {
  openOverlay(sanitizeSvg(code));
}

function closeSvgOverlay() {
  const overlay = $("#svg-overlay");
  overlay.hidden = true;
  overlay.querySelector(".svg-overlay-body").innerHTML = "";
}

$("#svg-overlay").addEventListener("click", (e) => {
  if (e.target.closest(".svg-overlay-close") || e.target === $("#svg-overlay")) closeSvgOverlay();
});

document.addEventListener("keydown", (e) => {
  if (e.key === "Escape" && !$("#svg-overlay").hidden) closeSvgOverlay();
});

// image attachments: file picker, paste and drag & drop
$("#attach").addEventListener("click", () => $("#attach-file").click());
$("#attach-file").addEventListener("change", (e) => {
  addFiles(e.target.files);
  e.target.value = "";
});

// "take photo" opens the camera directly on phones; the plain picker only
// offers files that were already taken.
$("#attach-cam").addEventListener("click", () => $("#attach-cam-file").click());
$("#attach-cam-file").addEventListener("change", (e) => {
  addFiles(e.target.files);
  e.target.value = "";
});

document.addEventListener("paste", (e) => {
  if (!e.clipboardData) return;
  const files = [];
  for (const item of e.clipboardData.items) {
    if (item.type.startsWith("image/")) {
      const f = item.getAsFile();
      if (f) files.push(f);
    }
  }
  if (files.length) {
    e.preventDefault();
    addFiles(files);
  }
});

document.addEventListener("dragover", (e) => {
  e.preventDefault();
  $("#composer").classList.add("dragover");
});
document.addEventListener("dragleave", (e) => {
  if (e.target === document.documentElement) $("#composer").classList.remove("dragover");
});
document.addEventListener("drop", (e) => {
  e.preventDefault();
  $("#composer").classList.remove("dragover");
  const files = Array.from((e.dataTransfer && e.dataTransfer.files) || []).filter(
    (f) => f.type.startsWith("image/") || (hasPybox && isDataFile(f)),
  );
  if (files.length) addFiles(files);
});

// deep research toggle (DeepSeek style): when on, send runs the async
// research job instead of a normal chat completion.
function syncDeepBtn() {
  const btn = $("#deep-research");
  btn.classList.toggle("active", deepResearch);
  btn.setAttribute("aria-pressed", deepResearch ? "true" : "false");
}
$("#deep-research").addEventListener("click", () => {
  deepResearch = !deepResearch;
  const c = currentConvo();
  if (c) { c.deepResearch = deepResearch; persist(); }
  syncDeepBtn();
  $("#input").focus();
});

$("#chat").addEventListener("click", (e) => {
  const xbtn = e.target.closest(".expand");
  if (xbtn) {
    openSvgOverlay(xbtn.dataset.code);
    return;
  }
  const pv = e.target.closest(".svg-preview");
  if (pv) {
    openSvgOverlay(pv.dataset.code || "");
    return;
  }
  const pbtn = e.target.closest(".preview");
  if (pbtn) {
    const box = pbtn.closest(".codeblock");
    if (box) {
      const show = box.classList.toggle("show-svg");
      if (show) {
        closedPreviews.delete(pbtn.dataset.code);
        pbtn.textContent = "code";
      } else {
        closedPreviews.add(pbtn.dataset.code);
        pbtn.textContent = "preview";
      }
    }
    return;
  }
  const chip = e.target.closest(".followup");
  if (chip) {
    $("#input").value = chip.textContent;
    send();
    return;
  }
  const rbtn = e.target.closest(".msg-retry");
  if (rbtn) {
    retryMessage(currentConvo(), Number(rbtn.dataset.idx));
    return;
  }
  const rsbtn = e.target.closest(".msg-resend");
  if (rsbtn) {
    resendMessage(currentConvo(), Number(rsbtn.dataset.idx));
    return;
  }
  const ebtn = e.target.closest(".msg-edit");
  if (ebtn) {
    startEdit(currentConvo(), Number(ebtn.dataset.idx));
    return;
  }
  const esbtn = e.target.closest(".edit-save");
  if (esbtn) {
    saveEdit(Number(esbtn.dataset.idx));
    return;
  }
  const ecanbtn = e.target.closest(".edit-cancel");
  if (ecanbtn) {
    cancelEdit();
    return;
  }
  const dbtn = e.target.closest(".msg-del");
  if (dbtn) {
    deleteMessage(currentConvo(), Number(dbtn.dataset.idx));
    return;
  }
  const mbtn = e.target.closest(".copy-msg");
  if (mbtn) {
    navigator.clipboard.writeText(mbtn.dataset.text || "").then(() => {
      mbtn.textContent = "copied";
      setTimeout(() => { mbtn.textContent = "copy"; }, 1200);
    });
    return;
  }
  const spbtn = e.target.closest(".msg-speak");
  if (spbtn) {
    const idx = Number(spbtn.dataset.idx);
    if (speakCtl && speakCtl.idx === idx) stopSpeaking();
    else speakAt(idx);
    return;
  }
  const btn = e.target.closest(".copy");
  if (!btn) return;
  navigator.clipboard.writeText(btn.dataset.code || "").then(() => {
    btn.textContent = "copied";
    setTimeout(() => (btn.textContent = "copy"), 1200);
  });
});

// ------------------------------------------------------------------ init

function init() {
  applyTheme();
  updateMicState();
  // ?autostt=1 starts dictation right away (handy for testing the wave)
  if (location.search.includes("autostt")) startStt();
  currentId = null; // always open a fresh chat; old conversations stay in the sidebar
  renderSidebar();
  renderChat();
  loadModels();
  loadCaps();
  importFromUrl(); // #cfg=... from a shared QR opens the key dialog
  if (location.hash === "#settings" || location.hash === "#settings-all") $("#open-settings").click(); // dev shortcut
  if (location.hash === "#settings-all") {
    document.querySelectorAll("#settings-dialog details").forEach((d) => { d.open = true; });
  }

  // keep the composer visible when Chrome resizes the viewport
  // (pull-to-refresh, URL bar show/hide, keyboard, etc.)
  //
  // 100dvh is based on the *initial* viewport size (URL bar hidden = largest).
  // When Chrome reveals the URL bar (pull-to-refresh), the visual viewport
  // shrinks but the layout viewport stays at the large size, so #app extends
  // below the visible area and the composer gets clipped.
  //
  // Fix: set --app-height to the *current* visual viewport height so the
  // layout always fits inside what the user can actually see.
  function syncAppHeight() {
    const h = window.visualViewport ? window.visualViewport.height : window.innerHeight;
    document.documentElement.style.setProperty("--app-height", h + "px");
  }
  syncAppHeight();
  window.addEventListener("resize", syncAppHeight);
  if (window.visualViewport) {
    window.visualViewport.addEventListener("resize", syncAppHeight);
  }

  fetch("/api/config")
    .then((r) => r.json())
    .then((cfg) => {
      if (cfg.engine) $("#set-engine").placeholder = cfg.engine;
      if (cfg.hasKey) $("#set-key").placeholder = "using the server key";
      if (cfg.hasTtsKey) $("#set-tts-key").placeholder = "using the server key";
      if (cfg.sttUrl) $("#set-stt-url").placeholder = cfg.sttUrl;
      serverSttUrl = cfg.sttUrl || "";
      updateMicState();
      hasSearch = !!cfg.hasSearch;
      hasPybox = !!cfg.hasPybox;
      // without the sandbox the picker only offers images: data files would
      // be dropped silently otherwise.
      $("#attach-file").accept = hasPybox ? DATA_FILE_ACCEPT : "image/*";
      const wt = $("#set-webtools");
      wt.disabled = !hasSearch;
      if (!hasSearch) wt.checked = false;
      $("#deep-research").hidden = !hasSearch;
      syncDeepBtn();
    })
    .catch(() => {});
}

init();