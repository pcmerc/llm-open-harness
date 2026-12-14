// LLM Open Harness web UI. No framework, no build step.
//
// Security rules for this file:
//  - Never assign untrusted data to innerHTML/outerHTML or use
//    insertAdjacentHTML, document.write, eval or new Function. Every string
//    reaches the DOM through textContent or attribute setters (see el()).
//  - Only same-origin requests; the session cookie is HttpOnly, and state-
//    changing calls send the CSRF token from the readable cookie.
//  - URLs built from data are path segments passed through encodeURIComponent.
"use strict";

(() => {
  const main = document.getElementById("main");
  let me = null;
  let cleanup = []; // per-view teardown (e.g. EventSource)

  // ---------- helpers ----------

  function el(tag, attrs, ...children) {
    const n = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs || {})) {
      if (v === undefined || v === null || v === false) continue;
      if (k === "class") n.className = v;
      else if (k === "text") n.textContent = v;
      else if (k.startsWith("on")) n.addEventListener(k.slice(2), v);
      else if (k === "href" && !/^(#|\/(?![\/\\]))/.test(String(v))) continue; // same-origin links only
      else n.setAttribute(k, v === true ? "" : String(v));
    }
    for (const c of children.flat()) {
      if (c === null || c === undefined || c === false) continue;
      n.append(c instanceof Node ? c : document.createTextNode(String(c)));
    }
    return n;
  }

  function csrfToken() {
    for (const part of document.cookie.split(";")) {
      const [k, ...v] = part.trim().split("=");
      if (k === "__Host-olh_csrf" || k === "olh_csrf") return v.join("=");
    }
    return "";
  }

  class APIError extends Error {
    constructor(status, msg) { super(msg); this.status = status; }
  }

  async function api(method, path, body) {
    const opts = { method, credentials: "same-origin", headers: { "Accept": "application/json" } };
    if (method !== "GET") opts.headers["X-CSRF-Token"] = csrfToken();
    if (body !== undefined) {
      opts.headers["Content-Type"] = "application/json";
      opts.body = JSON.stringify(body);
    }
    const res = await fetch(path, opts);
    if (res.status === 204) return null;
    let data = null;
    try { data = await res.json(); } catch (_) { /* non-JSON */ }
    if (!res.ok) {
      if (res.status === 401 && path !== "/auth/web/login" && path !== "/v1/me") { me = null; go("#/login"); }
      throw new APIError(res.status, (data && data.error) || res.statusText);
    }
    return data;
  }

  const seg = encodeURIComponent;
  const fmtTime = (t) => (t && !t.startsWith("0001") ? new Date(t).toLocaleString() : "—");
  const go = (hash) => { if (location.hash !== hash) location.hash = hash; else route(); };

  function errorBox(e) { return el("p", { class: "error", role: "alert", text: e.message || String(e) }); }

  function setView(...nodes) {
    for (const f of cleanup) f();
    cleanup = [];
    main.replaceChildren(...nodes);
  }

  function formHandler(fn) {
    return async (ev) => {
      ev.preventDefault();
      const form = ev.currentTarget;
      const btn = form.querySelector("button[type=submit]");
      const out = form.querySelector(".form-error");
      if (btn) btn.disabled = true;
      if (out) out.replaceChildren();
      try { await fn(form); } catch (e) { if (out) out.replaceChildren(errorBox(e)); else alert(e.message); }
      finally { if (btn) btn.disabled = false; }
    };
  }

  function pretty(v) {
    if (typeof v === "string") return v;
    try { return JSON.stringify(v, null, 2); } catch (_) { return String(v); }
  }

  // ---------- auth ----------

  async function loadMe() {
    try { me = await api("GET", "/v1/me"); } catch (_) { me = null; }
    const nav = document.getElementById("nav");
    nav.hidden = !me;
    document.getElementById("nav-admin").hidden = !(me && me.user.role === "admin");
    document.getElementById("whoami").textContent = me ? `${me.user.email} (${me.user.role})` : "";
  }

  document.getElementById("logout").addEventListener("click", async () => {
    try { await api("POST", "/auth/logout"); } catch (_) { /* already gone */ }
    me = null;
    await loadMe();
    go("#/login");
  });

  async function viewLogin() {
    const providers = el("div", { class: "row" });
    const view = el("div", { class: "card login" },
      el("h1", { text: "Sign in" }), providers,
      el("form", { onsubmit: formHandler(async (f) => {
        await api("POST", "/auth/web/login", { api_key: f.elements.key.value });
        f.reset();
        await loadMe();
        go("#/sessions");
      }) },
        el("label", { for: "key", text: "API key" }),
        el("input", { id: "key", name: "key", type: "password", autocomplete: "off", required: true, placeholder: "olh_k_…" }),
        el("p", { class: "muted", text: "The key is exchanged for a browser session and is not stored in the browser." }),
        el("div", { class: "form-error" }),
        el("button", { type: "submit", text: "Sign in with API key" })));
    setView(view);
    try {
      const p = await api("GET", "/auth/providers");
      for (const name of p.oidc || []) {
        providers.append(el("a", { href: `/auth/oidc/${seg(name)}/login?web=1` },
          el("button", { type: "button", text: `Sign in with ${name}` })));
      }
      if ((p.oidc || []).length) providers.after(el("p", { class: "muted", text: "or" }));
    } catch (_) { /* SSO optional */ }
  }

  // ---------- sessions ----------

  async function viewSessions() {
    const list = el("tbody");
    const models = el("select", { name: "model", id: "model", required: true });
    const form = el("form", { class: "card", onsubmit: formHandler(async (f) => {
      const verify = f.elements.verify.value.split("\n").map((s) => s.trim()).filter(Boolean);
      const s = await api("POST", "/v1/sessions", {
        title: f.elements.title.value, model: f.elements.model.value,
        config: { system_prompt: f.elements.prompt.value, verify_commands: verify },
      });
      go(`#/s/${seg(s.id)}`);
    }) },
      el("h2", { text: "New session" }),
      el("label", { for: "title", text: "Title" }), el("input", { id: "title", name: "title", maxlength: 200 }),
      el("label", { for: "model", text: "Model" }), models,
      el("label", { for: "prompt", text: "Extra instructions (optional)" }), el("textarea", { id: "prompt", name: "prompt", maxlength: 20000 }),
      el("label", { for: "verify", text: "Verify commands, one per line (optional)" }),
      el("textarea", { id: "verify", name: "verify", placeholder: "go test ./..." }),
      el("div", { class: "form-error" }),
      el("button", { type: "submit", text: "Create" }));
    const allToggle = (me.user.role === "admin")
      ? el("label", { class: "row" }, el("input", { type: "checkbox", id: "all", onchange: () => load() }), "Show all users' sessions")
      : null;
    setView(el("h1", { text: "Sessions" }), allToggle,
      el("table", {}, el("thead", {}, el("tr", {}, ["Title", "Model", "Status", "Updated"].map((h) => el("th", { text: h })))), list),
      form);

    async function load() {
      const all = document.getElementById("all");
      const ss = await api("GET", "/v1/sessions?limit=100" + (all && all.checked ? "&all=true" : ""));
      list.replaceChildren(...(ss.length ? ss.map((s) => el("tr", {},
        el("td", {}, el("a", { href: `#/s/${seg(s.id)}`, text: s.title || s.id })),
        el("td", { text: s.model }),
        el("td", {}, el("span", { class: `badge ${s.status}`, text: s.status })),
        el("td", { text: fmtTime(s.updated_at) }))) : [el("tr", {}, el("td", { colspan: 4, class: "muted", text: "No sessions yet." }))]));
    }
    try {
      const ms = await api("GET", "/v1/models");
      models.replaceChildren(...ms.map((m) => el("option", { value: m.alias, text: `${m.alias} (${m.provider}/${m.model})` })));
      if (!ms.length) form.replaceChildren(el("p", { class: "muted", text: "No models are available to your role." }));
      await load();
    } catch (e) { main.append(errorBox(e)); }
  }

  function renderBlocks(role, blocks, results) {
    const out = [];
    for (const b of blocks || []) {
      if (b.type === "text" && b.text) {
        out.push(el("div", { class: `msg ${role}` }, el("div", { class: "who", text: role }), el("div", { class: "text", text: b.text })));
      } else if (b.type === "tool_use") {
        out.push(el("div", { class: "msg tool" }, el("div", { class: "who", text: `tool call · ${b.tool_name}` }),
          el("pre", { text: pretty(b.tool_input) })));
      } else if (b.type === "tool_result") {
        out.push(el("div", { class: `msg tool${b.is_error ? " err" : ""}` },
          el("div", { class: "who", text: b.is_error ? "tool result · error" : "tool result" }),
          el("pre", { text: b.tool_output || "" })));
      }
    }
    return out;
  }

  async function viewSession(id) {
    const transcript = el("div", { class: "transcript" });
    const approvals = el("div");
    const status = el("span", { class: "badge" });
    const title = el("h1");
    const cancelBtn = el("button", { type: "button", class: "secondary", text: "Cancel run", onclick: async () => {
      try { await api("POST", `/v1/sessions/${seg(id)}/cancel`); } catch (e) { alert(e.message); }
    } });
    const composer = el("form", { class: "composer", onsubmit: formHandler(async (f) => {
      const text = f.elements.text.value;
      if (!text.trim()) return;
      // Render first: live events for this run can arrive before the POST returns.
      const mine = renderBlocks("user", [{ type: "text", text }]);
      transcript.append(...mine);
      try { await api("POST", `/v1/sessions/${seg(id)}/messages`, { text }); }
      catch (e) { mine.forEach((n) => n.remove()); throw e; }
      f.reset();
      setStatus("running");
    }) },
      el("label", { for: "text", text: "Message" }),
      el("textarea", { id: "text", name: "text", required: true, maxlength: 200000 }),
      el("div", { class: "form-error" }),
      el("div", { class: "row" }, el("button", { type: "submit", text: "Send" }), cancelBtn));
    const files = filesPanel(id);
    setView(el("p", {}, el("a", { href: "#/sessions", text: "← Sessions" })),
      el("div", { class: "row" }, title, status), files.node, approvals, transcript, composer);

    function setStatus(s) {
      status.textContent = s;
      status.className = `badge ${s}`;
      cancelBtn.hidden = !(s === "running" || s === "waiting_approval");
    }

    const cards = new Map();
    function addApproval(a) {
      if (cards.has(a.id)) return;
      const reason = el("input", { placeholder: "Reason (optional)", maxlength: 2000 });
      const decide = async (decision) => {
        try { await api("POST", `/v1/approvals/${seg(a.id)}`, { decision, reason: reason.value }); }
        catch (e) { if (e.status !== 409) { alert(e.message); return; } }
        removeApproval(a.id);
      };
      const card = el("div", { class: "card approval", role: "alert" },
        el("strong", { text: `Approval needed: ${a.tool}` }),
        el("pre", { text: pretty(a.input) }),
        el("div", { class: "row" }, el("div", { class: "grow" }, reason),
          el("button", { type: "button", text: "Approve", onclick: () => decide("approve") }),
          el("button", { type: "button", class: "danger", text: "Deny", onclick: () => decide("deny") })));
      cards.set(a.id, card);
      approvals.append(card);
    }
    function removeApproval(aid) {
      const c = cards.get(aid);
      if (c) { c.remove(); cards.delete(aid); }
    }
    const note = (text, cls) => transcript.append(el("div", { class: `event ${cls || ""}`, text }));

    function renderUsage(u) {
      if (!u || !(u.cache_read_tokens || u.cache_write_tokens)) return;
      note(`Tokens: ${u.input_tokens} in (${u.cache_read_tokens || 0} cached, ${u.cache_write_tokens || 0} written to cache), ${u.output_tokens} out`);
    }

    let sess;
    try {
      sess = await api("GET", `/v1/sessions/${seg(id)}`);
      title.textContent = sess.title || sess.id;
      setStatus(sess.status);
      const msgs = await api("GET", `/v1/sessions/${seg(id)}/messages`);
      for (const m of msgs) {
        let blocks = [];
        try { blocks = typeof m.content === "string" ? JSON.parse(m.content) : m.content; } catch (_) { /* skip */ }
        const role = m.role === "user" && (blocks || []).every((b) => b.type === "tool_result") ? "tool" : m.role;
        transcript.append(...renderBlocks(role, blocks));
      }
      for (const a of await api("GET", `/v1/sessions/${seg(id)}/approvals?status=pending`)) {
        addApproval({ id: a.id, tool: a.tool_name, input: a.tool_input });
      }
    } catch (e) { main.append(errorBox(e)); return; }

    // Live events. EventSource sends the cookie and resumes via Last-Event-ID.
    const es = new EventSource(`/v1/sessions/${seg(id)}/events?after=${Number(sess.last_event_seq) || 0}`);
    cleanup.push(() => es.close());
    const on = (type, fn) => es.addEventListener(type, (ev) => {
      let d = {};
      try { d = JSON.parse(ev.data); } catch (_) { return; }
      fn(d);
    });
    // Live token stream: one box that the final assistant_message replaces.
    let live = null;
    const dropLive = () => { if (live) { live.box.remove(); live = null; } };
    on("run_started", () => setStatus("running"));
    on("assistant_delta", (d) => {
      if (d.reset) { dropLive(); return; }
      if (!live) {
        const text = el("div", { class: "text" });
        live = { text, box: el("div", { class: "msg assistant streaming" }, el("div", { class: "who", text: "assistant" }), text) };
        transcript.append(live.box);
      }
      live.text.textContent += d.text || "";
    });
    on("assistant_message", (d) => { dropLive(); transcript.append(...renderBlocks("assistant", d.content)); renderUsage(d.usage); });
    on("tool_result", (d) => transcript.append(...renderBlocks("tool", [{ type: "tool_result", tool_output: d.output, is_error: d.is_error }])));
    on("approval_requested", (d) => { setStatus("waiting_approval"); addApproval({ id: d.approval_id, tool: d.tool, input: d.input }); });
    on("approval_resolved", (d) => { removeApproval(d.approval_id); note(`Approval ${d.status}`); setStatus("running"); });
    on("context_compacted", (d) => note(`Context compacted (${d.messages_compacted} messages summarized)`));
    on("verification", (d) => {
      note(`Verify ${d.passed ? "passed" : "failed"}: ${d.command}`, d.passed ? "ok" : "error");
      if (!d.passed && d.output) transcript.append(el("pre", { text: d.output }));
    });
    on("error", (d) => { dropLive(); note(`Error: ${d.error}`, "error"); });
    on("run_finished", (d) => { setStatus(d.status); note(`Run finished (${d.status})`); files.refresh(); });
  }

  // ---------- workspace files ----------

  function fmtSize(n) {
    if (n < 1024) return `${n} B`;
    const u = ["KiB", "MiB", "GiB", "TiB"];
    let i = -1;
    do { n /= 1024; i++; } while (n >= 1024 && i < u.length - 1);
    return `${n.toFixed(1)} ${u[i]}`;
  }

  // filesPanel lists, downloads and uploads workspace files. Downloads are
  // plain same-origin links: the server marks them as attachments with a
  // sandboxing CSP, so workspace content never renders on this origin.
  function filesPanel(id) {
    const base = `/v1/sessions/${seg(id)}`;
    let dir = ".";
    const crumbs = el("div", { class: "crumbs" });
    const body = el("tbody");
    const msg = el("div", { class: "form-error" });
    const allLink = el("a", { class: "button secondary", download: "", text: "Download all (.tar.gz)" });
    const picker = el("input", { type: "file", multiple: true, "aria-label": "Files to upload" });
    const uploadBtn = el("button", { type: "button", text: "Upload", onclick: () => upload() });
    const panel = el("details", { class: "card files", ontoggle: () => { if (panel.open) refresh(); } },
      el("summary", { text: "Workspace files" }),
      crumbs,
      el("table", {}, el("thead", {}, el("tr", {}, el("th", { text: "Name" }), el("th", { text: "Size" }), el("th", { text: "Modified" }))), body),
      el("div", { class: "row" }, el("div", { class: "grow" }, picker), uploadBtn, allLink),
      msg);

    const join = (a, b) => (a === "." ? b : `${a}/${b}`);
    const q = (p) => `?path=${encodeURIComponent(p)}`;

    function setDir(d) { dir = d; refresh(); }

    async function refresh() {
      if (!panel.open) return;
      msg.replaceChildren();
      allLink.setAttribute("href", `${base}/archive${dir === "." ? "" : q(dir)}`);
      crumbs.replaceChildren(el("a", { href: "#", text: "workspace", onclick: (e) => { e.preventDefault(); setDir("."); } }));
      if (dir !== ".") {
        const parts = dir.split("/");
        parts.forEach((p, i) => {
          const target = parts.slice(0, i + 1).join("/");
          crumbs.append(" / ", el("a", { href: "#", text: p, onclick: (e) => { e.preventDefault(); setDir(target); } }));
        });
      }
      let data;
      try { data = await api("GET", `${base}/files${q(dir)}`); }
      catch (e) { body.replaceChildren(); msg.replaceChildren(errorBox(e)); return; }
      const rows = data.entries.map((f) => {
        let name;
        if (f.type === "dir") name = el("a", { href: "#", text: `${f.name}/`, onclick: (e) => { e.preventDefault(); setDir(f.path); } });
        else if (f.type === "file") name = el("a", { href: `${base}/files/content${q(f.path)}`, download: f.name, text: f.name });
        else name = el("span", { class: "muted", text: `${f.name} (not a regular file)` });
        return el("tr", {}, el("td", {}, name), el("td", { text: f.type === "file" ? fmtSize(f.size) : "—" }), el("td", { text: fmtTime(f.modified) }));
      });
      if (!rows.length) rows.push(el("tr", {}, el("td", { colspan: 3, class: "muted", text: "Empty directory" })));
      if (data.truncated) rows.push(el("tr", {}, el("td", { colspan: 3, class: "muted", text: "Listing truncated" })));
      body.replaceChildren(...rows);
    }

    async function upload() {
      const list = Array.from(picker.files || []);
      if (!list.length) return;
      uploadBtn.disabled = true;
      let err = null;
      try {
        for (const f of list) {
          const res = await fetch(`${base}/files/content${q(join(dir, f.name))}`, {
            method: "PUT", credentials: "same-origin", body: f,
            headers: { "X-CSRF-Token": csrfToken(), "Content-Type": "application/octet-stream", "Accept": "application/json" },
          });
          if (!res.ok) {
            let m = res.statusText;
            try { m = (await res.json()).error || m; } catch (_) { /* non-JSON */ }
            throw new APIError(res.status, `${f.name}: ${m}`);
          }
        }
        picker.value = "";
      } catch (e) { err = e; }
      finally { uploadBtn.disabled = false; }
      await refresh();
      msg.replaceChildren(err ? errorBox(err) : el("p", { class: "muted", text: `Uploaded ${list.length} file(s).` }));
    }

    return { node: panel, refresh };
  }

  // ---------- API keys ----------

  async function viewKeys() {
    const list = el("tbody");
    const created = el("div");
    setView(el("h1", { text: "API keys" }), created,
      el("table", {}, el("thead", {}, el("tr", {}, ["Name", "Prefix", "Created", "Expires", "Last used", ""].map((h) => el("th", { text: h })))), list),
      el("form", { class: "card", onsubmit: formHandler(async (f) => {
        const r = await api("POST", "/v1/apikeys", { name: f.elements.name.value, ttl_days: Number(f.elements.ttl.value) || 0 });
        f.reset();
        created.replaceChildren(el("div", { class: "card" },
          el("strong", { text: "New key — copy it now, it will not be shown again:" }),
          el("div", { class: "secret", text: r.key })));
        await load();
      }) },
        el("h2", { text: "Create key" }),
        el("label", { for: "name", text: "Name" }), el("input", { id: "name", name: "name", required: true, maxlength: 100 }),
        el("label", { for: "ttl", text: "Lifetime in days (1–365, default 90)" }), el("input", { id: "ttl", name: "ttl", type: "number", min: 1, max: 365 }),
        el("div", { class: "form-error" }),
        el("button", { type: "submit", text: "Create" })));
    async function load() {
      const ks = await api("GET", "/v1/apikeys");
      list.replaceChildren(...ks.map((k) => el("tr", {},
        el("td", { text: k.name }), el("td", {}, el("code", { text: k.prefix })),
        el("td", { text: fmtTime(k.created_at) }), el("td", { text: fmtTime(k.expires_at) }), el("td", { text: fmtTime(k.last_used_at) }),
        el("td", {}, el("button", { type: "button", class: "danger", text: "Revoke", onclick: async () => {
          if (!confirm(`Revoke key "${k.name}"?`)) return;
          try { await api("DELETE", `/v1/apikeys/${seg(k.id)}`); await load(); } catch (e) { alert(e.message); }
        } })))));
    }
    try { await load(); } catch (e) { main.append(errorBox(e)); }
  }

  // ---------- admin ----------

  async function viewAdmin() {
    const users = el("tbody");
    const audit = el("tbody");
    const roles = ["admin", "operator", "viewer"];
    const roleSelect = (cur, attrs) => el("select", attrs, roles.map((r) => el("option", { value: r, selected: r === cur, text: r })));
    setView(el("h1", { text: "Administration" }),
      el("h2", { text: "Users" }),
      el("table", {}, el("thead", {}, el("tr", {}, ["Email", "Name", "Role", "Disabled", "Last login"].map((h) => el("th", { text: h })))), users),
      el("form", { class: "card", onsubmit: formHandler(async (f) => {
        await api("POST", "/v1/admin/users", { email: f.elements.email.value, name: f.elements.uname.value, role: f.elements.role.value });
        f.reset();
        await loadUsers();
      }) },
        el("h2", { text: "Add user" }),
        el("label", { for: "email", text: "Email" }), el("input", { id: "email", name: "email", type: "email", required: true }),
        el("label", { for: "uname", text: "Name" }), el("input", { id: "uname", name: "uname" }),
        el("label", { for: "role", text: "Role" }), roleSelect("viewer", { id: "role", name: "role" }),
        el("div", { class: "form-error" }),
        el("button", { type: "submit", text: "Add" })),
      el("h2", { text: "Audit log" }),
      el("table", {}, el("thead", {}, el("tr", {}, ["Time", "Actor", "Action", "Target", "IP", "Detail"].map((h) => el("th", { text: h })))), audit));

    const patch = async (u, body) => {
      try { await api("PATCH", `/v1/admin/users/${seg(u.id)}`, body); } catch (e) { alert(e.message); }
      await loadUsers();
    };
    async function loadUsers() {
      const us = await api("GET", "/v1/admin/users");
      users.replaceChildren(...us.map((u) => el("tr", {},
        el("td", { text: u.email }), el("td", { text: u.name }),
        el("td", {}, roleSelect(u.role, { "aria-label": `Role for ${u.email}`, onchange: (ev) => patch(u, { role: ev.target.value }) })),
        el("td", {}, el("input", { type: "checkbox", checked: u.disabled, "aria-label": `Disable ${u.email}`,
          onchange: (ev) => patch(u, { disabled: ev.target.checked }) })),
        el("td", { text: fmtTime(u.last_login_at) }))));
    }
    try {
      await loadUsers();
      const es = await api("GET", "/v1/admin/audit?limit=200");
      audit.replaceChildren(...(es || []).map((a) => el("tr", {},
        el("td", { text: fmtTime(a.created_at) }), el("td", { text: a.actor_id }), el("td", { text: a.action }),
        el("td", { text: a.target }), el("td", { text: a.ip }), el("td", {}, el("code", { text: JSON.stringify(a.detail) })))));
    } catch (e) { main.append(errorBox(e)); }
  }

  // ---------- router ----------

  async function route() {
    const h = location.hash || "#/sessions";
    if (!me && h !== "#/login") { await loadMe(); }
    if (!me) return viewLogin();
    if (h === "#/login" || h === "#/sessions") return viewSessions();
    if (h === "#/keys") return viewKeys();
    if (h === "#/admin") return viewAdmin();
    const m = /^#\/s\/([^/]+)$/.exec(h);
    if (m) return viewSession(decodeURIComponent(m[1]));
    go("#/sessions");
  }

  window.addEventListener("hashchange", route);
  route();
})();
