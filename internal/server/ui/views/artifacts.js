// Artifacts: documents, code, diagrams, spreadsheets and slides a model (or
// the user) wrote in a chat, shown beside it with their versions. Documents
// download as Word or PDF too, spreadsheets as Excel or CSV, and slides as
// PowerPoint or PDF (the server makes those files). Routes: #/chat/artifacts.
//
// Nothing a model wrote ever runs here. Markdown goes through markdown()
// and code is text. SVG is shown only as an <img> (browsers run no scripts
// and load nothing in an image). Mermaid source is turned into SVG by the
// vendored Mermaid inside a sandboxed frame (opaque origin, no network, no
// access to this page), and that SVG is again shown only as an image.
"use strict";

import { el, icon, api, seg, toast, errorText, modal, form, field, menu, relTime, fmtSize, markdown, copyText, emptyState } from "../lib.js";
import { route, page, setMain, helpLink } from "../shell.js";

export const KIND_NAMES = { markdown: "Document", code: "Code", svg: "Image", mermaid: "Diagram", sheet: "Spreadsheet", slides: "Slides" };
const KIND_ICONS = { markdown: "file", code: "code", svg: "layers", mermaid: "diff", sheet: "table", slides: "slides" };

// FORMATS are the files each kind downloads as, besides its source.
const FORMATS = {
  markdown: [["docx", "Word document (.docx)"], ["pdf", "PDF"]],
  sheet: [["xlsx", "Excel workbook (.xlsx)"], ["csv", "CSV"]],
  slides: [["pptx", "PowerPoint (.pptx)"], ["pdf", "PDF"]],
};
const SOURCE_NAMES = { markdown: "Markdown (.md)", slides: "Markdown (.md)", sheet: "Source (JSON or CSV)" };

export const kindLabel = (a) => (a.kind === "code" && a.language ? `${KIND_NAMES.code} · ${a.language}` : KIND_NAMES[a.kind] || a.kind);

// ---------- diagrams ----------

const darkTheme = () => {
  const t = document.documentElement.dataset.theme;
  return t ? t === "dark" : window.matchMedia("(prefers-color-scheme: dark)").matches;
};

// One hidden sandboxed frame draws every Mermaid diagram. Replies are
// accepted only from that frame's window.
let frame = null;
let ready = null;
const waiting = new Map();
let seq = 0;

function diagramFrame() {
  if (ready) return ready;
  ready = new Promise((resolve, reject) => {
    frame = el("iframe", { src: "/ui/frame/diagram.html", sandbox: "allow-scripts", title: "Diagram renderer", "aria-hidden": "true", tabindex: "-1", class: "diagram-frame" });
    const timer = window.setTimeout(() => { ready = null; frame.remove(); reject(new Error("The diagram renderer didn't load")); }, 20000);
    window.addEventListener("message", (ev) => {
      if (!frame || ev.source !== frame.contentWindow) return;
      const d = ev.data || {};
      if (d.ready === true) { window.clearTimeout(timer); resolve(); return; }
      const w = typeof d.id === "string" && waiting.get(d.id);
      if (!w) return;
      waiting.delete(d.id);
      if (typeof d.svg === "string") w.resolve(d.svg); else w.reject(new Error(typeof d.error === "string" ? d.error : "The diagram couldn't be drawn"));
    });
    document.body.append(frame);
  });
  return ready;
}

async function renderMermaid(code) {
  await diagramFrame();
  const id = `m${++seq}`;
  return new Promise((resolve, reject) => {
    waiting.set(id, { resolve, reject });
    frame.contentWindow.postMessage({ id, code, theme: darkTheme() ? "dark" : "light" }, "*");
    window.setTimeout(() => { if (waiting.delete(id)) reject(new Error("Drawing the diagram took too long")); }, 20000);
  });
}

