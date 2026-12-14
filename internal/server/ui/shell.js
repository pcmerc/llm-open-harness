// App shell: layout, the left sidebar (customizable), preferences and the
// router. Views live in views/*.js and render into the main area.
"use strict";

import { el, icon, api, seg, relTime, menu, toast, errorText, modal, form, field, confirmDialog } from "./lib.js";

export const state = {
  me: null,          // {user, auth, tokens_used_today, tokens_per_day}
  prefs: {},         // server-stored UI preferences
  cleanup: [],       // per-view teardown
  draft: null,       // prefill for the New view
};

export const isAdmin = () => !!(state.me && state.me.user.role === "admin");
export const canCreate = () => !!(state.me && state.me.user.role !== "viewer");

// Menu items in the left sidebar. Users can hide and reorder them.
export const NAV = [
  { id: "new", label: "New", icon: "plus", href: "#/new", help: "new" },
  { id: "search", label: "Search", icon: "search", href: "#/search", help: "search" },
  { id: "projects", label: "Projects", icon: "folder", href: "#/projects", help: "projects", badge: "Beta" },
  { id: "library", label: "Your library", icon: "book", href: "#/library", help: "library" },
  { id: "plugins", label: "Plugins", icon: "plug", href: "#/plugins", help: "plugins" },
  { id: "scheduled", label: "Scheduled", icon: "clock", href: "#/scheduled", help: "scheduled" },
  { id: "explore", label: "Explore", icon: "compass", href: "#/explore", help: "explore", badge: "Beta" },
];

// ---------- preferences ----------

let saveTimer = null;
export function setPref(key, value) {
  state.prefs[key] = value;
  clearTimeout(saveTimer);
  saveTimer = setTimeout(() => {
    api("PUT", "/v1/me/prefs", state.prefs).catch((e) => toast(`Couldn't save preferences: ${errorText(e)}`, "error"));
  }, 400);
}

export async function loadPrefs() {
  try { state.prefs = (await api("GET", "/v1/me/prefs")) || {}; } catch (_) { state.prefs = {}; }
  applyLayout();
}

function navOrder() {
  const saved = (state.prefs.nav && state.prefs.nav.order) || [];
  const ids = saved.filter((id) => NAV.some((n) => n.id === id));
  for (const n of NAV) if (!ids.includes(n.id)) ids.push(n.id);
  return ids.map((id) => NAV.find((n) => n.id === id));
}
const navHidden = () => new Set((state.prefs.nav && state.prefs.nav.hidden) || []);

export function applyLayout() {
  fitLayout();
  const theme = state.prefs.theme || "system";
  if (theme === "system") delete document.documentElement.dataset.theme;
  else document.documentElement.dataset.theme = theme;
}

// On narrow screens the sidebars overlay the page: they start hidden on each
// navigation and toggling them there isn't saved as a preference.
const narrowLeft = () => window.matchMedia("(max-width: 800px)").matches;
const narrowRail = () => window.matchMedia("(max-width: 1100px)").matches;

export function toggleLeft() {
  const app = document.getElementById("app");
  const hide = app.dataset.left !== "hidden";
  app.dataset.left = hide ? "hidden" : "shown";
  if (!narrowLeft()) setPref("left_hidden", hide);
}

// The right side of a session shows one panel at a time: the Activity panel
// (Environment, Context, Changes, Outputs) or the Side panel (the plan).
export const PANELS = ["activity", "side"];
const savedPanel = () => {
  const p = state.prefs.panel;
  if (p === "none" || PANELS.includes(p)) return p;
  return state.prefs.rail_hidden ? "none" : "activity"; // older preference
};

export function setPanel(name) {
  const app = document.getElementById("app");
  app.dataset.panel = PANELS.includes(name) ? name : "none";
  if (!narrowRail()) setPref("panel", app.dataset.panel);
  for (const b of document.querySelectorAll(".panel-toggle")) b.setAttribute("aria-pressed", String(b.dataset.panel === app.dataset.panel));
}

// togglePanel opens a panel, or closes it if it is already open.
export function togglePanel(name) {
  setPanel(document.getElementById("app").dataset.panel === name ? "none" : name);
}

