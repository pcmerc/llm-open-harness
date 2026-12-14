// Help: user help (#/help) and admin help (#/help/admin), from help.json.
"use strict";

import { el, icon, api, seg, debounce, emptyState } from "../lib.js";
import { route, setMain, page, isAdmin, go } from "../shell.js";

let cache = null;
async function load() {
  if (!cache) cache = await api("GET", "/ui/help.json");
  return cache;
}

// inline renders **bold** and `code` spans as DOM nodes (never as HTML).
function inline(text) {
  const out = [];
  const re = /(\*\*([^*]+)\*\*|`([^`]+)`)/g;
  let last = 0;
  let m;
  while ((m = re.exec(text))) {
    if (m.index > last) out.push(text.slice(last, m.index));
    out.push(m[2] !== undefined ? el("strong", { text: m[2] }) : el("code", { text: m[3] }));
    last = re.lastIndex;
  }
  if (last < text.length) out.push(text.slice(last));
  return out;
}

function block(b) {
  if (b.p) return el("p", {}, inline(b.p));
  if (b.h) return el("h3", { text: b.h });
  if (b.note) return el("p", { class: "note" }, inline(b.note));
  if (b.code) return el("pre", { class: "code" }, el("code", { text: b.code }));
  if (b.ul) return el("ul", {}, b.ul.map((x) => el("li", {}, inline(x))));
  if (b.table) return el("div", { class: "table-wrap" }, el("table", { class: "table help-table" },
    el("thead", {}, el("tr", {}, b.table.head.map((h) => el("th", { text: h })))),
    el("tbody", {}, b.table.rows.map((r) => el("tr", {}, r.map((c, i) => el("td", {}, i === 0 && /^[a-z_.[\]]+$|^(GET|POST|PUT|PATCH|DELETE) |^harness /.test(c) ? el("code", { text: c }) : inline(c))))))));
  return null;
}

const textOf = (sec) => JSON.stringify(sec.blocks).toLowerCase() + sec.title.toLowerCase();

async function view(admin, q) {
  if (admin && !isAdmin()) { go("#/help"); return; }
  const data = await load();
  const sections = admin ? data.admin : data.user;
  const filter = el("input", { type: "search", placeholder: "Search help", "aria-label": "Search help", maxlength: 100 });
  const toc = el("nav", { class: "help-toc", "aria-label": "Contents" });
  const body = el("div", { class: "help-body" });
  const nodes = sections.map((s) => el("section", { class: "help-section", id: `help-${s.id}` },
    el("h2", {}, el("a", { href: `#/help${admin ? "/admin" : ""}?s=${seg(s.id)}`, text: s.title })), s.blocks.map(block)));
  const paint = () => {
    const f = filter.value.trim().toLowerCase();
    const shown = sections.map((s, i) => [s, nodes[i]]).filter(([s]) => !f || textOf(s).includes(f));
    toc.replaceChildren(...shown.map(([s]) => el("a", { href: `#/help${admin ? "/admin" : ""}?s=${seg(s.id)}`, class: `toc-item ${q.get("s") === s.id ? "active" : ""}`, text: s.title })));
    body.replaceChildren(...(shown.length ? shown.map(([, n]) => n) : [emptyState("help", "No matches", "Try other words.")]));
  };
  filter.addEventListener("input", debounce(paint, 150));
  paint();
  const other = admin ? el("a", { class: "btn", href: "#/help" }, icon("help"), el("span", { text: "User help" }))
    : isAdmin() ? el("a", { class: "btn", href: "#/help/admin" }, icon("shield"), el("span", { text: "Admin help" })) : null;
  setMain(page(admin ? "Admin help" : "Help", [other],
    el("div", { class: "help" }, el("aside", { class: "help-side" }, el("div", { class: "search-bar sm" }, icon("search"), filter), toc), body)));
  const target = q.get("s") && document.getElementById(`help-${q.get("s")}`);
  if (target) target.scrollIntoView({ block: "start" });
}

route(/^#\/help$/, (_, q) => view(false, q));
route(/^#\/help\/admin$/, (_, q) => view(true, q));