// svgImage shows SVG text as an image: a blob URL, revoked when replaced.
function svgImage(svg, alt, cls) {
  const url = URL.createObjectURL(new Blob([svg], { type: "image/svg+xml" }));
  const img = el("img", { src: url, alt, class: `artifact-img${cls ? ` ${cls}` : ""}` });
  const free = () => URL.revokeObjectURL(url);
  img.addEventListener("load", free, { once: true });
  img.addEventListener("error", free, { once: true });
  return img;
}

// ---------- spreadsheets ----------

// parseCSV reads CSV (or tab-separated) text into rows.
function parseCSV(text) {
  const first = text.split("\n", 1)[0];
  const sep = (first.match(/\t/g) || []).length > (first.match(/,/g) || []).length ? "\t" : ",";
  const rows = [];
  let row = [], cell = "", quoted = false;
  for (let i = 0; i < text.length; i++) {
    const c = text[i];
    if (quoted) {
      if (c === '"' && text[i + 1] === '"') { cell += '"'; i++; } else if (c === '"') quoted = false; else cell += c;
    } else if (c === '"' && cell === "") quoted = true;
    else if (c === sep) { row.push(cell); cell = ""; }
    else if (c === "\n" || c === "\r") {
      if (c === "\r" && text[i + 1] === "\n") i++;
      row.push(cell); rows.push(row); row = []; cell = "";
    } else cell += c;
  }
  if (cell !== "" || row.length) { row.push(cell); rows.push(row); }
  return rows;
}

// parseSheet reads a spreadsheet artifact: {sheets: [{name, rows, ...}]}.
export function parseSheet(content) {
  const t = content.trim();
  if (t.startsWith("{") || t.startsWith("[")) {
    const v = JSON.parse(t);
    if (Array.isArray(v)) return [{ name: "Sheet1", rows: v, header: true }];
    const sheets = Array.isArray(v.sheets) ? v.sheets : [v];
    return sheets.map((s, i) => ({ name: s.name || `Sheet${i + 1}`, rows: Array.isArray(s.rows) ? s.rows : [], header: s.header !== false, formats: s.formats || {} }));
  }
  return [{ name: "Sheet1", rows: parseCSV(content), header: true, formats: {} }];
}

const colName = (c) => { let s = ""; for (c++; c > 0; c = Math.floor((c - 1) / 26)) s = String.fromCharCode(65 + ((c - 1) % 26)) + s; return s; };

const NUMBER_FORMATS = {
  currency: { "style": "currency", currency: "USD" }, dollars: { "style": "currency", currency: "USD" }, euro: { "style": "currency", currency: "EUR" },
  integer: { maximumFractionDigits: 0 }, number: { minimumFractionDigits: 2, maximumFractionDigits: 2 },
  decimal: { minimumFractionDigits: 2, maximumFractionDigits: 2 }, percent: { "style": "percent", minimumFractionDigits: 1 }, percentage: { "style": "percent", minimumFractionDigits: 1 },
};

function cellNode(v, format) {
  if (v === null || v === undefined) return el("td", {});
  if (typeof v === "number") {
    const f = NUMBER_FORMATS[String(format || "").toLowerCase()];
    return el("td", { class: "num", text: f ? new Intl.NumberFormat(undefined, f).format(v) : String(v) });
  }
  if (typeof v === "boolean") return el("td", { class: "num", text: v ? "TRUE" : "FALSE" });
  const s = String(v);
  if (s.length > 1 && s.startsWith("=")) return el("td", { class: "formula", title: "Formula: calculated when opened in Excel or another spreadsheet program", text: s });
  return el("td", { text: s.startsWith("'") ? s.slice(1) : s });
}

const MAX_ROWS = 500, MAX_COLS = 60;

