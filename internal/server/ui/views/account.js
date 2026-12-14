// Sign-in, all sessions, API keys and administration.
"use strict";

import { el, icon, api, seg, fmtTime, relTime, form, field, toast, errorText, confirmDialog, badge, tabs, emptyState, fmtNum } from "../lib.js";
import { state, route, setMain, page, go, loadPrefs, refreshRecents, renderSidebar, isAdmin, canCreate, helpLink } from "../shell.js";

route(/^#\/login$/, async () => {
  const providers = el("div", { class: "sso" });
  const key = el("input", { id: "key", name: "key", type: "password", autocomplete: "off", required: true, placeholder: "olh_k_…" });
  setMain(el("div", { class: "login-wrap" }, el("div", { class: "login card" },
    el("div", { class: "login-brand" }, el("span", { class: "logo lg" }, icon("sparkle")), el("h1", { text: "Open Harness" })),
    el("p", { class: "muted", text: "Sign in to run and review agent sessions." }),
    providers,
    form({}, async (f) => {
      await api("POST", "/auth/web/login", { api_key: f.elements.key.value }, { quiet401: true });
      f.reset();
      state.me = await api("GET", "/v1/me");
      await loadPrefs();
      refreshRecents();
      go("#/new");
    }, field("API key", key, "The key is exchanged for a browser session and isn't stored in the browser."),
    el("button", { type: "submit", class: "btn primary block", text: "Sign in with API key" })))));
  try {
    const p = await api("GET", "/auth/providers");
    for (const name of p.oidc || []) {
      providers.append(el("a", { class: "btn block", href: `/auth/oidc/${seg(name)}/login?web=1`, text: `Continue with ${name}` }));
    }
    if ((p.oidc || []).length) providers.append(el("div", { class: "or", text: "or" }));
  } catch (_) { /* SSO is optional */ }
});

// ---------- all sessions ----------

route(/^#\/sessions$/, async (_, q) => {
  const all = q.get("all") === "true" && isAdmin();
  const list = el("div", { class: "list" });
  setMain(page("Sessions", [
    isAdmin() ? el("a", { class: "btn ghost", href: all ? "#/sessions" : "#/sessions?all=true", text: all ? "Only mine" : "All users" }) : null,
    canCreate() ? el("a", { class: "btn primary", href: "#/new" }, icon("plus"), el("span", { text: "New session" })) : null,
  ], list));
  const [ss, shared, projects] = await Promise.all([api("GET", `/v1/sessions?limit=200${all ? "&all=true" : ""}`),
    api("GET", "/v1/sessions?scope=shared&limit=200").catch(() => []), api("GET", "/v1/projects").catch(() => [])]);
  const pname = new Map(projects.map((p) => [p.id, p.name]));
  if (!ss.length && !shared.length) { list.append(emptyState("chat", "No sessions yet", "Start one from New.", canCreate() ? el("a", { class: "btn primary", href: "#/new", text: "New session" }) : null)); return; }
  list.append(...ss.map((s) => sessionRow(s, pname.get(s.project_id))));
  if (shared.length) {
    list.append(el("h2", { class: "list-heading", text: "Shared with you" }), el("p", { class: "muted sm", text: "Read-only sessions other people shared with you." }),
      ...shared.map((s) => sessionRow(s, null)));
  }
});

export function sessionRow(s, projectName) {
  return el("a", { class: "row-link", href: `#/s/${seg(s.id)}` },
    el("span", { class: `dot ${s.status}` }),
    el("span", { class: "row-main" }, el("span", { class: "row-title", text: s.title || "Untitled session" }),
      el("span", { class: "row-sub", text: [projectName, s.model, `${fmtNum(s.tokens_in + s.tokens_out)} tokens`].filter(Boolean).join(" · ") })),
    badge(s.status.replace("_", " "), s.status),
    el("span", { class: "row-time", text: relTime(s.updated_at) }));
}

// ---------- API keys ----------

