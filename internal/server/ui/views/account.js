// Sign-in, all sessions, API keys and administration.
"use strict";

import { assistantsAdminTab } from "./assistants.js";
import { el, icon, api, seg, fmtTime, relTime, form, field, toast, errorText, confirmDialog, badge, tabs, emptyState, fmtNum, fmtSize, modal } from "../lib.js";
import { state, route, setMain, page, go, loadPrefs, refreshRecents, renderSidebar, isAdmin, canCreate, helpLink, money } from "../shell.js";

// What the sensitive-data guard does with what it finds.
const GUARD_ACTIONS = { off: "Off", warn: "Ask first", mask: "Mask", block: "Block" };

route(/^#\/login$/, async () => {
  const providers = el("div", { class: "sso" });
  const key = el("input", { id: "key", name: "key", type: "password", autocomplete: "off", required: true, placeholder: "olh_k_…" });
  setMain(el("div", { class: "login-wrap" }, el("div", { class: "login card" },
    el("div", { class: "login-brand" }, el("span", { class: "logo lg" }, icon("sparkle")), el("h1", { text: "Open Harness" })),
    el("p", { class: "muted", text: "Sign in to run and review agent sessions." }),
    providers,
    form({}, async (f) => {
      const r = await api("POST", "/auth/web/login", { api_key: f.elements.key.value }, { quiet401: true });
      f.reset();
      // A second factor is needed: the server set a short-lived cookie for it.
      if (r && r.mfa) { go("#/mfa"); return; }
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
  const keys = (state.me && state.me.api_keys) || { allowed: true, max_days: 365 };
  const ttl = el("input", { name: "ttl", type: "number", min: 1, max: keys.max_days, placeholder: String(Math.min(90, keys.max_days)) });
  setMain(page(el("div", { class: "title-row" }, el("h1", { text: "API keys" }), helpLink("keys")), null,
    el("p", { class: "lead", text: "API keys let the CLI and scripts act as you. Each key is shown once; revoke any you no longer use." }),
    created,
    keys.allowed ? null : el("div", { class: "card callout" }, el("p", { text: "Your administrator has turned off API keys for your role. Keys you already have stop working too." })),
    !keys.allowed ? null : el("div", { class: "card" }, el("h2", { text: "Create a key" }), form({ class: "inline-form" }, async (f) => {
      const r = await api("POST", "/v1/apikeys", { name: f.elements.name.value, ttl_days: Number(f.elements.ttl.value) || 0 });
      f.reset();
      const secret = el("code", { class: "secret", text: r.key });
      created.replaceChildren(el("div", { class: "card callout" },
        el("strong", { text: "Copy your new key now. It won't be shown again." }), secret,
        el("button", { type: "button", class: "btn sm", onclick: async () => { try { await navigator.clipboard.writeText(r.key); toast("Copied"); } catch (_) { toast("Select the key and copy it", "error"); } } }, icon("copy"), el("span", { text: "Copy" }))));
      await load();
    }, field("Name", name), field(`Lifetime (days, 1–${keys.max_days})`, ttl), el("button", { type: "submit", class: "btn primary", text: "Create key" }))),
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

// ---------- email notifications ----------

route(/^#\/notifications$/, async () => {
  const body = el("div", { class: "card" }, el("p", { class: "muted", text: "Loading…" }));
  setMain(page(el("div", { class: "title-row" }, el("h1", { text: "Notifications" }), helpLink("notifications")), null,
    el("p", { class: "lead", text: "Choose which emails you get. Emails only say what happened and link back here; they never include your prompts, files or session titles." }),
    body));
  const show = (n) => {
    if (!n.available) {
      body.replaceChildren(el("p", { class: "muted", text: "Email isn't set up on this server. Ask an administrator if you'd like notifications." }));
      return;
    }
    if (!n.events.length) {
      body.replaceChildren(el("p", { class: "muted", text: "This server doesn't send any notifications you can choose." }));
      return;
    }
    body.replaceChildren(el("h2", { text: `Email me at ${state.me.user.email} when…` }),
      el("div", { class: "stack" }, n.events.map((ev) => el("label", { class: "check-row" },
        el("span", { class: "switch" }, el("input", { type: "checkbox", checked: ev.enabled, "aria-label": ev.label, onchange: async (e) => {
          const on = e.target.checked;
          try { show(await api("PUT", "/v1/me/notifications", { [ev.kind]: on })); toast(on ? "Notification on" : "Notification off"); } catch (err) { e.target.checked = !on; toast(errorText(err), "error"); }
        } }), el("span", {})),
        el("span", { text: ev.label })))));
  };
  try { show(await api("GET", "/v1/me/notifications")); } catch (e) { body.replaceChildren(el("p", { class: "error", text: errorText(e) })); }
});

// Your data: download everything you own, and how long it is kept.
route(/^#\/data$/, async () => {
  const r = state.me.retention || {};
  const kept = [];
  if (r.chat_days) kept.push(`Chats you haven't used for ${r.chat_days} days are deleted automatically.`);
  if (r.session_days) kept.push(`Coding sessions you haven't used for ${r.session_days} days are deleted automatically, with their workspace files.`);
  if (!kept.length) kept.push("This server doesn't delete your chats or sessions automatically.");
  const guardCard = el("div", { class: "card", hidden: true }, el("div", { class: "title-row" }, el("h2", { text: "Sensitive data" }), helpLink("sensitive-data")));
  setMain(page(el("div", { class: "title-row" }, el("h1", { text: "Your data" }), helpLink("your-data")), null,
    el("div", { class: "card" }, el("h2", { text: "Download your data" }),
      el("p", { text: "One zip file with your chats (with their files), coding-session transcripts, projects, memories, library, skills, settings and token usage, as JSON and Markdown. Workspace files aren't included: download them from each session." }),
      el("p", { class: "muted sm", text: "You can download once every few minutes. Large libraries take a while." }),
      el("div", { class: "row-actions" }, el("a", { class: "btn primary", href: "/v1/me/export", download: "" }, icon("download"), el("span", { text: "Download my data" })))),
    el("div", { class: "card" }, el("h2", { text: "How long your data is kept" }), ...kept.map((t) => el("p", { text: t })),
      el("p", { class: "muted sm", text: "When an administrator deletes your account, it is disabled at once and your data is deleted after a grace period, unless they restore it." })),
    guardCard));
  // What is kept from models: the sensitive-data policy that applies to you.
  api("GET", "/v1/me/guard").then((g) => {
    const rows = [["Secrets (keys, tokens, passwords)", g.secrets], ...g.patterns.map((p) => [p.name, p.action])];
    guardCard.hidden = false;
    guardCard.append(
      el("p", { text: "Before anything you send, upload or save reaches a model (cloud or local), this server checks it. Masked items are replaced by a placeholder such as “[secret 1a2b3c4d: GitHub token]”; blocked ones are refused; with “Ask first” you choose whether to send." }),
      el("table", { class: "table" }, el("tbody", {}, rows.map(([what, a]) => el("tr", {}, el("td", { text: what }), el("td", { text: GUARD_ACTIONS[a] || a }))))),
      el("p", { class: "muted sm", text: g.restore_in_files
        ? "In coding sessions, files the agent writes get the real values back, inside the sandbox only. Pictures can't be checked."
        : "Placeholders stay as they are in files the agent writes. Pictures can't be checked." }));
  }).catch(() => {});
});

// ---------- admin ----------

route(/^#\/admin$/, async (_, q) => {
  if (!isAdmin()) { go("#/new"); return; }
  const roles = ["admin", "operator", "viewer"];
  const roleSelect = (cur, attrs) => el("select", attrs, roles.map((r) => el("option", { value: r, selected: r === cur, text: r })));

  const usersTab = () => {
    const rows = el("tbody");
    const mfaOn = !!(state.me.mfa && state.me.mfa.mode !== "off");
    const patch = async (u, body) => {
      try { await api("PATCH", `/v1/admin/users/${seg(u.id)}`, body); toast("User updated"); } catch (e) { toast(errorText(e), "error"); }
      await load();
    };
    async function load() {
      const us = await api("GET", "/v1/admin/users");
      const me = state.me.user.id;
      const del = async (u) => {
        if (!await confirmDialog(`Delete ${u.email}?`, "The account is disabled and signed out now, and its running work is stopped. Its chats, sessions, workspaces, library, memories and skills are deleted after the grace period, unless you restore it before then. Skills it shared with everyone are kept and become yours.", "Delete account", true)) return;
        try { const x = await api("DELETE", `/v1/admin/users/${seg(u.id)}`); toast(`Scheduled for deletion on ${fmtTime(x.delete_after)}`); } catch (e) { toast(errorText(e), "error"); }
        await load();
      };
      const resetMFA = async (u) => {
        if (!await confirmDialog(`Reset two-step sign-in for ${u.email}?`, "Their passkeys, authenticator apps and recovery codes are removed and they are signed out. They set up a new factor at their next sign-in. Confirm who is asking first: this is how an attacker would take over an account.", "Reset", true)) return;
        try { await api("DELETE", `/v1/admin/users/${seg(u.id)}/mfa`); toast("Two-step sign-in reset"); } catch (e) { toast(errorText(e), "error"); }
        await load();
      };
      const restore = async (u) => {
        try { await api("POST", `/v1/admin/users/${seg(u.id)}/restore`); toast("Account restored and enabled"); } catch (e) { toast(errorText(e), "error"); }
        await load();
      };
      rows.replaceChildren(...us.map((u) => {
        const pending = !!u.delete_after;
        return el("tr", {},
          el("td", {}, el("span", { text: u.email }),
            u.scim ? el("span", { class: "badge info user-badge", text: "SCIM", title: "Managed by your identity provider through SCIM: it may change this account's email, name, status and role" }) : null,
            pending ? el("div", { class: "muted sm", text: `Deleted on ${fmtTime(u.delete_after)}` }) : null),
          el("td", { text: u.name }),
          el("td", {}, roleSelect(u.role, { "aria-label": `Role for ${u.email}`, disabled: pending, onchange: (ev) => patch(u, { role: ev.target.value }) })),
          el("td", {}, el("label", { class: "switch" }, el("input", { type: "checkbox", checked: u.disabled, disabled: pending, "aria-label": `Disable ${u.email}`, onchange: (ev) => patch(u, { disabled: ev.target.checked }) }), el("span", {}))),
          el("td", { text: relTime(u.last_login_at) }),
          !mfaOn ? null : el("td", {}, u.mfa_factors ? el("span", { class: "mfa-count" }, el("span", { text: String(u.mfa_factors) }),
            u.id === me || pending ? null : el("button", { type: "button", class: "btn sm ghost", text: "Reset", "aria-label": `Reset two-step sign-in for ${u.email}`, onclick: () => resetMFA(u) }))
            : el("span", { class: "muted", text: "None" })),
          el("td", { class: "right" }, u.id === me ? null : pending
            ? el("button", { type: "button", class: "btn sm", text: "Restore", onclick: () => restore(u) })
            : el("button", { type: "button", class: "btn sm danger-ghost", text: "Delete", "aria-label": `Delete ${u.email}`, onclick: () => del(u) })));
      }));
    }
    load().catch((e) => toast(errorText(e), "error"));
    const invite = el("label", { class: "check-row", hidden: true }, el("input", { name: "invite", type: "checkbox", checked: true }), el("span", { text: "Email an invitation" }));
    api("GET", "/v1/admin/mail").then((m) => { invite.hidden = !(m.enabled && (m.events || []).includes("invite")); }).catch(() => {});
    return el("div", {},
      el("div", { class: "card" }, el("h2", { text: "Add a user" }), form({ class: "inline-form" }, async (f) => {
        const r = await api("POST", "/v1/admin/users", { email: f.elements.email.value, name: f.elements.uname.value, role: f.elements.role.value, invite: !invite.hidden && f.elements.invite.checked });
        f.reset();
        toast(r.invited ? "User added and invitation queued" : "User added");
        await load();
      }, field("Email", el("input", { name: "email", type: "email", required: true })), field("Name", el("input", { name: "uname" })),
      field("Role", roleSelect("viewer", { name: "role" })), invite, el("button", { type: "submit", class: "btn primary", text: "Add user" }))),
      el("div", { class: "card flush" }, el("table", { class: "table" }, el("thead", {}, el("tr", {}, ["Email", "Name", "Role", "Disabled", "Last sign-in", mfaOn ? "MFA factors" : null, ""].filter((h) => h !== null).map((h) => el("th", { text: h })))), rows)));
  };

  // Teams: groups of users that chats, sessions, chat projects and skills
  // can be shared with. A team linked to an SSO group gets its members
  // from sign-ins, so its members can't be edited here.
  const teamsTab = () => {
    const rows = el("tbody");
    const manage = (t) => modal(`Team: ${t.name}`, (close) => {
      const members = el("ul", { class: "share-list" });
      const addBox = el("div", {});
      const err = (e) => toast(errorText(e), "error");
      async function loadMembers() {
        let d;
        try { d = await api("GET", `/v1/admin/teams/${seg(t.id)}`); } catch (e) { members.replaceChildren(el("li", { class: "error", text: errorText(e) })); return; }
        t = d.team;
        const linked = !!t.sso_group;
        addBox.replaceChildren(linked
          ? el("p", { class: "muted sm", text: `Members come from the SSO group “${t.sso_group}” when they sign in. Unlink the group to add people by hand.` })
          : form({ class: "share-form" }, async (f) => {
            await api("POST", `/v1/admin/teams/${seg(t.id)}/members`, { email: f.elements.email.value });
            f.reset();
            await loadMembers();
            await load();
          }, el("input", { name: "email", type: "email", required: true, maxlength: 320, placeholder: "Email address of a user", "aria-label": "Email address" }),
          el("button", { type: "submit", class: "btn primary" }, icon("plus"), el("span", { text: "Add" }))));
        if (!d.members.length) { members.replaceChildren(el("li", { class: "muted sm", text: linked ? "Nobody from this group has signed in yet." : "No members yet." })); return; }
        members.replaceChildren(...d.members.map((m) => el("li", { class: "share-row" },
          el("span", { class: "avatar sm", text: (m.name || m.email || "?").slice(0, 1).toUpperCase() }),
          el("span", { class: "share-who" }, el("span", { text: m.name || m.email }), m.name ? el("span", { class: "muted sm", text: m.email }) : null),
          m.disabled ? badge("disabled") : null,
          el("span", { class: "muted sm", text: m.source === "manual" ? `added ${relTime(m.created_at)}` : `from ${m.source.toUpperCase()}` }),
          linked ? null : el("button", { type: "button", class: "btn sm danger-ghost", text: "Remove", "aria-label": `Remove ${m.email}`, onclick: async () => {
            try { await api("DELETE", `/v1/admin/teams/${seg(t.id)}/members/${seg(m.user_id)}`); } catch (e) { err(e); }
            await loadMembers();
            await load();
          } }))));
      }
      // Sensitive data: this team's override of the server's guard policy.
      const guardBox = el("div", {});
      async function loadGuard() {
        let d;
        try { d = await api("GET", `/v1/admin/teams/${seg(t.id)}/guard`); } catch (e) {
          guardBox.replaceChildren(el("p", { class: "muted sm", text: e.status === 404 ? "The sensitive-data guard isn't set up on this server." : errorText(e) }));
          return;
        }
        const pick = (name, label, server, cur) => {
          const s = el("select", { name, "aria-label": label },
            el("option", { value: "", text: `Server default (${GUARD_ACTIONS[server] || server})` }),
            ...Object.entries(GUARD_ACTIONS).map(([v, n]) => el("option", { value: v, text: n })));
          s.value = cur || "";
          return field(label, s);
        };
        guardBox.replaceChildren(form({}, async (f) => {
          const body = { secrets: f.elements.g_secrets.value, patterns: {} };
          d.server.patterns.forEach((p, i) => { const v = f.elements[`g_p${i}`].value; if (v) body.patterns[p.name] = v; });
          await api("PUT", `/v1/admin/teams/${seg(t.id)}/guard`, body);
          toast("Sensitive-data settings saved");
        },
        el("p", { class: "muted sm", text: "What happens when text sent to a model holds secrets or matches your patterns, for this team's members. Someone in several teams gets the strictest of their teams' settings." }),
        el("div", { class: "grid-2" }, pick("g_secrets", "Secrets (keys, tokens, passwords)", d.server.secrets, d.override.secrets),
          ...d.server.patterns.map((p, i) => pick(`g_p${i}`, p.name, p.action, (d.override.patterns || {})[p.name]))),
        el("div", { class: "actions" }, el("button", { type: "submit", class: "btn", text: "Save" }))));
      }
      // Monthly budget: a spending limit its members share.
      const budgetBox = el("div", {});
      async function loadBudget() {
        let d;
        try { d = await api("GET", `/v1/admin/teams/${seg(t.id)}/budget`); } catch (e) { budgetBox.replaceChildren(el("p", { class: "error", text: errorText(e) })); return; }
        const resets = new Date(d.resets_at).toLocaleDateString(undefined, { day: "numeric", month: "long", timeZone: "UTC" });
        budgetBox.replaceChildren(form({ class: "inline-form" }, async (f) => {
          await api("PUT", `/v1/admin/teams/${seg(t.id)}/budget`, { monthly_limit: Number(f.elements.limit.value || 0) });
          toast(Number(f.elements.limit.value || 0) > 0 ? "Budget saved" : "Budget removed");
          await loadBudget();
          await load();
        }, field(`Monthly limit (${d.currency})`, el("input", { name: "limit", type: "number", min: 0, max: 1000000000, step: "0.01", value: d.monthly_limit || "", placeholder: "No limit" }),
          `Spent this month: ${money(d.spent, d.currency)}. Resets on ${resets} (UTC). Empty or 0 means no limit.`),
        el("button", { type: "submit", class: "btn", text: "Save" })));
      }
      loadMembers();
      loadGuard();
      loadBudget();
      return el("div", {},
        form({}, async (f) => {
          const group = f.elements.group.value.trim();
          if (group !== (t.sso_group || "") && !await confirmDialog(group ? "Link to the SSO group?" : "Unlink the SSO group?",
            "Every current member is removed. From then on, " + (group ? "people join the team when they sign in with that group." : "you add members by hand."), group ? "Link" : "Unlink")) return;
          await api("PATCH", `/v1/admin/teams/${seg(t.id)}`, { name: f.elements.tname.value, description: f.elements.desc.value, sso_group: group });
          toast("Team saved");
          await loadMembers();
          await load();
        }, field("Name", el("input", { name: "tname", required: true, maxlength: 100, value: t.name })),
        field("Description", el("input", { name: "desc", maxlength: 1000, value: t.description || "" })),
        field("SSO group", el("input", { name: "group", maxlength: 256, value: t.sso_group || "", placeholder: "Optional: the group name or id your identity provider sends" }),
          "With a group, members come from sign-ins and can't be edited here."),
        el("div", { class: "actions" }, el("button", { type: "submit", class: "btn", text: "Save" }))),
        el("div", { class: "label sm", text: "Members" }), addBox, members,
        el("div", { class: "label sm" }, el("span", { text: "Monthly budget " }), helpLink("budgets-admin", true)), budgetBox,
        el("div", { class: "label sm" }, el("span", { text: "Sensitive data " }), helpLink("guard", true)), guardBox);
    }, { wide: true });
    async function load() {
      const [ts, b] = await Promise.all([api("GET", "/v1/admin/teams"), api("GET", "/v1/admin/budgets").catch(() => ({ teams: [] }))]);
      const budgets = new Map((b.teams || []).map((x) => [x.team_id, x]));
      if (!ts.length) { rows.replaceChildren(el("tr", {}, el("td", { colspan: 5, class: "muted", text: "No teams yet." }))); return; }
      rows.replaceChildren(...ts.map((t) => el("tr", {},
        el("td", {}, el("span", { text: t.name }), t.description ? el("div", { class: "muted sm", text: t.description }) : null),
        el("td", {}, t.sso_group ? el("code", { text: t.sso_group }) : el("span", { class: "muted", text: "Added by hand" })),
        el("td", { class: "num", text: fmtNum(t.members) }),
        el("td", { class: "num" }, budgets.has(t.id)
          ? el("span", { class: budgets.get(t.id).spent >= budgets.get(t.id).monthly_limit ? "error" : "", text: `${money(budgets.get(t.id).spent, b.currency)} of ${money(budgets.get(t.id).monthly_limit, b.currency)}` })
          : el("span", { class: "muted", text: "No limit" })),
        el("td", { class: "right" },
          el("button", { type: "button", class: "btn sm", text: "Manage", "aria-label": `Manage ${t.name}`, onclick: () => manage(t) }),
          el("button", { type: "button", class: "btn sm danger-ghost", text: "Delete", "aria-label": `Delete ${t.name}`, onclick: async () => {
            if (!await confirmDialog(`Delete ${t.name}?`, "Its members lose access to everything shared with the team. Nothing they own is deleted.", "Delete team", true)) return;
            try { await api("DELETE", `/v1/admin/teams/${seg(t.id)}`); toast("Team deleted"); } catch (e) { toast(errorText(e), "error"); }
            await load();
          } })))));
    }
    load().catch((e) => toast(errorText(e), "error"));
    return el("div", {},
      el("p", { class: "muted" }, el("span", { text: "People share chats, sessions and chat projects read-only with teams they are in; administrators give skills to teams. " }), helpLink("teams", true)),
      el("div", { class: "card" }, el("h2", { text: "Add a team" }), form({ class: "inline-form" }, async (f) => {
        await api("POST", "/v1/admin/teams", { name: f.elements.tname.value, sso_group: f.elements.group.value });
        f.reset();
        toast("Team added");
        await load();
      }, field("Name", el("input", { name: "tname", required: true, maxlength: 100 })),
      field("SSO group (optional)", el("input", { name: "group", maxlength: 256 })),
      el("button", { type: "submit", class: "btn primary", text: "Add team" }))),
      el("div", { class: "card flush" }, el("table", { class: "table" }, el("thead", {}, el("tr", {}, el("th", { text: "Team" }), el("th", { text: "Members from" }), el("th", { class: "num", text: "Members" }), el("th", { class: "num", text: "Spent this month" }), el("th", {}))), rows)));
  };

  const auditTab = () => {
    const rows = el("tbody");
    const filter = el("input", { type: "search", placeholder: "Filter by action, actor or target", "aria-label": "Filter audit log" });
    let all = [];
    const show = () => {
      const f = filter.value.toLowerCase();
      const items = all.filter((a) => !f || `${a.action} ${a.actor_id} ${a.target}`.toLowerCase().includes(f));
      rows.replaceChildren(...items.map((a) => el("tr", {},
        el("td", { class: "num muted", text: a.seq ? String(a.seq) : "—" }),
        el("td", { text: fmtTime(a.created_at) }), el("td", {}, el("code", { text: (a.actor_id || "system").slice(0, 8) })), el("td", {}, badge(a.action)),
        el("td", {}, el("code", { text: (a.target || "").slice(0, 12) })), el("td", { text: a.ip }), el("td", {}, el("code", { class: "wrap", text: JSON.stringify(a.detail) })))));
    };
    filter.addEventListener("input", show);
    const load = () => api("GET", "/v1/admin/audit?limit=500").then((es) => { all = es || []; show(); }).catch((e) => toast(errorText(e), "error"));
    load();

    // Integrity: recompute the hash chain on demand.
    const result = el("p", { class: "muted sm", text: "Every entry is chained to the one before it with a keyed hash, so a changed, inserted or removed entry shows up here." });
    const verify = el("button", { type: "button", class: "btn", onclick: async () => {
      verify.disabled = true;
      result.replaceChildren(el("span", { text: "Checking…" }));
      try {
        const v = await api("POST", "/v1/admin/audit/verify");
        const range = v.checked ? `entries ${v.first_seq} to ${v.last_seq}` : "no entries";
        result.replaceChildren(v.ok
          ? el("span", {}, badge("intact", "ok"), el("span", { text: ` Checked ${fmtNum(v.checked)} ${v.checked === 1 ? "entry" : "entries"} (${range}).${v.base_seq ? ` Entries up to ${v.base_seq} were removed by retention.` : ""}` }))
          : el("span", {}, badge("broken", "failed"), el("span", { text: ` ${v.problem}. Compare with your audit stream's copy, which carries each entry's number and hash.` })));
        load();
      } catch (e) { result.replaceChildren(el("span", { class: "error", text: errorText(e) })); }
      verify.disabled = false;
    } }, icon("check"), el("span", { text: "Check integrity" }));

    // Streams: where entries are delivered, and how far along each is.
    const streams = el("div", {});
    api("GET", "/v1/admin/audit/streams").then((s) => {
      if (!s.streams.length) {
        streams.replaceChildren(el("p", { class: "muted sm", text: "No audit streams are configured. Set audit.streams to send every entry to a SIEM webhook, syslog over TLS, a file or standard output." }));
        return;
      }
      streams.replaceChildren(el("table", { class: "table" }, el("thead", {}, el("tr", {}, ["Stream", "Destination", "Delivered", "Waiting", "Last delivery", "Problem"].map((h) => el("th", { text: h })))),
        el("tbody", {}, ...s.streams.map((x) => el("tr", {},
          el("td", {}, el("span", { text: x.name }), el("span", { class: "muted sm", text: ` ${x.type}${x.format ? ` · ${x.format}` : ""}` })),
          el("td", {}, el("code", { class: "wrap", text: x.target })),
          el("td", { class: "num", text: x.started ? fmtNum(x.delivered) : "not started" }),
          el("td", { class: "num" }, x.backlog > 0 ? badge(fmtNum(x.backlog), x.failures ? "failed" : "waiting") : el("span", { text: "0" })),
          el("td", { text: x.last_ok_at ? relTime(x.last_ok_at) : "—" }),
          el("td", { class: x.last_error ? "error sm" : "muted sm", text: x.last_error ? `${x.last_error} (${x.failures} ${x.failures === 1 ? "try" : "tries"})` : "—" }))))));
    }).catch((e) => streams.replaceChildren(el("p", { class: "error", text: errorText(e) })));

    return el("div", {},
      el("p", { class: "muted" }, el("span", { text: "Security-relevant actions, newest first. " }), helpLink("audit", true)),
      el("div", { class: "card" }, el("h2", { text: "Integrity" }), result, el("div", { class: "row-actions" }, verify)),
      el("div", { class: "card" }, el("h2", { text: "Audit streams" }), streams),
      el("div", { class: "toolbar" }, filter),
      el("div", { class: "card flush" }, el("table", { class: "table" }, el("thead", {}, el("tr", {}, ["#", "Time", "Actor", "Action", "Target", "IP", "Detail"].map((h) => el("th", { text: h })))), rows)));
  };

  // Backups: encrypted copies of the database, library, baselines and
  // (optionally) workspaces. Restoring is done with the CLI.
  const backupsTab = () => {
    const box = el("div", { class: "card" }, el("p", { class: "muted", text: "Loading…" }));
    const rows = el("tbody");
    const row = (k, v) => el("tr", {}, el("th", { text: k }), el("td", {}, v));
    let timer = 0;
    const load = async () => {
      clearTimeout(timer);
      let b;
      try { b = await api("GET", "/v1/admin/backups"); } catch (e) { box.replaceChildren(el("p", { class: "error", text: errorText(e) })); return; }
      if (!b.enabled) {
        box.replaceChildren(el("p", { class: "muted", text: "Backups are off. Set backup.key_env and backup.dir or backup.s3 in the server configuration." }), helpLink("backups", true));
        rows.replaceChildren();
        return;
      }
      const keep = [b.keep_last ? `newest ${b.keep_last}` : "", b.keep_days ? `${b.keep_days} days` : ""].filter(Boolean).join(" and ") || "all";
      const start = el("button", { type: "button", class: "btn primary", onclick: async () => {
        start.disabled = true;
        try { await api("POST", "/v1/admin/backups"); toast("Backup started"); } catch (e) { toast(errorText(e), "error"); }
        load();
      } }, icon("download"), el("span", { text: "Back up now" }));
      box.replaceChildren(el("table", { class: "table" }, el("tbody", {},
        row("Stored in", el("code", { text: b.target })),
        row("Schedule", el("span", { text: b.schedule ? `${b.schedule} (UTC)${b.next_run ? ` · next ${fmtTime(b.next_run)}` : ""}` : "On demand only" })),
        row("Includes", el("span", { text: `Database, library, change baselines${b.include_workspaces ? ", workspaces" : ""}` })),
        row("Keeps", el("span", { text: keep })))),
        el("div", { class: "row-actions" }, start));
      const runs = b.runs || [];
      rows.replaceChildren(...(runs.length ? runs.map((r) => el("tr", {},
        el("td", { text: fmtTime(r.started_at) }), el("td", {}, el("code", { class: "wrap", text: r.name })),
        el("td", {}, badge(r.status, { ok: "ok", failed: "failed", interrupted: "failed", running: "running" }[r.status] || "")),
        el("td", { class: "num", text: r.bytes ? fmtSize(r.bytes) : "—" }),
        el("td", { text: r.started_by ? "Administrator" : "Schedule or CLI" }),
        el("td", { class: "error sm", text: r.error || "" }))) : [el("tr", {}, el("td", { colspan: 6, class: "muted", text: "No backups yet." }))]));
      if (runs.some((r) => r.status === "running")) timer = setTimeout(() => { if (box.isConnected) load(); }, 3000);
    };
    load();
    return el("div", {},
      el("p", { class: "muted" }, el("span", { text: "Encrypted with the backup key. Restore with harness-server restore into a new, empty database. " }), helpLink("backups", true)),
      box,
      el("div", { class: "card flush" }, el("table", { class: "table" }, el("thead", {}, el("tr", {}, ["Started", "Name", "Status", "Size", "By", "Problem"].map((h) => el("th", { text: h })))), rows)));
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

  const emailTab = () => {
    const box = el("div", { class: "card" }, el("p", { class: "muted", text: "Loading…" }));
    const row = (k, v) => el("tr", {}, el("th", { text: k }), el("td", {}, v));
    api("GET", "/v1/admin/mail").then((m) => {
      if (!m.enabled) {
        box.replaceChildren(el("p", { class: "muted", text: "Email is off. Set mail.smtp_host (and server.public_url) in the server configuration to send invitations and notifications." }), helpLink("config", true));
        return;
      }
      const q = m.queue || {};
      const result = el("p", { class: "muted sm" });
      box.replaceChildren(
        el("table", { class: "table" }, el("tbody", {},
          row("SMTP server", el("code", { text: `${m.smtp_host}:${m.smtp_port}` })), row("Encryption", el("span", { text: m.tls })),
          row("Sign-in", el("span", { text: m.authenticated ? "Username and password" : "None" })), row("From", el("code", { text: m.from })),
          row("Events", el("span", { text: (m.events || []).join(", ") || "none" })), row("Per-user limit", el("span", { text: `${m.max_per_user_hour} per hour` })),
          row("Queue", el("span", { text: `${q.pending || 0} waiting · ${q.sent || 0} sent · ${q.failed || 0} failed · ${q.skipped || 0} skipped (last 7 days)` })))),
        el("div", { class: "row-actions" }, el("button", { type: "button", class: "btn", onclick: async (ev) => {
          ev.target.disabled = true;
          result.textContent = "Sending…";
          try { const r = await api("POST", "/v1/admin/mail/test"); result.textContent = `Sent to ${r.to}. Check that inbox.`; } catch (e) { result.textContent = errorText(e); }
          ev.target.disabled = false;
        } }, icon("bell"), el("span", { text: "Send me a test email" })), result));
    }).catch((e) => box.replaceChildren(el("p", { class: "error", text: errorText(e) })));
    return el("div", {}, el("p", { class: "muted", text: "Outgoing email for invitations and notifications. Settings come from the server configuration." }), box);
  };

  // Usage tab: tokens (and estimated cost, when models have a price) by
  // user, model, day or Chat/Code over a range of days.
  const usageTab = () => {
    const day = (d) => d.toISOString().slice(0, 10);
    const now = new Date();
    const from = el("input", { type: "date", value: day(new Date(now.getTime() - 29 * 864e5)), max: day(now) });
    const to = el("input", { type: "date", value: day(now), max: day(now) });
    const opts = (xs) => xs.map(([v, t]) => el("option", { value: v, text: t }));
    const by = el("select", {}, opts([["user", "User"], ["model", "Model"], ["day", "Day"], ["source", "Where"]]));
    const source = el("select", {}, opts([["", "Everywhere"], ["chat", "Chat only"], ["code", "Code only"], ["search", "Search only"], ["voice", "Voice only"]]));
    const csv = el("a", { class: "btn", download: "" }, icon("download"), el("span", { text: "Download CSV" }));
    const summary = el("div", { class: "usage-summary" });
    const box = el("div", {});
    const params = () => {
      const p = new URLSearchParams({ from: from.value, to: to.value, by: by.value });
      if (source.value) p.set("source", source.value);
      return p;
    };
    const money = (n, cur) => `${new Intl.NumberFormat(undefined, { minimumFractionDigits: 2, maximumFractionDigits: n < 1 ? 4 : 2 }).format(n)} ${cur}`;
    const stat = (label, value) => el("div", { class: "usage-stat" }, el("div", { class: "muted sm", text: label }), el("div", { class: "usage-num", text: value }));
    const heads = { user: "User", model: "Model", day: "Day", source: "Where" };
    const labelOf = (b, x) => b === "source" ? ({ chat: "Chat", code: "Code", search: "Search", voice: "Voice" }[x.key] || x.key) : x.label;
    async function load() {
      const p = params();
      csv.href = `/v1/admin/usage?${p}&format=csv`;
      box.replaceChildren(el("p", { class: "muted", text: "Loading…" }));
      try {
        const r = await api("GET", `/v1/admin/usage?${p}`);
        const t = r.total;
        summary.replaceChildren(stat("Requests", fmtNum(t.requests)), stat("Input tokens", fmtNum(t.input_tokens)), stat("Output tokens", fmtNum(t.output_tokens)),
          r.priced ? stat(t.cost_partial ? "Estimated cost (partial)" : "Estimated cost", money(t.cost || 0, r.currency)) : null);
        if (!r.rows.length) { box.replaceChildren(el("p", { class: "muted", text: "No usage in this range." })); return; }
        const most = Math.max(...r.rows.map((x) => x.input_tokens + x.output_tokens), 1);
        const cols = [heads[r.by], "Requests", "Input", "Output", "Cached input", r.priced ? "Estimated cost" : null, "Share"].filter(Boolean);
        const rows = r.rows.map((x) => el("tr", {},
          el("td", {}, r.by === "model" || r.by === "day" ? el("code", { text: x.label }) : el("span", { text: labelOf(r.by, x) })),
          el("td", { class: "num", text: fmtNum(x.requests) }), el("td", { class: "num", text: fmtNum(x.input_tokens) }), el("td", { class: "num", text: fmtNum(x.output_tokens) }),
          el("td", { class: "num", text: fmtNum(x.cache_read_tokens) }),
          r.priced ? el("td", { class: "num", text: x.cost == null ? "—" : money(x.cost, r.currency) + (x.cost_partial ? " *" : "") }) : null,
          el("td", {}, el("progress", { max: most, value: x.input_tokens + x.output_tokens, "aria-label": "Share of tokens" }))));
        const notes = [];
        if (r.priced && r.unpriced_models.length) notes.push(el("p", { class: "muted sm", text: `* Has no price, so not in the cost: ${r.unpriced_models.join(", ")}. Set price on these models in the configuration.` }));
        if (!r.priced) notes.push(el("p", { class: "muted sm" }, el("span", { text: "Set price on models in the configuration to see estimated costs. " }), helpLink("usage", true)));
        box.replaceChildren(el("div", { class: "card flush" }, el("table", { class: "table" }, el("thead", {}, el("tr", {}, cols.map((h, i) => el("th", { text: h, class: i > 0 && h !== "Share" ? "num" : "" })))), el("tbody", {}, rows))), ...notes);
      } catch (e) { box.replaceChildren(el("p", { class: "error", text: errorText(e) })); }
    }
    for (const c of [from, to, by, source]) c.addEventListener("change", load);
    load();
    return el("div", {},
      el("p", { class: "muted" }, el("span", { text: "Tokens used in Chat, Code and Search (embeddings), counted per day (UTC). Costs are estimates from the prices in the configuration. " }), helpLink("usage", true)),
      el("div", { class: "toolbar" }, field("From", from), field("To", to), field("Group by", by), field("Where", source), csv),
      summary, box);
  };

  // Models tab: configured providers, and what each one says it serves.
  // Model ids come from the provider, so they are only ever shown as text
  // and quoted as JSON strings (valid YAML) in the snippet.
  const modelsTab = () => {
    const box = el("div", {}, el("p", { class: "muted", text: "Loading…" }));
    const aliasFor = (id) => (id.split("/").pop() || id).toLowerCase().replace(/[^a-z0-9.\-]+/g, "-").replace(/^-+|-+$/g, "") || "model";
    const providerCard = (p) => {
      const out = el("div", {});
      const head = el("div", { class: "card-head" }, el("div", { class: "card-icon" }, icon("cpu")), el("h3", { text: p.name }), badge(p.type),
        p.insecure_http ? badge("plain http", "warn") : null);
      const meta = el("p", { class: "muted sm" }, p.base_url ? el("code", { text: p.base_url }) : el("span", { text: "default address" }),
        el("span", { text: ` · configured: ${(p.configured_models || []).join(", ") || "none"}` }));
      const list = async (ev) => {
        ev.target.disabled = true;
        out.replaceChildren(el("p", { class: "muted sm", text: "Asking the provider…" }));
        try {
          const r = await api("GET", `/v1/admin/providers/${seg(p.name)}/models`);
          const configured = new Set(p.configured_models || []);
          const picked = new Set();
          const snippet = el("pre", { class: "snippet" });
          const copy = el("button", { type: "button", class: "btn sm", hidden: true, onclick: async () => { try { await navigator.clipboard.writeText(snippet.textContent); toast("Copied"); } catch (_) { toast("Select the text and copy it", "error"); } } }, icon("copy"), el("span", { text: "Copy" }));
          const refresh = () => {
            const lines = ["models:"];
            for (const id of picked) lines.push(`  - alias: ${JSON.stringify(aliasFor(id))}`, `    provider: ${JSON.stringify(p.name)}`, `    model: ${JSON.stringify(id)}`);
            snippet.textContent = picked.size ? lines.join("\n") : "Tick models to get configuration you can paste into the models section.";
            copy.hidden = !picked.size;
          };
          refresh();
          const rows = (r.models || []).map((id) => el("tr", {},
            el("td", {}, configured.has(id) ? badge("configured", "ok") : el("input", { type: "checkbox", "aria-label": `Add ${id}`, onchange: (e) => { if (e.target.checked) picked.add(id); else picked.delete(id); refresh(); } })),
            el("td", {}, el("code", { text: id }))));
          out.replaceChildren(rows.length
            ? el("div", {}, el("div", { class: "card flush" }, el("table", { class: "table" }, el("thead", {}, el("tr", {}, ["", "Model id"].map((h) => el("th", { text: h })))), el("tbody", {}, rows))), snippet, el("div", { class: "row-actions" }, copy))
            : el("p", { class: "muted sm", text: "The provider lists no models." }));
        } catch (e) { out.replaceChildren(el("p", { class: "error", text: errorText(e) })); }
        ev.target.disabled = false;
      };
      return el("div", { class: "card" }, head, meta,
        p.can_list_models ? el("div", { class: "row-actions" }, el("button", { type: "button", class: "btn", onclick: list }, icon("search"), el("span", { text: "List available models" }))) : el("p", { class: "muted sm", text: "This provider type can't list its models." }),
        out);
    };
    api("GET", "/v1/admin/providers").then((ps) => {
      box.replaceChildren(...(ps.length ? ps.map(providerCard) : [el("p", { class: "muted", text: "No providers are configured." })]));
    }).catch((e) => box.replaceChildren(el("p", { class: "error", text: errorText(e) })));
    return el("div", {}, el("p", { class: "muted" }, el("span", { text: "Model providers from the server configuration, including local servers such as Ollama and vLLM. API keys are never shown. " }), helpLink("local-models", true)), box);
  };

  setMain(page(el("div", { class: "title-row" }, el("h1", { text: "Administration" }), helpLink("overview", true)), null,
    tabs([{ id: "users", label: "Users", render: usersTab }, { id: "teams", label: "Teams", render: teamsTab }, { id: "assistants", label: "Assistants", render: assistantsAdminTab }, { id: "audit", label: "Audit log", render: auditTab }, { id: "usage", label: "Usage", render: usageTab }, { id: "schedules", label: "All schedules", render: schedulesTab }, { id: "models", label: "Models", render: modelsTab }, { id: "email", label: "Email", render: emailTab }, { id: "backups", label: "Backups", render: backupsTab }], q.get("tab") || "users")));
});

export { renderSidebar };