function sheetView(content) {
  let sheets;
  try { sheets = parseSheet(content); } catch (e) { return el("p", { class: "error", text: `This spreadsheet can't be shown: ${errorText(e)}` }); }
  const box = el("div", { class: "sheet-view" });
  let cur = 0;
  const draw = () => {
    const s = sheets[cur];
    const cols = Math.min(MAX_COLS, Math.max(0, ...s.rows.map((r) => (Array.isArray(r) ? r.length : 0))));
    const head = el("tr", {}, el("th", { class: "corner" }), Array.from({ length: cols }, (_, c) => el("th", { text: colName(c) })));
    const body = s.rows.slice(0, MAX_ROWS).map((r, i) => {
      const cells = Array.isArray(r) ? r : [];
      return el("tr", { class: s.header && i === 0 ? "header" : "" }, el("th", { text: String(i + 1) }),
        Array.from({ length: cols }, (_, c) => cellNode(cells[c], s.header && i === 0 ? "" : (s.formats || {})[colName(c)])));
    });
    const more = s.rows.length > MAX_ROWS ? el("p", { class: "muted sm", text: `Showing ${MAX_ROWS} of ${s.rows.length} rows. Download it to see them all.` }) : null;
    const tabs = sheets.length > 1 ? el("div", { class: "seg sheet-tabs", role: "tablist" }, sheets.map((x, i) => el("button", { type: "button", role: "tab", class: `seg-btn${i === cur ? " on" : ""}`,
      "aria-selected": String(i === cur), text: x.name, onclick: () => { cur = i; draw(); } }))) : null;
    box.replaceChildren(tabs || "", el("div", { class: "sheet-scroll" }, el("table", { class: "sheet-table" }, el("thead", {}, head), el("tbody", {}, body))), more || "",
      el("p", { class: "muted sm", text: "Formulas are worked out when the file is opened in Excel or another spreadsheet program." }));
  };
  draw();
  return box;
}

// ---------- slides ----------

// splitSlides splits a deck at lines of --- outside code blocks, as the
// server does.
export function splitSlides(content) {
  const chunks = [[]];
  let fence = "";
  for (const line of content.replace(/\r\n/g, "\n").split("\n")) {
    const f = /^ {0,3}(`{3,}|~{3,})/.exec(line);
    if (!fence && f) fence = f[1][0].repeat(f[1].length);
    else if (fence && line.trim().startsWith(fence) && line.trim().split(fence[0]).join("") === "") fence = "";
    else if (!fence && /^\s*-{3,}\s*$/.test(line)) { chunks.push([]); continue; }
    chunks[chunks.length - 1].push(line);
  }
  return chunks.map((lines) => {
    let notes = "";
    const i = lines.findIndex((l) => /^\s*(speaker\s+)?notes?\s*:/i.test(l));
    if (i >= 0) { notes = [lines[i].replace(/^\s*(speaker\s+)?notes?\s*:\s*/i, ""), ...lines.slice(i + 1)].join("\n").trim(); lines = lines.slice(0, i); }
    return { body: lines.join("\n").trim(), notes };
  }).filter((s) => s.body || s.notes);
}

function slidesView(content) {
  const slides = splitSlides(content);
  return el("div", { class: "slides-view" }, slides.map((s, i) => el("section", { class: "slide-wrap", "aria-label": `Slide ${i + 1}` },
    el("div", { class: "slide" }, el("div", { class: "slide-body md" }, markdown(s.body))),
    el("div", { class: "slide-meta muted sm" }, el("span", { text: `Slide ${i + 1}` }), s.notes ? el("span", { class: "slide-notes", text: `Notes: ${s.notes}` }) : null))));
}

// download starts a download of a version in a format ("" for its source).
function download(href) {
  const a = el("a", { href, download: "", hidden: true });
  document.body.append(a);
  a.click();
  a.remove();
}

function downloadItems(v, href) {
  const items = [{ label: SOURCE_NAMES[v.kind] || "Source", icon: "file", onclick: () => download(href) }];
  for (const [f, label] of FORMATS[v.kind] || []) {
    if (f === "csv" && v.kind === "sheet") {
      let sheets = [];
      try { sheets = parseSheet(v.content); } catch { /* the server says why */ }
      if (sheets.length > 1) {
        sheets.slice(0, 12).forEach((s, i) => items.push({ label: `CSV: ${s.name}`, icon: "table", onclick: () => download(`${href}?format=csv&sheet=${i}`) }));
        continue;
      }
    }
    items.push({ label, icon: "download", onclick: () => download(`${href}?format=${f}`) });
  }
  return items;
}

// view renders one version's content.
export function artifactView(v) {
  switch (v.kind) {
    case "markdown":
      return markdown(v.content);
    case "svg":
      return el("div", { class: "artifact-figure" }, svgImage(v.content, v.title));
    case "sheet":
      return sheetView(v.content);
    case "slides":
      return slidesView(v.content);
    case "mermaid": {
      const box = el("div", { class: "artifact-figure" }, el("p", { class: "muted", text: "Drawing the diagram…" }));
      renderMermaid(v.content).then((svg) => box.replaceChildren(svgImage(svg, v.title, "diagram")), (e) => box.replaceChildren(
        el("p", { class: "error", text: `Couldn't draw this diagram: ${errorText(e)}` }), el("pre", { class: "artifact-code" }, el("code", { text: v.content }))));
      return box;
    }
    default:
      return el("pre", { class: "artifact-code" }, el("code", { text: v.content }));
  }
}

