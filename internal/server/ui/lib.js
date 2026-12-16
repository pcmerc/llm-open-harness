// Shared helpers for the web UI. No framework, no build step.
//
// Security rules for every UI file:
//  - Never assign untrusted data to innerHTML/outerHTML or use
//    insertAdjacentHTML, document.write, eval or new Function. Every string
//    reaches the DOM through textContent or attribute setters (see el()).
//  - Only same-origin requests; the session cookie is HttpOnly, and state-
//    changing calls send the CSRF token from the readable cookie.
//  - URLs built from data are path segments passed through encodeURIComponent.
//  - No localStorage/sessionStorage: preferences live on the server.
"use strict";

export const seg = encodeURIComponent;

// el builds an element. attrs: class, text, on<event>, any attribute.
// href is restricted to same-origin paths and fragments.
export function el(tag, attrs, ...children) {
  const n = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") n.className = v;
    else if (k === "text") n.textContent = v;
    else if (k.startsWith("on") && typeof v === "function") n.addEventListener(k.slice(2), v);
    else if (k === "href" && !/^(#|\/(?![\/\\]))/.test(String(v))) continue;
    else if (k === "value") n.value = v;
    else if (k === "checked") n.checked = !!v;
    else n.setAttribute(k, v === true ? "" : String(v));
  }
  append(n, children);
  return n;
}

// fill replaces n's children, skipping null/undefined/false (which
// replaceChildren would otherwise turn into the text "null").
export function fill(n, ...children) {
  n.replaceChildren();
  append(n, children);
  return n;
}

function append(n, children) {
  for (const c of children.flat(Infinity)) {
    if (c === null || c === undefined || c === false) continue;
    n.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
}

// ---------- icons (inline SVG built through the DOM) ----------

const ICONS = {
  plus: "M12 5v14M5 12h14",
  image: "M4 5h16v14H4zM9 9.5a1.5 1.5 0 1 0 0 .01M20 15l-5-5-9 9",
  chart: "M4 20h16M7 16v-5M12 16V7M17 16v-8",
  search: "M11 4a7 7 0 1 0 0 14a7 7 0 0 0 0-14zM21 21l-5-5",
  folder: "M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z",
  book: "M4 5a2 2 0 0 1 2-2h13v16H6a2 2 0 0 0-2 2zM4 21V5M8 7h7",
  plug: "M9 2v6M15 2v6M6 8h12v3a6 6 0 0 1-12 0zM12 17v5",
  clock: "M12 3a9 9 0 1 0 0 18a9 9 0 0 0 0-18zM12 7v5l3 2",
  compass: "M12 3a9 9 0 1 0 0 18a9 9 0 0 0 0-18zM15.5 8.5l-2 5-5 2 2-5z",
  chat: "M4 5h16v11H8l-4 4z",
  key: "M15 3a6 6 0 1 0 0 12a6 6 0 0 0 0-12zM10.5 13.5 3 21M6 18l2 2",
  shield: "M12 3 4 6v6c0 5 3.5 8 8 9c4.5-1 8-4 8-9V6z",
  help: "M12 3a9 9 0 1 0 0 18a9 9 0 0 0 0-18zM9.5 9a2.5 2.5 0 1 1 3.5 2.3c-.6.3-1 .8-1 1.5V14M12 17h.01",
  sidebar: "M4 4h16v16H4zM9 4v16",
  rail: "M4 4h16v16H4zM15 4v16",
  more: "M5 12h.01M12 12h.01M19 12h.01",
  edit: "M4 20h4L19 9l-4-4L4 16zM14 6l4 4",
  trash: "M4 7h16M10 11v6M14 11v6M6 7l1 13h10l1-13M9 7V4h6v3",
  x: "M6 6l12 12M18 6 6 18",
  check: "M5 12l5 5L20 7",
  up: "M12 19V5M5 12l7-7 7 7",
  down: "M12 5v14M19 12l-7 7-7-7",
  chevron: "M9 6l6 6-6 6",
  download: "M12 4v11M7 10l5 5 5-5M5 20h14",
  upload: "M12 20V9M7 14l5-5 5 5M5 4h14",
  play: "M7 5v14l12-7z",
  stop: "M6 6h12v12H6z",
  file: "M6 3h8l4 4v14H6zM14 3v4h4",
  cpu: "M7 7h10v10H7zM9 3v4M15 3v4M9 17v4M15 17v4M3 9h4M3 15h4M17 9h4M17 15h4",
  layers: "M12 3 3 8l9 5 9-5zM3 13l9 5 9-5",
  table: "M4 5h16v14H4zM4 10h16M4 15h16M10 5v14",
  slides: "M3 4h18v12H3zM12 16v4M8 20h8",
  diff: "M6 3v12M3 6h6M15 18h6M18 9a3 3 0 1 0 0-6a3 3 0 0 0 0 6zM6 21a3 3 0 1 0 0-6",
  terminal: "M4 5h16v14H4zM8 9l3 3-3 3M13 15h3",
  sun: "M12 7a5 5 0 1 0 0 10a5 5 0 0 0 0-10zM12 1v2M12 21v2M4.2 4.2l1.4 1.4M18.4 18.4l1.4 1.4M1 12h2M21 12h2M4.2 19.8l1.4-1.4M18.4 5.6l1.4-1.4",
  logout: "M15 4h4v16h-4M10 8l-4 4 4 4M6 12h11",
  user: "M12 4a4 4 0 1 0 0 8a4 4 0 0 0 0-8zM4 21a8 8 0 0 1 16 0",
  sparkle: "M12 3l2 6 6 2-6 2-2 6-2-6-6-2 6-2z",
  copy: "M8 8h12v12H8zM4 16V4h12",
  save: "M5 3h11l3 3v15H5zM8 3v5h7M8 14h8v7H8z",
  share: "M12 15V3M7 8l5-5 5 5M5 12v8h14v-8",
  bell: "M6 16v-5a6 6 0 0 1 12 0v5l2 2H4zM10 20a2 2 0 0 0 4 0",
  activity: "M4 4h16v16H4zM8 9h8M8 13h8M8 17h5",
  panel: "M4 4h16v16H4zM14 4v16M16.5 8h1M16.5 11h1",
  plan: "M9 6h11M9 12h11M9 18h11M4 5l1 1 2-2M4 11l1 1 2-2M4.5 18h.01",
  queue: "M4 6h16M4 12h10M4 18h7M17 15v6M14 18h6",
  gauge: "M4 16a8 8 0 1 1 16 0M12 16l4-5M12 16h.01",
  users: "M9 4a4 4 0 1 0 0 8a4 4 0 0 0 0-8zM2 21a7 7 0 0 1 14 0M16 4a4 4 0 0 1 0 8M18 14a6 6 0 0 1 4 7",
  code: "M8 7l-5 5 5 5M16 7l5 5-5 5M14 4l-4 16",
  left: "M15 6l-6 6 6 6",
  right: "M9 6l6 6-6 6",
  clip: "M20 11.5l-8.5 8.5a5 5 0 0 1-7-7l9-9a3.5 3.5 0 0 1 5 5l-9 9a2 2 0 0 1-3-3l8-8",
  globe: "M12 3a9 9 0 1 0 0 18a9 9 0 0 0 0-18zM3 12h18M12 3c3 3 3 15 0 18M12 3c-3 3-3 15 0 18",
  eye: "M2 12s4-7 10-7s10 7 10 7s-4 7-10 7S2 12 2 12zM12 9a3 3 0 1 0 0 6a3 3 0 0 0 0-6z",
  brain: "M9 4a3 3 0 0 0-3 3a3 3 0 0 0-2 5a3 3 0 0 0 2 5a3 3 0 0 0 6 1V5a2 2 0 0 0-3-1zM15 4a3 3 0 0 1 3 3a3 3 0 0 1 2 5a3 3 0 0 1-2 5a3 3 0 0 1-6 1",
  refresh: "M20 11a8 8 0 1 0-2.3 5.7M20 4v7h-7",
  send: "M12 19V5M5 12l7-7 7 7",
  wand: "M4 20 15 9M13 7l4 4M17 3v3M15.5 4.5h3M20 8v2M19 9h2M9 3v2M8 4h2",
  git: "M6 3v12M18 9a3 3 0 1 0 0-6a3 3 0 0 0 0 6zM6 21a3 3 0 1 0 0-6a3 3 0 0 0 0 6zM18 9a9 9 0 0 1-9 9",
  mic: "M12 3a3 3 0 0 0-3 3v6a3 3 0 0 0 6 0V6a3 3 0 0 0-3-3zM5 11a7 7 0 0 0 14 0M12 18v3M8 21h8",
  speaker: "M4 9h4l5-4v14l-5-4H4zM16 9a4 4 0 0 1 0 6M19 6a8 8 0 0 1 0 12",
  waves: "M3 11v2M7 8v8M11 4v16M15 8v8M19 11v2",
  lock: "M6 11h12v10H6zM8 11V7a4 4 0 0 1 8 0v4M12 15v2",
};

const SVGNS = "http://www.w3.org/2000/svg";

export function icon(name, label) {
  const s = document.createElementNS(SVGNS, "svg");
  s.setAttribute("viewBox", "0 0 24 24");
  s.setAttribute("class", "icon");
  s.setAttribute("aria-hidden", label ? "false" : "true");
  if (label) s.setAttribute("aria-label", label);
  const p = document.createElementNS(SVGNS, "path");
  p.setAttribute("d", ICONS[name] || ICONS.file);
  s.append(p);
  return s;
}

// ---------- API ----------

export function csrfToken() {
  for (const part of document.cookie.split(";")) {
    const [k, ...v] = part.trim().split("=");
    if (k === "__Host-olh_csrf" || k === "olh_csrf") return v.join("=");
  }
  return "";
}

export class APIError extends Error {
  constructor(status, msg, data) { super(msg); this.status = status; this.data = data || null; }
}

let onUnauthorized = () => {};
export function setUnauthorizedHandler(fn) { onUnauthorized = fn; }

// onRecheck asks the user to confirm it's them (an MFA check) when the
// server answers that an action needs a recent one; it resolves true when
// they did, and the request is sent again once.
let onRecheck = async () => false;
export function setRecheckHandler(fn) { onRecheck = fn; }

// api sends JSON (or a raw Blob/File body) and returns parsed JSON.
export async function api(method, path, body, opts = {}) {
  const res0 = await send(method, path, body);
  if (res0.status === 403 && !opts.noRecheck) {
    const data = await res0.clone().json().catch(() => null);
    if (data && data.code === "mfa_recent" && await onRecheck()) return finish(await send(method, path, body), opts);
  }
  return finish(res0, opts);
}

async function send(method, path, body) {
  const init = { method, credentials: "same-origin", headers: { "Accept": "application/json" } };
  if (method !== "GET") init.headers["X-CSRF-Token"] = csrfToken();
  if (body instanceof Blob) {
    init.headers["Content-Type"] = "application/octet-stream";
    init.body = body;
  } else if (body !== undefined) {
    init.headers["Content-Type"] = "application/json";
    init.body = JSON.stringify(body);
  }
  let res = await fetch(path, init);
  // Reads that hit the per-user rate limit are retried a few times (the
  // limiter refills every second); writes are never repeated automatically.
  for (let i = 0; res.status === 429 && method === "GET" && i < 3; i++) {
    await new Promise((r) => setTimeout(r, 1000 * (i + 1)));
    res = await fetch(path, init);
  }
  return res;
}

async function finish(res, opts) {
  if (res.status === 204) return null;
  let data = null;
  try { data = await res.json(); } catch (_) { /* non-JSON */ }
  if (!res.ok) {
    if (res.status === 401 && !opts.quiet401) onUnauthorized();
    throw new APIError(res.status, (data && data.error) || res.statusText, data);
  }
  return data;
}

// ---------- formatting ----------

export function fmtTime(t) {
  if (!t || String(t).startsWith("0001")) return "—";
  return new Date(t).toLocaleString();
}

export function relTime(t) {
  if (!t || String(t).startsWith("0001")) return "never";
  const d = (Date.now() - new Date(t).getTime()) / 1000;
  const fut = d < 0;
  const a = Math.abs(d);
  const unit = a < 60 ? [Math.round(a), "s"] : a < 3600 ? [Math.round(a / 60), "min"] : a < 86400 ? [Math.round(a / 3600), "h"] : [Math.round(a / 86400), "d"];
  if (a < 30) return "just now";
  return fut ? `in ${unit[0]} ${unit[1]}` : `${unit[0]} ${unit[1]} ago`;
}

export function fmtSize(n) {
  if (n < 1024) return `${n} B`;
  const u = ["KiB", "MiB", "GiB", "TiB"];
  let i = -1;
  do { n /= 1024; i++; } while (n >= 1024 && i < u.length - 1);
  return `${n.toFixed(1)} ${u[i]}`;
}

export function fmtNum(n) { return Number(n || 0).toLocaleString(); }

export function pretty(v) {
  if (typeof v === "string") return v;
  try { return JSON.stringify(v, null, 2); } catch (_) { return String(v); }
}

export function debounce(fn, ms) {
  let t = null;
  return (...a) => { clearTimeout(t); t = setTimeout(() => fn(...a), ms); };
}

// richText renders model text with fenced code blocks as <pre>, safely.
export function richText(text) {
  const out = el("div", { class: "rich" });
  const parts = String(text || "").split(/```/);
  parts.forEach((p, i) => {
    if (i % 2 === 1) {
      const nl = p.indexOf("\n");
      const lang = nl > 0 ? p.slice(0, nl).trim() : "";
      const code = nl >= 0 && /^[\w+#.-]*$/.test(lang) ? p.slice(nl + 1) : p;
      out.append(el("pre", { class: "code", "data-lang": lang || null }, el("code", { text: code.replace(/\n$/, "") })));
    } else if (p.trim()) {
      for (const para of p.split(/\n{2,}/)) if (para.trim()) out.append(el("p", { text: para.trim() }));
    }
  });
  return out;
}

// ---------- links and Markdown from models ----------

// safeURL returns an absolute http(s) or mailto URL, or null. Relative
// URLs and every other scheme are refused.
export function safeURL(raw) {
  let u;
  try { u = new URL(String(raw)); } catch (_) { return null; }
  if (u.protocol !== "http:" && u.protocol !== "https:" && u.protocol !== "mailto:") return null;
  if (u.username || u.password) return null;
  return u;
}

// extLink links to an external page in a new tab, without referrer or
// opener. The title shows the real destination, whatever the text says.
// An unsafe URL renders as plain text.
export function extLink(raw, text) {
  const u = safeURL(raw);
  if (!u) return document.createTextNode(text === undefined ? String(raw) : text);
  const a = document.createElement("a");
  a.href = u.href;
  a.target = "_blank";
  a.rel = "noopener noreferrer nofollow";
  a.referrerPolicy = "no-referrer";
  a.title = u.href;
  a.className = "ext";
  a.textContent = text === undefined || text === "" ? u.href : text;
  return a;
}

export async function copyText(text) {
  try { await navigator.clipboard.writeText(text); toast("Copied"); } catch (_) { toast("Couldn't copy", "error"); }
}

// Inline Markdown: code, images (shown as links, never loaded, so a reply
// can't make the browser request a URL carrying chat data), links,
// autolinks, bold, italic, strikethrough and line breaks.
const INLINE = new RegExp([
  "(?<code>(`+)([^`]|[^`][\\s\\S]*?[^`])\\2(?!`))",
  "(?<img>!\\[(?<ialt>[^\\]\\n]*)\\]\\((?<isrc>[^()\\s]+)(?:\\s+\"[^\"\\n]*\")?\\))",
  "(?<link>\\[(?<ltext>[^\\]\\n]+)\\]\\((?<lhref>[^()\\s]+(?:\\([^()\\s]*\\)[^()\\s]*)?)(?:\\s+\"[^\"\\n]*\")?\\))",
  "(?<auto>https?:\\/\\/[^\\s<>\"'`]+)",
  "(?<bold>\\*\\*(?<b1>[^\\n]+?)\\*\\*|__(?<b2>[^\\n]+?)__)",
  "(?<em>\\*(?<e1>[^*\\s](?:[^*\\n]*?[^*\\s])?)\\*|(?<![\\w])_(?<e2>[^_\\s](?:[^_\\n]*?[^_\\s])?)_(?![\\w]))",
  "(?<del>~~(?<d1>[^\\n]+?)~~)",
  "(?<br>\\n)",
].join("|"), "g");

export function inline(text, depth = 0) {
  const out = [];
  const s = String(text);
  if (depth > 6) return [s];
  const re = new RegExp(INLINE.source, "g");
  let pos = 0;
  let m;
  while ((m = re.exec(s)) !== null) {
    if (m.index > pos) out.push(s.slice(pos, m.index));
    const g = m.groups;
    if (g.code !== undefined) {
      out.push(el("code", { text: m[3].replace(/^ (.+) $/, "$1") }));
    } else if (g.img !== undefined) {
      const u = safeURL(g.isrc);
      out.push(u ? el("span", { class: "md-img" }, icon("file"), extLink(u.href, g.ialt ? `Image: ${g.ialt}` : "Image")) : `[${g.ialt}]`);
    } else if (g.link !== undefined) {
      const u = safeURL(g.lhref);
      if (u) {
        const a = extLink(u.href, "");
        a.replaceChildren(...inline(g.ltext, depth + 1).map((c) => (c instanceof Node ? c : document.createTextNode(c))));
        out.push(a);
      } else out.push(...inline(g.ltext, depth + 1));
    } else if (g.auto !== undefined) {
      let url = g.auto;
      let tail = "";
      while (/[.,;:!?)\]'"*_]$/.test(url)) {
        if (url.endsWith(")") && (url.match(/\(/g) || []).length >= (url.match(/\)/g) || []).length) break;
        tail = url.slice(-1) + tail;
        url = url.slice(0, -1);
      }
      out.push(extLink(url));
      if (tail) out.push(tail);
    } else if (g.bold !== undefined) {
      out.push(el("strong", {}, inline(g.b1 ?? g.b2, depth + 1)));
    } else if (g.em !== undefined) {
      out.push(el("em", {}, inline(g.e1 ?? g.e2, depth + 1)));
    } else if (g.del !== undefined) {
      out.push(el("del", {}, inline(g.d1, depth + 1)));
    } else if (g.br !== undefined) {
      out.push(el("br"));
    }
    pos = re.lastIndex;
  }
  if (pos < s.length) out.push(s.slice(pos));
  return out;
}