route(/^#\/keys$/, async () => {
  const rows = el("tbody");
  const created = el("div");
  const name = el("input", { name: "name", required: true, maxlength: 100, placeholder: "e.g. laptop CLI" });
  const ttl = el("input", { name: "ttl", type: "number", min: 1, max: 365, placeholder: "90" });
  setMain(page(el("div", { class: "title-row" }, el("h1", { text: "API keys" }), helpLink("keys")), null,
    el("p", { class: "lead", text: "API keys let the CLI and scripts act as you. Each key is shown once; revoke any you no longer use." }),
    created,
    el("div", { class: "card" }, el("h2", { text: "Create a key" }), form({ class: "inline-form" }, async (f) => {
      const r = await api("POST", "/v1/apikeys", { name: f.elements.name.value, ttl_days: Number(f.elements.ttl.value) || 0 });
      f.reset();
      const secret = el("code", { class: "secret", text: r.key });
      created.replaceChildren(el("div", { class: "card callout" },
        el("strong", { text: "Copy your new key now. It won't be shown again." }), secret,
        el("button", { type: "button", class: "btn sm", onclick: async () => { try { await navigator.clipboard.writeText(r.key); toast("Copied"); } catch (_) { toast("Select the key and copy it", "error"); } } }, icon("copy"), el("span", { text: "Copy" }))));
      await load();
    }, field("Name", name), field("Lifetime (days, 1–365)", ttl), el("button", { type: "submit", class: "btn primary", text: "Create key" }))),
    el("div", { class: "card flush" }, el("table", { class: "table" }, el("thead", {}, el("tr", {}, ["Name", "Prefix", "Created", "Expires", "Last used", ""].map((h) => el("th", { text: h })))), rows))));
  async function load() {
    const ks = await api("GET", "/v1/apikeys");
    if (!ks.length) { rows.replaceChildren(el("tr", {}, el("td", { colspan: 6, class: "muted", text: "No API keys." }))); return; }
    rows.replaceChildren(...ks.map((k) => el("tr", {},
      el("td", { text: k.name }), el("td", {}, el("code", { text: k.prefix })),
      el("td", { text: fmtTime(k.created_at) }), el("td", { text: fmtTime(k.expires_at) }), el("td", { text: relTime(k.last_used_at) }),
      el("td", { class: "right" }, el("button", { type: "button", class: "btn danger sm", text: "Revoke", onclick: async () => {
        if (!await confirmDialog("Revoke key", `Revoke "${k.name}"? Anything using it stops working immediately.`, "Revoke", true)) return;
        try { await api("DELETE", `/v1/apikeys/${seg(k.id)}`); toast("Key revoked"); await load(); } catch (e) { toast(errorText(e), "error"); }
      } })))));
  }
  await load();
});

// ---------- admin ----------

