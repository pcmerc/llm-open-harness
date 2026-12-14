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
  const run = async () => {
    const text = input.value.trim();
    const params = new URLSearchParams({ q: text });
    if (all && all.checked) params.set("all", "true");
    history.replaceState(null, "", `#/search${text ? `?${params}` : ""}`);
    if (text.length < 2) { results.replaceChildren(emptyState("search", "Search everything", "Type at least two characters. Matches titles, message text, tool calls, your chats, projects, saved prompts and file names.")); return; }
    const mine = ++seq;
    let data;
    try { data = await api("GET", `/v1/search?${params}`); } catch (e) { results.replaceChildren(el("p", { class: "error", text: errorText(e) })); return; }
    if (mine !== seq) return;
    if (!data.hits.length) { results.replaceChildren(emptyState("search", "No matches", `Nothing matched "${text}".`)); return; }
    const groups = Object.keys(KINDS).map((k) => [k, data.hits.filter((h) => h.kind === k)]).filter(([, hs]) => hs.length);
    results.replaceChildren(...groups.map(([k, hs]) => el("section", { class: "result-group" },
      el("h2", { class: "group-title" }, icon(KINDS[k].icon), el("span", { text: `${KINDS[k].label} (${hs.length})` })),
      el("div", { class: "result-list" }, hs.map((h) => el("a", { class: "result", href: KINDS[k].href(h) },
        el("div", { class: "result-title" }, el("strong", { text: h.title || "Untitled" }), el("span", { class: "muted sm", text: relTime(h.updated_at) })),
        h.snippet ? el("p", { class: "snippet", text: h.snippet }) : null))))));
  };
  const deb = debounce(run, 250);
  input.addEventListener("input", deb);
  if (all) all.addEventListener("change", run);
  setMain(page("Search", [helpLink("search")],
    el("div", { class: "search-bar" }, icon("search"), input),
    all ? el("label", { class: "check" }, all, el("span", { text: "Include every user's sessions (admin; chats stay your own)" })) : null,
    results));
  input.focus();
  run();
});