// ---------- line diff ----------

// diffLines compares two texts line by line (longest common subsequence).
// Very large texts are not compared.
function diffLines(a, b) {
  const x = a.split("\n"), y = b.split("\n");
  if (x.length * y.length > 4e6) return null;
  const n = x.length, m = y.length;
  const dp = Array.from({ length: n + 1 }, () => new Uint32Array(m + 1));
  for (let i = n - 1; i >= 0; i--) for (let j = m - 1; j >= 0; j--) dp[i][j] = x[i] === y[j] ? dp[i + 1][j + 1] + 1 : Math.max(dp[i + 1][j], dp[i][j + 1]);
  const out = [];
  let i = 0, j = 0;
  while (i < n && j < m) {
    if (x[i] === y[j]) { out.push([" ", x[i]]); i++; j++; } else if (dp[i + 1][j] >= dp[i][j + 1]) out.push(["-", x[i++]]); else out.push(["+", y[j++]]);
  }
  while (i < n) out.push(["-", x[i++]]);
  while (j < m) out.push(["+", y[j++]]);
  return out;
}

function diffView(older, newer) {
  const d = diffLines(older.content, newer.content);
  if (!d) return el("p", { class: "muted", text: "These versions are too long to compare here." });
  const changed = d.filter(([t]) => t !== " ").length;
  return el("div", {}, el("p", { class: "muted sm", text: changed ? `Changes from version ${older.version} to ${newer.version}` : "No changes in the content." }),
    el("pre", { class: "artifact-diff" }, d.map(([t, line]) => el("div", { class: t === "+" ? "add" : t === "-" ? "del" : "" }, el("span", { class: "diff-mark", text: t }), el("span", { text: line || " " })))));
}

// ---------- the panel beside a chat ----------

