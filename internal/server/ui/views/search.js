// Search: sessions, messages, projects and library items.
"use strict";

import { el, icon, api, seg, relTime, debounce, emptyState, errorText } from "../lib.js";
import { route, setMain, page, isAdmin, helpLink } from "../shell.js";

const KINDS = {
  session: { label: "Sessions", icon: "chat", href: (h) => `#/s/${seg(h.id)}` },
  message: { label: "Messages", icon: "chat", href: (h) => `#/s/${seg(h.session_id)}` },
  project: { label: "Projects", icon: "folder", href: (h) => `#/projects/${seg(h.id)}` },
  prompt: { label: "Saved prompts", icon: "book", href: () => "#/library?tab=prompts" },
  file: { label: "Library files", icon: "file", href: () => "#/library?tab=files" },
  chat: { label: "Chats", icon: "chat", href: (h) => `#/chat/c/${seg(h.chat_id)}` },
  chat_message: { label: "Chat messages", icon: "chat", href: (h) => `#/chat/c/${seg(h.chat_id)}?m=${seg(h.id)}` },
};

route(/^#\/search$/, async (_, q) => {
  const input = el("input", { type: "search", class: "search-input", placeholder: "Search sessions, chats, projects and your library", "aria-label": "Search", autofocus: true, maxlength: 200, value: q.get("q") || "" });
  const all = isAdmin() ? el("input", { type: "checkbox", checked: q.get("all") === "true" }) : null;
  const results = el("div", { class: "search-results" });
  let seq = 0;
  let meaning = false; // the server may rank by meaning for this user
  const item = (h, k, tag) => el("a", { class: "result", href: KINDS[k].href(h) },
    el("div", { class: "result-title" }, el("strong", { text: h.title || "Untitled" }),
      tag ? el("span", { class: "badge", text: KINDS[k].label }) : null,
      el("span", { class: "muted sm", text: relTime(h.updated_at) })),
    h.snippet ? el("p", { class: "snippet", text: h.snippet }) : null);
  // run searches by words; withMeaning also asks the embedding model for
  // related items, which sends the search text to it.
  const run = async (withMeaning) => {
    const text = input.value.trim();
    const params = new URLSearchParams({ q: text });
    if (all && all.checked) params.set("all", "true");
    history.replaceState(null, "", `#/search${text ? `?${params}` : ""}`);
    const mine = ++seq;
    if (text.length < 2) { results.replaceChildren(emptyState("search", "Search everything", "Type at least two characters. Matches titles, message text, tool calls, your chats, projects, saved prompts and file names.")); return; }
    if (withMeaning) params.set("meaning", "true");
    let data;
    try { data = await api("GET", `/v1/search?${params}`); } catch (e) { if (mine === seq) results.replaceChildren(el("p", { class: "error", text: errorText(e) })); return; }
    if (mine !== seq) return;
    meaning = !!data.meaning;
    const related = (data.related || []).filter((h) => KINDS[h.kind]);
    const pending = meaning && !withMeaning;
    if (!data.hits.length && !related.length && !pending) { results.replaceChildren(emptyState("search", "No matches", `Nothing matched "${text}".`)); return; }
    const groups = Object.keys(KINDS).map((k) => [k, data.hits.filter((h) => h.kind === k)]).filter(([, hs]) => hs.length);
    const out = groups.map(([k, hs]) => el("section", { class: "result-group" },
      el("h2", { class: "group-title" }, icon(KINDS[k].icon), el("span", { text: `${KINDS[k].label} (${hs.length})` })),
      el("div", { class: "result-list" }, hs.map((h) => item(h, k, false)))));
    if (pending) out.push(el("p", { class: "muted sm", text: "Looking for related items by meaning…" }));
    else if (related.length) out.push(el("section", { class: "result-group" },
      el("h2", { class: "group-title" }, icon("search"), el("span", { text: `Related by meaning (${related.length})` })),
      el("div", { class: "result-list" }, related.map((h) => item(h, h.kind, true)))));
    else if (meaning && !data.hits.length) out.push(emptyState("search", "No matches", `Nothing matched "${text}".`));
    results.replaceChildren(...out);
    if (pending) slow();
  };
  const deb = debounce(() => run(false), 250);
  // The embedding model is asked only once typing pauses, or on Enter.
  const slow = debounce(() => { if (meaning) run(true); }, 700);
  input.addEventListener("input", deb);
  input.addEventListener("keydown", (e) => { if (e.key === "Enter") { e.preventDefault(); run(meaning); } });
  if (all) all.addEventListener("change", () => run(false));
  setMain(page("Search", [helpLink("search")],
    el("div", { class: "search-bar" }, icon("search"), input),
    all ? el("label", { class: "check" }, all, el("span", { text: "Include every user's sessions (admin; chats stay your own)" })) : null,
    results));
  input.focus();
  run(false);
});
