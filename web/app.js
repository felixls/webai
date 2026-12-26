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

function uid() {
  return crypto.randomUUID
    ? crypto.randomUUID()
    : Date.now().toString(36) + Math.random().toString(36).slice(2);
}

// ---------------------------------------------------------------- state

const settings = Object.assign(
  { engineUrl: "", apiKey: "", model: "", systemPrompt: "", temperature: "", maxTokens: "", thinking: "", webTools: true, theme: "dark", speak: false, ttsEngine: "browser", ttsKey: "" },
  store.get("webai.settings", {})
);
let convos = store.get("webai.convos", []);
// hasSearch is reported by the server (/api/config): web tools only work
// when a search API is configured there.
let hasSearch = false;
let currentId = store.get("webai.currentId", null);
let activeStream = null; // { controller }
let keyRetry = null;
let capsLevels = []; // reasoning_effort levels the engine advertises
let ctxSize = 0; // context window size, when the engine reports one

// ------------------------------------------------------------- read aloud

let speakCtl = null; // { idx, stop() } for the message currently read aloud
let speakToken = 0; // guards async kokoro fetches against stop/re-speak

// Strips markdown so an answer sounds natural when read aloud. Code fences
// keep their content; links keep their text.
function speakableText(md) {
  let s = md;
  s = s.replace(/```[^\n`]*\n?([\s\S]*?)(?:```|$)/g, "\n$1\n");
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
  const res = await fetch("/api/tts", {
    method: "POST",
    headers,
    body: JSON.stringify({ text }),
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
  const text = speakableText(messageView(msg).content);
  if (!text) return;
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
  convo = { id: uid(), title: "", messages: [], updatedAt: Date.now() };
  convos.unshift(convo);
  currentId = convo.id;
  renderSidebar();
  return convo;
}

function engineHeaders() {
  const h = {};
  if (settings.engineUrl) h["X-Engine-Url"] = settings.engineUrl;
  if (settings.apiKey) h["X-Engine-Key"] = settings.apiKey;
  if (settings.webTools !== false && hasSearch) h["X-Web-Tools"] = "1";
  return h;
}

// ----------------------------------------------------------- attachments

const MAX_IMG_DIM = 1280;
let attachments = []; // image data URLs pending for the next message

// Downscale large images so conversations stay inside the localStorage
// quota; small files are kept as-is to preserve crispness.
function fileToDataUrl(file) {
  return new Promise((resolve, reject) => {
    const fr = new FileReader();
    fr.onload = () => resolve(fr.result);
    fr.onerror = () => reject(fr.error);
    fr.readAsDataURL(file);
  }).then((dataUrl) => {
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

async function addFiles(fileList) {
  for (const file of fileList) {
    try {
      if (file.type.startsWith("image/")) {
        attachments.push(await fileToDataUrl(file));
      }
    } catch {
      // unreadable file; skip it
    }
  }
  renderAttachments();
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
  strip.hidden = attachments.length === 0;
}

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

function renderMarkdown(src) {
  const blocks = [];
  src = src.replace(/```([^\n`]*)\n?([\s\S]*?)(?:\n?```|$)/g, (_, lang, code) => {
    blocks.push({ lang: lang.trim(), code: code.replace(/\n$/, "") });
    return "\u0000B" + (blocks.length - 1) + "\u0000";
  });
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

  return out.join("\n").replace(/\u0000B(\d+)\u0000/g, (_, n) => codeBlock(blocks[+n]));
}

// ------------------------------------------------------------- rendering

function renderSidebar() {
  const nav = $("#convo-list");
  nav.innerHTML = "";
  for (const c of convos) {
    const item = document.createElement("div");
    item.className = "convo" + (c.id === currentId ? " active" : "");

    const open = document.createElement("button");
    open.className = "convo-open";
    open.textContent = c.title || "(untitled)";
    open.addEventListener("click", () => {
      currentId = c.id;
      persist();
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
      convos = convos.filter((x) => x.id !== c.id);
      if (currentId === c.id) currentId = convos.length ? convos[0].id : null;
      persist();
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
  const q = String(args.query || args.url || "");
  return q.length > 70 ? q.slice(0, 67) + "..." : q;
}

// The web tools the model used during this answer, shown as small status
// rows above the content.
function toolActivity(m) {
  if (!m.activity || !m.activity.length) return null;
  const box = document.createElement("div");
  box.className = "tools-used";
  for (const a of m.activity) {
    const row = document.createElement("div");
    row.className = "tool-row";

    const name = document.createElement("span");
    name.className = "tool-name";
    name.textContent = a.name === "web_search" ? "search" : a.name === "web_fetch" ? "fetch" : a.name;

    const detail = document.createElement("span");
    detail.className = "tool-detail";
    detail.textContent = toolDetail(a);

    const status = document.createElement("span");
    status.className = "tool-status";
    status.textContent = a.result ? "ok" : "...";

    row.append(name, detail, status);
    box.appendChild(row);
  }
  return box;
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

    if (m.role === "assistant") {
      const tools = toolActivity(m);
      if (tools) art.append(tools);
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

    if (m.role === "user") {
      // user messages: plain right-aligned text, no bubble, no label
      art.append(content);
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
  if (renderQueued || !activeStream) return;
  renderQueued = true;
  requestAnimationFrame(() => {
    renderQueued = false;
    renderStreamingMsg();
  });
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
      art.insertBefore(det, art.querySelector(".content"));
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
      art.insertBefore(freshTools, art.querySelector(".content"));
    }
  } else if (tb) {
    tb.remove();
  }

  art.querySelector(".content").innerHTML = renderMarkdown(view.content);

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
  $("#model").classList.add("active");
  const search = $("#model-search");
  search.value = "";
  renderModelList("");
  // focus on the next tick: the opening click would otherwise bubble to the
  // document listener and close the popover right away
  setTimeout(() => search.focus(), 0);
}

function closeModelPop() {
  $("#model-pop").hidden = true;
  $("#model").classList.remove("active");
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

function deleteMessage(convo, idx) {
  if (!convo || idx < 0 || idx >= convo.messages.length) return;
  convo.messages.splice(idx, 1);
  if (!convo.messages.length) {
    convos = convos.filter((c) => c.id !== convo.id);
    currentId = convos.length ? convos[0].id : null;
  } else {
    touchConvo(convo);
  }
  persist();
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
  if ((!text && !attachments.length) || activeStream) return;

  const convo = ensureConvo();
  const userMsg = { role: "user", content: text };
  if (attachments.length) userMsg.images = attachments.slice();
  convo.messages.push(userMsg);
  if (!convo.title) convo.title = (text || "media").replace(/\s+/g, " ").slice(0, 48);
  touchConvo(convo);

  $("#input").value = "";
  autoGrow();
  attachments = [];
  renderAttachments();
  autoGrow();
  hideNotice();

  const msg = { role: "assistant", content: "", pending: true };
  convo.messages.push(msg);
  renderChat();
  persist();

  await chat(convo, msg);
}

async function chat(convo, msg) {
  const body = { stream: true, messages: buildMessages(convo) };
  const model = modelValue();
  if (model) body.model = model;
  if (settings.temperature !== "") body.temperature = Number(settings.temperature);
  if (settings.maxTokens !== "") body.max_tokens = Number(settings.maxTokens);
  if (settings.thinking) body.reasoning_effort = settings.thinking;
  body.stream_options = { include_usage: true };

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
        const m = { role: "assistant", content: "", pending: true };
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
  // grow with the content; cap at 60vh so huge pastes do not swallow the chat
  el.style.height = Math.min(h, Math.floor(window.innerHeight * 0.6)) + "px";
}

function applyTheme() {
  document.documentElement.dataset.theme = settings.theme;
  $("#toggle-theme").textContent = settings.theme === "dark" ? "Light mode" : "Dark mode";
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
  updateTtsKeyState();
  settingsDialog.showModal();
});

// the kokoro key only matters when kokoro is the read-aloud engine
function updateTtsKeyState() {
  $("#set-tts-key-label").hidden = $("#set-tts-engine").value !== "kokoro";
}

$("#set-tts-engine").addEventListener("change", updateTtsKeyState);

settingsDialog.addEventListener("close", () => {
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
  const tsel = $("#set-thinking");
  const ttext = $("#set-thinking-text");
  if (tsel) settings.thinking = tsel.value;
  else if (ttext) settings.thinking = ttext.value.trim();
  saveSettings();
  loadModels();
  loadCaps();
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
  const files = Array.from((e.dataTransfer && e.dataTransfer.files) || []).filter((f) => f.type.startsWith("image/"));
  if (files.length) addFiles(files);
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
  const spbtn = e.target.closest(".msg-speak");
  if (spbtn) {
    const idx = Number(spbtn.dataset.idx);
    if (speakCtl && speakCtl.idx === idx) stopSpeaking();
    else speakAt(idx);
    return;
  }
  const rbtn = e.target.closest(".msg-retry");
  if (rbtn) {
    retryMessage(currentConvo(), Number(rbtn.dataset.idx));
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
  currentId = null; // always open a fresh chat; old conversations stay in the sidebar
  renderSidebar();
  renderChat();
  loadModels();
  loadCaps();
  fetch("/api/config")
    .then((r) => r.json())
    .then((cfg) => {
      if (cfg.engine) $("#set-engine").placeholder = cfg.engine;
      if (cfg.hasKey) $("#set-key").placeholder = "using the server key";
      if (cfg.hasTtsKey) $("#set-tts-key").placeholder = "using the server key";
      hasSearch = !!cfg.hasSearch;
      const wt = $("#set-webtools");
      wt.disabled = !hasSearch;
      if (!hasSearch) wt.checked = false;
    })
    .catch(() => {});
}

init();