// artifactPane shows one artifact of a chat at a time.
// opts: {base, canWrite(), onChanged(), onClose()}
export function artifactPane(opts) {
  const node = el("aside", { class: "artifact-pane", "aria-label": "Artifact", tabindex: "-1", hidden: true });
  let arts = [];
  let cur = null; // {art, version (number), mode: view|source|diff|edit}
  const cache = new Map(); // "aid/version" -> version with content
  const fetchVersion = async (aid, n) => {
    const k = `${aid}/${n}`;
    if (!cache.has(k)) cache.set(k, await api("GET", `${opts.base}/artifacts/${seg(aid)}/versions/${n}`));
    return cache.get(k);
  };

  const versionsOf = (a) => (a.version_list || []).map((v) => v.version).sort((p, q) => p - q);

  const draw = async () => {
    if (!cur) { node.hidden = true; node.replaceChildren(); return; }
    const art = arts.find((a) => a.id === cur.art) || null;
    if (!art) { close(); return; }
    const vs = versionsOf(art);
    if (!vs.includes(cur.version)) cur.version = vs[vs.length - 1];
    const idx = vs.indexOf(cur.version);
    let v;
    try { v = await fetchVersion(art.id, cur.version); } catch (e) { toast(errorText(e), "error"); return; }
    const meta = (art.version_list || []).find((x) => x.version === cur.version) || v;
    const tab = (mode, label) => el("button", { type: "button", class: `seg-btn${cur.mode === mode ? " on" : ""}`, "aria-pressed": String(cur.mode === mode), text: label,
      onclick: () => { cur.mode = mode; draw(); } });
    const graphic = v.kind !== "code";
    const tabs = el("div", { class: "seg" }, graphic ? tab("view", "Preview") : null, tab("source", graphic ? "Source" : "Code"),
      idx > 0 ? tab("diff", "Changes") : null);
    if (!graphic && cur.mode === "view") cur.mode = "source";
    if (cur.mode === "diff" && idx <= 0) cur.mode = graphic ? "view" : "source";

    let body;
    if (cur.mode === "edit") {
      const ta = el("textarea", { class: "artifact-edit", value: v.content, spellcheck: v.kind === "markdown" ? "true" : "false", "aria-label": "Artifact content" });
      const title = el("input", { value: v.title, maxlength: 200, "aria-label": "Title" });
      body = form({ class: "artifact-edit-form" }, async () => {
        try {
          await api("POST", `${opts.base}/artifacts/${seg(art.id)}/versions`, { content: ta.value, title: title.value });
          cur.mode = graphic ? "view" : "source";
          cur.version = Infinity;
          await opts.onChanged();
          toast("Saved as a new version");
        } catch (e) { toast(errorText(e), "error"); }
      }, field("Title", title), ta,
      el("p", { class: "hint", text: "Saving keeps the earlier versions. The model sees your version from your next message on." }),
      el("div", { class: "actions" }, el("button", { type: "button", class: "btn ghost sm", text: "Cancel", onclick: () => { cur.mode = graphic ? "view" : "source"; draw(); } }),
        el("button", { type: "submit", class: "btn primary sm", text: "Save version" })));
    } else if (cur.mode === "diff") {
      let older;
      try { older = await fetchVersion(art.id, vs[idx - 1]); } catch (e) { toast(errorText(e), "error"); return; }
      body = diffView(older, v);
    } else if (cur.mode === "source") {
      body = el("pre", { class: "artifact-code" }, el("code", { text: v.content }));
    } else {
      body = artifactView(v);
    }

    const href = `${opts.base}/artifacts/${seg(art.id)}/versions/${v.version}/download`;
    const saveBtn = opts.canWrite() ? el("button", { type: "button", class: "icon-btn", title: "Save to…", "aria-label": "Save to library or project", "aria-haspopup": "menu" }, icon("save")) : null;
    if (saveBtn) {
      saveBtn.addEventListener("click", (ev) => {
        ev.stopPropagation();
        const lib = (FORMATS[v.kind] || []).filter(([f]) => f !== "csv").map(([f, label]) => (
          { label: `Save to library as ${label.replace(/ \(.*\)$/, "")}`, icon: "book", onclick: () => saveTo(art, v, { target: "library", format: f }) }));
        menu(saveBtn, [{ label: lib.length ? "Save to library as source" : "Save to library", icon: "book", onclick: () => saveTo(art, v, { target: "library" }) }, ...lib,
          { label: "Save to a project…", icon: "folder", onclick: () => pickProject(art, v) }]);
      });
    }
    let dlBtn;
    if (FORMATS[v.kind]) {
      dlBtn = el("button", { type: "button", class: "icon-btn", title: "Download…", "aria-label": "Download as", "aria-haspopup": "menu" }, icon("download"));
      dlBtn.addEventListener("click", (ev) => { ev.stopPropagation(); menu(dlBtn, [{ heading: "Download as" }, ...downloadItems(v, href)]); });
    } else {
      dlBtn = el("a", { href, class: "icon-btn", title: "Download", "aria-label": "Download", download: "" }, icon("download"));
    }
    node.hidden = false;
    node.replaceChildren(
      el("header", { class: "artifact-head" },
        el("span", { class: "artifact-icon" }, icon(KIND_ICONS[v.kind] || "file")),
        el("div", { class: "artifact-title" }, el("strong", { text: v.title }),
          el("span", { class: "muted sm", text: `${kindLabel(v)} · ${fmtSize(meta.size || v.size)} · ${meta.source === "user" ? "edited by you" : "by the model"} ${relTime(meta.created_at)}` })),
        el("button", { type: "button", class: "icon-btn", title: "Close", "aria-label": "Close artifact", onclick: () => close() }, icon("x"))),
      el("div", { class: "artifact-bar" },
        el("span", { class: "versions" },
          el("button", { type: "button", class: "icon-btn sm", "aria-label": "Previous version", title: "Previous version", disabled: idx <= 0, onclick: () => { cur.version = vs[idx - 1]; draw(); } }, icon("left")),
          el("span", { class: "muted sm", text: `Version ${v.version}${vs.length > 1 ? ` (${idx + 1} of ${vs.length})` : ""}` }),
          el("button", { type: "button", class: "icon-btn sm", "aria-label": "Next version", title: "Next version", disabled: idx >= vs.length - 1, onclick: () => { cur.version = vs[idx + 1]; draw(); } }, icon("right"))),
        cur.mode === "edit" ? null : tabs,
        el("span", { class: "grow" }),
        el("button", { type: "button", class: "icon-btn", title: "Copy", "aria-label": "Copy content", onclick: () => copyText(v.content) }, icon("copy")),
        dlBtn,
        saveBtn,
        opts.canWrite() && cur.mode !== "edit" ? el("button", { type: "button", class: "icon-btn", title: "Edit", "aria-label": "Edit artifact", onclick: () => { cur.mode = "edit"; draw(); } }, icon("edit")) : null),
      el("div", { class: "artifact-body" }, body));
  };

  const saveTo = async (art, v, body) => {
    try {
      const r = await api("POST", `${opts.base}/artifacts/${seg(art.id)}/save`, { ...body, version: v.version });
      toast(r.target === "library" ? `Saved ${r.item.name} to your library` : `Saved ${r.file.name} to the project`);
    } catch (e) { toast(errorText(e), "error"); }
  };
  const pickProject = async (art, v) => {
    let projects;
    try { projects = (await api("GET", "/v1/chat/projects")).filter((p) => p.access !== "shared"); } catch (e) { toast(errorText(e), "error"); return; }
    if (!projects.length) { toast("You have no chat projects yet"); return; }
    const pid = await modal("Save to a project", (closeModal) => {
      const sel = el("select", { name: "p" }, projects.map((p) => el("option", { value: p.id, text: p.name })));
      return form({}, async () => closeModal(sel.value), field("Project", sel, "It's added to the project's files, which the model reads in the project's chats."),
        el("div", { class: "actions" }, el("button", { type: "submit", class: "btn primary", text: "Save" })));
    });
    if (pid) saveTo(art, v, { target: "project", project_id: pid });
  };

  const close = () => { cur = null; draw(); if (opts.onClose) opts.onClose(); };
  return {
    node,
    // set replaces the artifacts (from the chat's detail).
    set(list) { arts = list || []; if (cur) draw(); },
    open(aid, version) {
      const art = arts.find((a) => a.id === aid);
      if (!art) { toast("That artifact is no longer available", "error"); return; }
      const vs = versionsOf(art);
      cur = { art: aid, version: version && vs.includes(version) ? version : vs[vs.length - 1], mode: art.kind === "code" ? "source" : "view" };
      draw();
      node.focus();
    },
    // latest is the newest version visible on a branch (message ids).
    latest(aid, onPath) {
      const art = arts.find((a) => a.id === aid);
      const vs = ((art && art.version_list) || []).filter((v) => onPath.has(v.message_id)).map((v) => v.version);
      return vs.length ? Math.max(...vs) : 0;
    },
    isOpen: () => !!cur,
    close,
  };
}