route(/^#\/admin$/, async (_, q) => {
  if (!isAdmin()) { go("#/new"); return; }
  const roles = ["admin", "operator", "viewer"];
  const roleSelect = (cur, attrs) => el("select", attrs, roles.map((r) => el("option", { value: r, selected: r === cur, text: r })));

  const usersTab = () => {
    const rows = el("tbody");
    const patch = async (u, body) => {
      try { await api("PATCH", `/v1/admin/users/${seg(u.id)}`, body); toast("User updated"); } catch (e) { toast(errorText(e), "error"); }
      await load();
    };
    async function load() {
      const us = await api("GET", "/v1/admin/users");
      rows.replaceChildren(...us.map((u) => el("tr", {},
        el("td", { text: u.email }), el("td", { text: u.name }),
        el("td", {}, roleSelect(u.role, { "aria-label": `Role for ${u.email}`, onchange: (ev) => patch(u, { role: ev.target.value }) })),
        el("td", {}, el("label", { class: "switch" }, el("input", { type: "checkbox", checked: u.disabled, "aria-label": `Disable ${u.email}`, onchange: (ev) => patch(u, { disabled: ev.target.checked }) }), el("span", {}))),
        el("td", { text: relTime(u.last_login_at) }))));
    }
    load().catch((e) => toast(errorText(e), "error"));
    return el("div", {},
      el("div", { class: "card" }, el("h2", { text: "Add a user" }), form({ class: "inline-form" }, async (f) => {
        await api("POST", "/v1/admin/users", { email: f.elements.email.value, name: f.elements.uname.value, role: f.elements.role.value });
        f.reset();
        toast("User added");
        await load();
      }, field("Email", el("input", { name: "email", type: "email", required: true })), field("Name", el("input", { name: "uname" })),
      field("Role", roleSelect("viewer", { name: "role" })), el("button", { type: "submit", class: "btn primary", text: "Add user" }))),
      el("div", { class: "card flush" }, el("table", { class: "table" }, el("thead", {}, el("tr", {}, ["Email", "Name", "Role", "Disabled", "Last sign-in"].map((h) => el("th", { text: h })))), rows)));
  };

  const auditTab = () => {
    const rows = el("tbody");
    const filter = el("input", { type: "search", placeholder: "Filter by action, actor or target", "aria-label": "Filter audit log" });
    let all = [];
    const show = () => {
      const f = filter.value.toLowerCase();
      const items = all.filter((a) => !f || `${a.action} ${a.actor_id} ${a.target}`.toLowerCase().includes(f));
      rows.replaceChildren(...items.map((a) => el("tr", {},
        el("td", { text: fmtTime(a.created_at) }), el("td", {}, el("code", { text: (a.actor_id || "system").slice(0, 8) })), el("td", {}, badge(a.action)),
        el("td", {}, el("code", { text: (a.target || "").slice(0, 12) })), el("td", { text: a.ip }), el("td", {}, el("code", { class: "wrap", text: JSON.stringify(a.detail) })))));
    };
    filter.addEventListener("input", show);
    api("GET", "/v1/admin/audit?limit=500").then((es) => { all = es || []; show(); }).catch((e) => toast(errorText(e), "error"));
    return el("div", {}, el("div", { class: "toolbar" }, filter),
      el("div", { class: "card flush" }, el("table", { class: "table" }, el("thead", {}, el("tr", {}, ["Time", "Actor", "Action", "Target", "IP", "Detail"].map((h) => el("th", { text: h })))), rows)));
  };

  const schedulesTab = () => {
    const rows = el("tbody");
    api("GET", "/v1/schedules?all=true").then((xs) => {
      if (!xs.length) { rows.replaceChildren(el("tr", {}, el("td", { colspan: 6, class: "muted", text: "No schedules." }))); return; }
      rows.replaceChildren(...xs.map((x) => el("tr", {},
        el("td", { text: x.name }), el("td", {}, el("code", { text: (x.user_id || "").slice(0, 8) })), el("td", {}, el("code", { text: `${x.cron} (${x.timezone})` })),
        el("td", {}, badge(x.enabled ? "enabled" : "disabled", x.enabled ? "ok" : "")), el("td", { text: x.last_status || "—" }),
        el("td", { class: "right" }, el("button", { type: "button", class: "btn sm", text: x.enabled ? "Disable" : "Enable", onclick: async () => {
          try { await api("PATCH", `/v1/schedules/${seg(x.id)}`, { enabled: !x.enabled }); toast("Schedule updated"); go("#/admin?tab=schedules"); } catch (e) { toast(errorText(e), "error"); }
        } })))));
    }).catch((e) => toast(errorText(e), "error"));
    return el("div", {}, el("p", { class: "muted", text: "Every user's scheduled runs. Disable one to stop it without deleting it." }),
      el("div", { class: "card flush" }, el("table", { class: "table" }, el("thead", {}, el("tr", {}, ["Name", "Owner", "Schedule", "State", "Last run", ""].map((h) => el("th", { text: h })))), rows)));
  };

  setMain(page(el("div", { class: "title-row" }, el("h1", { text: "Administration" }), helpLink("overview", true)), null,
    tabs([{ id: "users", label: "Users", render: usersTab }, { id: "audit", label: "Audit log", render: auditTab }, { id: "schedules", label: "All schedules", render: schedulesTab }], q.get("tab") || "users")));
});

export { renderSidebar };