function fitLayout() {
  const app = document.getElementById("app");
  app.dataset.left = narrowLeft() || state.prefs.left_hidden ? "hidden" : "shown";
  app.dataset.panel = narrowRail() ? "none" : savedPanel();
}

// ---------- sidebar ----------

let editingNav = false;
let recentsCache = [];
let sharedCache = [];

// recentMenu is the ⋯ menu on a Recents row.
function recentMenu(anchor, s, shared) {
  const base = `/v1/sessions/${seg(s.id)}`;
  const open = { label: "Open", icon: "chat", onclick: () => go(`#/s/${seg(s.id)}`) };
  if (shared) {
    menu(anchor, [open, "-", { label: "Leave shared session", icon: "logout", danger: true, onclick: async () => {
      try { await api("DELETE", `${base}/shares/${seg(state.me.user.id)}`); toast("Removed from your list"); refreshRecents(); } catch (e) { toast(errorText(e), "error"); }
    } }]);
    return;
  }
  const items = [open];
  if (canCreate()) {
    items.push({ label: "Rename", icon: "edit", onclick: async () => {
      const t = await modal("Rename session", (close) => form({}, async (f) => close(f.elements.t.value),
        field("Title", el("input", { name: "t", value: s.title || "", maxlength: 200, autofocus: true })),
        el("div", { class: "actions" }, el("button", { type: "submit", class: "btn primary", text: "Save" }))));
      if (t === undefined) return;
      try { await api("PATCH", base, { title: t }); refreshRecents(); } catch (e) { toast(errorText(e), "error"); }
    } }, "-", { label: "Delete", icon: "trash", danger: true, onclick: async () => {
      if (!await confirmDialog("Delete session", `Delete "${s.title || "Untitled session"}", its history and its workspace record? This can't be undone.`, "Delete", true)) return;
      try {
        await api("DELETE", base);
        refreshRecents();
        if ((location.hash || "") === `#/s/${seg(s.id)}`) go("#/new");
      } catch (e) { toast(errorText(e), "error"); }
    } });
  }
  menu(anchor, items);
}