const FENCE = /^ {0,3}(`{3,}|~{3,})\s*([\w+#.-]*)/;
const HEADING = /^ {0,3}(#{1,6})\s+(.*?)\s*#*\s*$/;
const HR = /^ {0,3}([-*_])(?:\s*\1){2,}\s*$/;
const QUOTE = /^ {0,3}> ?/;
const LIST = /^( *)([-*+]|\d{1,9}[.)])\s+(.*)$/;
const TABLE_SEP = /^\s*\|?\s*:?-+:?\s*(\|\s*:?-+:?\s*)*\|?\s*$/;
const isBlank = (l) => /^\s*$/.test(l);
const startsBlock = (l, next) => FENCE.test(l) || HEADING.test(l) || HR.test(l) || QUOTE.test(l) || LIST.test(l) || (l.includes("|") && next !== undefined && TABLE_SEP.test(next));

function cells(line) {
  let t = line.trim();
  if (t.startsWith("|")) t = t.slice(1);
  if (t.endsWith("|") && !t.endsWith("\\|")) t = t.slice(0, -1);
  return t.split(/(?<!\\)\|/).map((c) => c.trim().replace(/\\\|/g, "|"));
}

function codeBlock(lang, code) {
  return el("div", { class: "md-code" },
    el("div", { class: "md-code-head" }, el("span", { text: lang || "text" }),
      el("button", { type: "button", class: "link sm", title: "Copy code", onclick: () => copyText(code) }, icon("copy"), el("span", { text: "Copy" }))),
    el("pre", {}, el("code", { text: code })));
}

// markdown renders Markdown written by a model. Every node is built with
// el(): no HTML from the text is ever parsed, and only http(s) and mailto
// links are made (opened in a new tab, without referrer).
export function markdown(src, depth = 0) {
  const root = el("div", { class: depth ? "" : "md" });
  const lines = String(src || "").replace(/\r\n?/g, "\n").split("\n");
  let i = 0;
  while (i < lines.length) {
    const line = lines[i];
    if (isBlank(line)) { i++; continue; }
    let m;
    if ((m = FENCE.exec(line))) {
      const fence = m[1];
      const body = [];
      i++;
      while (i < lines.length && !new RegExp(`^ {0,3}${fence[0] === "`" ? "`" : "~"}{${fence.length},}\\s*$`).test(lines[i])) body.push(lines[i++]);
      i++;
      root.append(codeBlock(m[2], body.join("\n")));
      continue;
    }
    if ((m = HEADING.exec(line))) {
      root.append(el(`h${Math.min(6, m[1].length + 1)}`, { class: "md-h" }, inline(m[2])));
      i++;
      continue;
    }
    if (HR.test(line)) { root.append(el("hr")); i++; continue; }
    if (QUOTE.test(line)) {
      const body = [];
      while (i < lines.length && !isBlank(lines[i]) && QUOTE.test(lines[i])) body.push(lines[i++].replace(QUOTE, ""));
      root.append(el("blockquote", {}, depth < 8 ? markdown(body.join("\n"), depth + 1) : body.join("\n")));
      continue;
    }
    if (line.includes("|") && i + 1 < lines.length && TABLE_SEP.test(lines[i + 1])) {
      const head = cells(line);
      const align = cells(lines[i + 1]).map((c) => (c.startsWith(":") && c.endsWith(":") ? "al-center" : c.endsWith(":") ? "al-right" : ""));
      i += 2;
      const rows = [];
      while (i < lines.length && !isBlank(lines[i]) && lines[i].includes("|")) rows.push(cells(lines[i++]));
      root.append(el("div", { class: "md-table-wrap" }, el("table", { class: "md-table" },
        el("thead", {}, el("tr", {}, head.map((c, k) => el("th", { class: align[k] || null }, inline(c))))),
        el("tbody", {}, rows.map((r) => el("tr", {}, head.map((_, k) => el("td", { class: align[k] || null }, inline(r[k] || "")))))))));
      continue;
    }
    if ((m = LIST.exec(line))) {
      const indent = m[1].length;
      const ordered = /\d/.test(m[2]);
      const list = el(ordered ? "ol" : "ul", { start: ordered && parseInt(m[2], 10) !== 1 ? parseInt(m[2], 10) : null });
      while (i < lines.length) {
        const im = LIST.exec(lines[i]);
        if (!im || im[1].length !== indent || /\d/.test(im[2]) !== ordered) break;
        const content = [im[3]];
        const pad = im[1].length + im[2].length + 1;
        i++;
        while (i < lines.length) {
          const l = lines[i];
          if (isBlank(l)) {
            if (i + 1 < lines.length && /^\s+/.test(lines[i + 1]) && (lines[i + 1].match(/^ */)[0].length >= pad)) { content.push(""); i++; continue; }
            break;
          }
          const lm = LIST.exec(l);
          if (lm && lm[1].length <= indent) break;
          if (!lm && !/^\s/.test(l) && startsBlock(l, lines[i + 1])) break;
          content.push(l.replace(new RegExp(`^ {0,${Math.max(pad, indent + 2)}}`), ""));
          i++;
        }
        const body = depth < 8 ? markdown(content.join("\n"), depth + 1) : el("div", { text: content.join("\n") });
        // A tight item is one paragraph: show its text without the <p>.
        if (body.childNodes.length === 1 && body.firstChild.tagName === "P") list.append(el("li", {}, [...body.firstChild.childNodes]));
        else list.append(el("li", {}, [...body.childNodes]));
      }
      root.append(list);
      continue;
    }
    const para = [];
    while (i < lines.length && !isBlank(lines[i]) && (para.length === 0 || !startsBlock(lines[i], lines[i + 1]))) para.push(lines[i++]);
    root.append(el("p", {}, inline(para.join("\n"))));
  }
  return root;
}

// streamPost POSTs JSON and calls on(event, data) for each server-sent
// event of the response. It rejects with APIError when the request fails.
export async function streamPost(path, body, on) {
  const res = await fetch(path, { method: "POST", credentials: "same-origin",
    headers: { "Content-Type": "application/json", "Accept": "text/event-stream", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify(body) });
  if (!res.ok) {
    let data = null;
    try { data = await res.json(); } catch (_) { /* non-JSON */ }
    if (res.status === 401) onUnauthorized();
    throw new APIError(res.status, (data && data.error) || res.statusText, data);
  }
  const reader = res.body.getReader();
  const dec = new TextDecoder();
  let buf = "";
  for (;;) {
    const { value, done } = await reader.read();
    if (done) break;
    buf += dec.decode(value, { stream: true });
    let k;
    while ((k = buf.indexOf("\n\n")) >= 0) {
      const chunk = buf.slice(0, k);
      buf = buf.slice(k + 2);
      let ev = "message";
      let data = "";
      for (const l of chunk.split("\n")) {
        if (l.startsWith("event: ")) ev = l.slice(7);
        else if (l.startsWith("data: ")) data += l.slice(6);
      }
      let parsed;
      try { parsed = JSON.parse(data); } catch (_) { continue; }
      on(ev, parsed);
    }
  }
}

// ---------- toasts, dialogs, menus ----------

export function toast(msg, kind = "info") {
  let host = document.getElementById("toasts");
  if (!host) { host = el("div", { id: "toasts", class: "toasts", role: "status", "aria-live": "polite" }); document.body.append(host); }
  const t = el("div", { class: `toast ${kind}`, text: msg });
  host.append(t);
  setTimeout(() => t.classList.add("leaving"), 3200);
  setTimeout(() => t.remove(), 3600);
}

export function errorText(e) { return (e && e.message) || String(e); }

// modal opens a <dialog>. build(close) returns the body; resolves with the
// value passed to close().
export function modal(title, build, opts = {}) {
  return new Promise((resolve) => {
    const dlg = el("dialog", { class: `modal ${opts.wide ? "wide" : ""}`, "aria-label": title });
    const close = (v) => { dlg.close(); dlg.remove(); resolve(v); };
    dlg.append(el("div", { class: "modal-head" }, el("h2", { text: title }),
      el("button", { type: "button", class: "icon-btn", title: "Close", "aria-label": "Close", onclick: () => close(undefined) }, icon("x"))),
    el("div", { class: "modal-body" }, build(close)));
    dlg.addEventListener("cancel", (e) => { e.preventDefault(); close(undefined); });
    document.body.append(dlg);
    dlg.showModal();
    const f = dlg.querySelector("[autofocus], input, textarea, select");
    if (f) f.focus();
  });
}

export function confirmDialog(title, message, okLabel = "Confirm", danger = false) {
  return modal(title, (close) => el("div", {},
    el("p", { text: message }),
    el("div", { class: "actions" },
      el("button", { type: "button", class: "btn ghost", text: "Cancel", onclick: () => close(false) }),
      el("button", { type: "button", class: `btn ${danger ? "danger" : "primary"}`, text: okLabel, autofocus: true, onclick: () => close(true) }))));
}

// ---------- sensitive-data guard ----------

// sensitiveWarning returns what the server's sensitive-data guard found
// when e refuses content the user may still choose to send (action
// "warn"), and null for any other error, a block included.
export function sensitiveWarning(e) {
  const g = e instanceof APIError && e.status === 422 && e.data && e.data.guard;
  return g && g.action === "warn" ? g : null;
}

// sendChecked calls send({}) and, when the guard warns about the content,
// asks the user and calls send({allow_sensitive: true}). It resolves to
// send's result, or to DECLINED when the user chose not to send.
export const DECLINED = Symbol("declined");
export async function sendChecked(send) {
  try {
    return await send({});
  } catch (e) {
    if (!sensitiveWarning(e)) throw e;
    if (!await confirmDialog("Send sensitive content?", e.message, "Send anyway")) return DECLINED;
    return send({ allow_sensitive: true });
  }
}

// maskedNotice tells the user what was replaced by placeholders before
// their text reached the model.
export function maskedNotice(masked) {
  if (!masked || !masked.length) return;
  const what = masked.map((m) => (m.count > 1 ? `${m.label} (${m.count})` : m.label)).join(", ");
  toast(`Hidden from the model: ${what}. It sees a placeholder instead.`);
}

// form builds a <form> whose submit runs fn(form) with busy/error handling.
export function form(attrs, fn, ...children) {
  const err = el("div", { class: "form-error", role: "alert" });
  const f = el("form", { ...attrs, onsubmit: async (ev) => {
    ev.preventDefault();
    const btn = f.querySelector("button[type=submit]");
    if (btn) btn.disabled = true;
    err.replaceChildren();
    try { await fn(f); } catch (e) { err.replaceChildren(el("p", { class: "error", text: errorText(e) })); }
    finally { if (btn) btn.disabled = false; }
  } }, ...children, err);
  return f;
}

export function field(label, input, hint) {
  const id = input.id || `f${Math.random().toString(36).slice(2, 9)}`;
  input.id = id;
  return el("div", { class: "field" }, el("label", { for: id, text: label }), input, hint ? el("p", { class: "hint", text: hint }) : null);
}

// menu shows a small popup menu anchored to btn. items: [{label, icon, onclick, danger}] or "-".
export function menu(btn, items) {
  closeMenus();
  const m = el("div", { class: "menu", role: "menu" });
  for (const it of items) {
    if (it === "-") { m.append(el("div", { class: "menu-sep" })); continue; }
    if (it.heading) { m.append(el("div", { class: "menu-head", text: it.heading })); continue; }
    m.append(el("button", { type: "button", role: "menuitem", class: `menu-item ${it.danger ? "danger" : ""}`,
      onclick: () => { closeMenus(); it.onclick(); } }, it.icon ? icon(it.icon) : null, el("span", { text: it.label })));
  }
  document.body.append(m);
  const r = btn.getBoundingClientRect();
  const left = Math.min(r.left, window.innerWidth - m.offsetWidth - 8);
  const below = r.bottom + 4 + m.offsetHeight <= window.innerHeight - 8;
  m.style.top = `${below ? r.bottom + 4 : Math.max(8, r.top - m.offsetHeight - 4)}px`;
  m.style.left = `${Math.max(8, left)}px`;
  setTimeout(() => document.addEventListener("click", closeMenus, { once: true }), 0);
  const first = m.querySelector("button");
  if (first) first.focus();
}

export function closeMenus() { document.querySelectorAll(".menu").forEach((m) => m.remove()); }

export function emptyState(iconName, title, text, action) {
  return el("div", { class: "empty" }, icon(iconName), el("h3", { text: title }), text ? el("p", { text }) : null, action || null);
}

export function badge(text, kind) { return el("span", { class: `badge ${kind || ""}`, text }); }

// tabs: [{id, label, render()}] -> element; active tab persists while open.
export function tabs(items, initial) {
  const head = el("div", { class: "tabs", role: "tablist" });
  const body = el("div", { class: "tab-body" });
  const show = (id) => {
    for (const b of head.children) b.setAttribute("aria-selected", String(b.dataset.id === id));
    const it = items.find((x) => x.id === id);
    body.replaceChildren(it.render());
  };
  for (const it of items) {
    head.append(el("button", { type: "button", role: "tab", "data-id": it.id, text: it.label, onclick: () => show(it.id) }));
  }
  show(initial || items[0].id);
  return el("div", {}, head, body);
}

export function linesToList(v) { return String(v || "").split("\n").map((s) => s.trim()).filter(Boolean); }

// Reasoning effort levels, in display form. Unknown values show as sent.
const EFFORT_NAMES = { none: "None", minimal: "Minimal", low: "Low", medium: "Medium", high: "High", xhigh: "Extra high", max: "Max" };
export function effortName(e) { return EFFORT_NAMES[e] || e; }