// artifactCard is shown in the chat where an answer made or changed one.
export function artifactCard(p, onOpen) {
  const verb = p.name === "update_artifact" ? "Updated" : p.version > 1 ? "Updated" : "Created";
  return el("button", { type: "button", class: "artifact-card", onclick: () => onOpen(p.artifact_id, p.version) },
    el("span", { class: "artifact-icon" }, icon(KIND_ICONS[p.kind] || "file")),
    el("span", { class: "artifact-card-text" }, el("strong", { text: p.content || "Artifact" }),
      el("span", { class: "muted sm", text: `${verb} · ${KIND_NAMES[p.kind] || "Artifact"} · version ${p.version}` })),
    el("span", { class: "muted sm artifact-open", text: "Open" }));
}

// splitFences finds artifact blocks in text a model is still writing, so
// they show as a placeholder rather than as raw source.
export function splitFences(text) {
  const out = [];
  const lines = text.split("\n");
  let buf = [];
  for (let i = 0; i < lines.length; i++) {
    const m = /^(`{3,})artifact(?:[ \t]+(.*))?$/.exec(lines[i]);
    if (!m) { buf.push(lines[i]); continue; }
    const t = /title="([^"]*)"/.exec(m[2] || "");
    let j = i + 1;
    while (j < lines.length && lines[j] !== m[1]) j++;
    if (buf.length) out.push({ text: buf.join("\n") });
    buf = [];
    out.push({ artifact: t ? t[1] : "", done: j < lines.length });
    i = j;
  }
  if (buf.length) out.push({ text: buf.join("\n") });
  return out;
}

// ---------- all artifacts ----------

route(/^#\/chat\/artifacts$/, async () => {
  const arts = await api("GET", "/v1/artifacts");
  const q = el("input", { type: "search", placeholder: "Search artifact titles", "aria-label": "Search artifacts", class: "search-input", maxlength: 200 });
  const body = el("div", { class: "list" });
  const show = () => {
    const needle = q.value.trim().toLowerCase();
    const rows = arts.filter((a) => !needle || a.title.toLowerCase().includes(needle));
    body.replaceChildren(...rows.map((a) => el("a", { href: `#/chat/c/${seg(a.chat_id)}?a=${seg(a.id)}`, class: "row-link" },
      el("span", { class: "artifact-icon" }, icon(KIND_ICONS[a.kind] || "file")),
      el("div", { class: "row-main" }, el("div", { class: "row-title", text: a.title }),
        el("div", { class: "row-sub", text: [kindLabel(a), `${a.versions} version${a.versions === 1 ? "" : "s"}`, a.chat_title ? `in ${a.chat_title}` : "", `changed ${relTime(a.updated_at)}`].filter(Boolean).join(" · ") })))));
    if (!rows.length) body.append(emptyState("layers", needle ? "No artifact titles match" : "No artifacts yet",
      needle ? "" : "Ask a model in a chat for a document, code file, diagram, spreadsheet or slides, and it appears here."));
  };
  q.addEventListener("input", show);
  show();
  setMain(page("Artifacts", [helpLink("chat-artifacts")],
    el("p", { class: "muted", text: "Documents, code, diagrams, spreadsheets and slides from your chats. Open one to see it beside its chat, with every version, and download it as Word, Excel, PowerPoint or PDF." }), q, body));
  q.focus();
});