export function renderSidebar() {
  const side = document.getElementById("sidebar");
  if (!state.me) { side.replaceChildren(); return; }
  const cur = location.hash || "#/new";
  const hidden = navHidden();
  const nav = el("nav", { class: "nav", "aria-label": "Main" });
  const order = navOrder();
  if (editingNav) {
    order.forEach((n, i) => {
      const cb = el("input", { type: "checkbox", checked: !hidden.has(n.id), "aria-label": `Show ${n.label}`, onchange: () => {
        const h = navHidden();
        if (cb.checked) h.delete(n.id); else h.add(n.id);
        setPref("nav", { order: order.map((x) => x.id), hidden: [...h] });
      } });
      const move = (d) => {
        const ids = order.map((x) => x.id);
        const j = i + d;
        if (j < 0 || j >= ids.length) return;
        [ids[i], ids[j]] = [ids[j], ids[i]];
        setPref("nav", { order: ids, hidden: [...navHidden()] });
        renderSidebar();
      };
      nav.append(el("div", { class: "nav-edit-row" },
        el("label", { class: "nav-edit-label" }, cb, icon(n.icon), el("span", { text: n.label })),
        el("button", { type: "button", class: "icon-btn sm", title: "Move up", "aria-label": `Move ${n.label} up`, disabled: i === 0, onclick: () => move(-1) }, icon("up")),
        el("button", { type: "button", class: "icon-btn sm", title: "Move down", "aria-label": `Move ${n.label} down`, disabled: i === order.length - 1, onclick: () => move(1) }, icon("down"))));
    });
    nav.append(el("div", { class: "nav-edit-actions" },
      el("button", { type: "button", class: "btn ghost sm", text: "Reset", onclick: () => { setPref("nav", { order: NAV.map((n) => n.id), hidden: [] }); renderSidebar(); } }),
      el("button", { type: "button", class: "btn primary sm", text: "Done", onclick: () => { editingNav = false; renderSidebar(); } })));
  } else {
    for (const n of order) {
      if (hidden.has(n.id)) continue;
      if (n.id === "new" && !canCreate()) continue;
      const active = cur === n.href || cur.startsWith(n.href + "/") || cur.startsWith(n.href + "?");
      nav.append(el("a", { href: n.href, class: `nav-item ${active ? "active" : ""}`, "aria-current": active ? "page" : null },
        icon(n.icon), el("span", { text: n.label }), n.badge ? el("span", { class: "nav-badge", text: n.badge }) : null));
    }
    nav.append(el("button", { type: "button", class: "nav-customize", onclick: () => { editingNav = true; renderSidebar(); } },
      icon("edit"), el("span", { text: "Edit menu" })));
  }

  const recents = el("div", { class: "recents" }, el("div", { class: "side-label" },
    el("a", { href: "#/sessions", class: "side-more", title: "All sessions" }, el("span", { text: "Recents" }), icon("chevron"))));
  const list = el("div", { class: "recent-list" });
  recents.append(list);
  const row = (s, shared) => {
    const active = cur === `#/s/${seg(s.id)}`;
    const more = el("button", { type: "button", class: "icon-btn sm recent-more", title: "Session options", "aria-label": `Options for ${s.title || "Untitled session"}`, "aria-haspopup": "menu" }, icon("more"));
    more.addEventListener("click", (ev) => { ev.preventDefault(); ev.stopPropagation(); recentMenu(more, s, shared); });
    return el("div", { class: `recent ${active ? "active" : ""}` },
      el("a", { href: `#/s/${seg(s.id)}`, class: "recent-link", title: s.title || s.id },
        el("span", { class: `dot ${s.status}` }), el("span", { class: "recent-title", text: s.title || "Untitled session" }),
        shared ? el("span", { class: "recent-shared", title: "Shared with you (read-only)" }, icon("users")) : null),
      more);
  };
  list.append(...recentsCache.slice(0, 15).map((s) => row(s, false)));
  if (!recentsCache.length) list.append(el("p", { class: "muted sm", text: "No sessions yet." }));
  if (sharedCache.length) {
    list.append(el("div", { class: "side-label sub" }, el("span", { text: "Shared with you" })),
      ...sharedCache.slice(0, 10).map((s) => row(s, true)));
  }

  const u = state.me.user;
  const userBtn = el("button", { type: "button", class: "user-btn", "aria-haspopup": "menu", onclick: (ev) => {
    ev.stopPropagation();
    const items = [
      { label: "API keys", icon: "key", onclick: () => go("#/keys") },
      { label: "Notifications", icon: "bell", onclick: () => go("#/notifications") },
      { label: "Help", icon: "help", onclick: () => go("#/help") },
    ];
    if (isAdmin()) items.push({ label: "Admin", icon: "shield", onclick: () => go("#/admin") }, { label: "Admin help", icon: "help", onclick: () => go("#/help/admin") });
    items.push("-", { heading: "Theme" });
    for (const t of ["system", "light", "dark"]) {
      items.push({ label: `${t[0].toUpperCase()}${t.slice(1)}${(state.prefs.theme || "system") === t ? " ✓" : ""}`, icon: "sun", onclick: () => { setPref("theme", t); applyLayout(); } });
    }
    items.push("-", { label: "Sign out", icon: "logout", onclick: () => signOut() });
    menu(userBtn, items);
  } }, el("span", { class: "avatar", text: (u.name || u.email || "?").slice(0, 1).toUpperCase() }),
  el("span", { class: "user-meta" }, el("span", { class: "user-name", text: u.name || u.email }), el("span", { class: "user-role", text: ` · ${u.role[0].toUpperCase()}${u.role.slice(1)}` })),
  icon("more"));

  side.replaceChildren(
    el("div", { class: "side-top" },
      el("a", { href: "#/new", class: "brand" }, el("span", { class: "logo" }, icon("sparkle")), el("span", { text: "Open Harness" })),
      el("button", { type: "button", class: "icon-btn", title: "Hide sidebar (Ctrl+B)", "aria-label": "Hide sidebar", onclick: toggleLeft }, icon("sidebar"))),
    nav, recents,
    el("div", { class: "side-bottom" }, userBtn));
}

export async function refreshRecents() {
  try {
    [recentsCache, sharedCache] = await Promise.all([api("GET", "/v1/sessions?limit=30"), api("GET", "/v1/sessions?scope=shared&limit=20")]);
  } catch (_) { return; }
  renderSidebar();
}

async function signOut() {
  try { await api("POST", "/auth/logout"); } catch (_) { /* cookie cleared anyway */ }
  state.me = null;
  go("#/login");
  renderSidebar();
}

// ---------- page chrome ----------

// page builds a main-area page with a header (title, actions) and body.
export function page(title, actions, ...body) {
  return el("div", { class: "page" },
    el("header", { class: "page-head" }, leftToggle(),
      typeof title === "string" ? el("h1", { text: title }) : title,
      el("div", { class: "page-actions" }, actions || [])),
    el("div", { class: "page-body" }, ...body));
}

// leftToggle shows a "show sidebar" button while the sidebar is hidden.
export function leftToggle() {
  return el("button", { type: "button", class: "icon-btn show-left", title: "Show sidebar (Ctrl+B)", "aria-label": "Show sidebar", onclick: toggleLeft }, icon("sidebar"));
}

export function helpLink(section, admin) {
  return el("a", { href: `#/help${admin ? "/admin" : ""}?s=${seg(section)}`, class: "help-link", title: "Help", "aria-label": "Help" }, icon("help"));
}

// ---------- router ----------

const routes = [];
export function route(re, view) { routes.push({ re, view }); }
export const go = (hash) => { if (location.hash !== hash) location.hash = hash; else render(); };

export function setMain(...nodes) {
  for (const f of state.cleanup) f();
  state.cleanup = [];
  document.getElementById("main").replaceChildren(...nodes);
}

export async function render() {
  const h = location.hash || "#/new";
  if (!state.me && h !== "#/login") {
    try { state.me = await api("GET", "/v1/me", undefined, { quiet401: true }); await loadPrefs(); refreshRecents(); } catch (_) { state.me = null; }
  }
  const [path, query] = h.split("?");
  const q = new URLSearchParams(query || "");
  if (!state.me) {
    document.getElementById("app").dataset.auth = "out";
    const login = routes.find((r) => r.re.test("#/login"));
    renderSidebar();
    return login.view([], q);
  }
  document.getElementById("app").dataset.auth = "in";
  document.getElementById("app").dataset.view = "page";
  fitLayout();
  renderSidebar();
  for (const r of routes) {
    const m = r.re.exec(path === "#/login" ? "#/new" : path);
    if (m) {
      try { await r.view(m.slice(1).map(decodeURIComponent), q); } catch (e) { setMain(page("Something went wrong", null, el("p", { class: "error", text: errorText(e) }))); }
      return;
    }
  }
  go("#/new");
}

export function startKeyboard() {
  // Crossing a breakpoint re-fits the sidebars (overlays start closed).
  for (const q of ["(max-width: 800px)", "(max-width: 1100px)"]) {
    window.matchMedia(q).addEventListener("change", () => { if (state.me) fitLayout(); });
  }
  // On narrow screens, tapping the page behind the sidebar overlay closes it.
  document.getElementById("main").addEventListener("click", (e) => {
    if (e.target.closest(".show-left")) return;
    if (narrowLeft() && document.getElementById("app").dataset.left === "shown") toggleLeft();
  });
  document.addEventListener("keydown", (e) => {
    const mod = e.ctrlKey || e.metaKey;
    if (mod && e.key.toLowerCase() === "b") { e.preventDefault(); toggleLeft(); }
    else if (mod && e.code === "Period" && e.shiftKey) { e.preventDefault(); togglePanel("side"); }
    else if (mod && e.code === "Period") { e.preventDefault(); togglePanel("activity"); }
    else if (mod && e.key.toLowerCase() === "k") { e.preventDefault(); go("#/search"); }
    else if (e.key === "Escape") { document.querySelectorAll(".menu").forEach((m) => m.remove()); }
  });
}

export { relTime };
