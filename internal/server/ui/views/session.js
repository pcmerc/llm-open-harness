// Session view: transcript, composer and the session rail (Environment,
// Context, Changes, Outputs).
"use strict";

import { el, icon, api, seg, relTime, fmtSize, fmtNum, pretty, richText, toast, errorText, modal, confirmDialog,
  menu, badge, form, field, debounce, csrfToken, APIError } from "../lib.js";
import { state, route, setMain, go, leftToggle, toggleRail, setPref, refreshRecents, helpLink } from "../shell.js";
import { pickPrompt } from "./new.js";

// summary of a tool call for display ("go test ./...", "src/main.go").
function subject(name, input) {
  let v = input;
  if (typeof v === "string") { try { v = JSON.parse(v); } catch (_) { return ""; } }
  if (!v || typeof v !== "object") return "";
  return String(v.command || v.path || v.url || v.pattern || v.query || "").split("\n")[0].slice(0, 120);
}

route(/^#\/s\/([^/]+)$/, async ([id]) => {
  const base = `/v1/sessions/${seg(id)}`;
  let sess = await api("GET", base);
  let projects = [];
  try { projects = await api("GET", "/v1/projects"); } catch (_) { /* viewers */ }
  const mine = sess.user_id === state.me.user.id;
  const canRun = state.me.user.role !== "viewer" && (mine || state.me.user.role === "admin");

  // ---------- header ----------
  const titleEl = el("h1", { class: "session-title", text: sess.title || "Untitled session" });
  const crumb = el("div", { class: "crumb" });
  const statusEl = el("span", { class: "badge" });
  const stopBtn = el("button", { type: "button", class: "btn sm danger-ghost", hidden: true, onclick: async () => {
    try { await api("POST", `${base}/cancel`); toast("Cancelling…"); } catch (e) { toast(errorText(e), "error"); }
  } }, icon("stop"), el("span", { text: "Stop" }));
  const moreBtn = el("button", { type: "button", class: "icon-btn", title: "More", "aria-label": "Session menu", "aria-haspopup": "menu" }, icon("more"));
  const railBtn = el("button", { type: "button", class: "icon-btn rail-toggle", title: "Hide or show session rail (Ctrl+.)", "aria-label": "Session rail", "aria-pressed": String(document.getElementById("app").dataset.rail !== "hidden"), onclick: toggleRail }, icon("rail"));

  const renderCrumb = () => {
    const p = projects.find((x) => x.id === sess.project_id);
    crumb.replaceChildren(p ? el("a", { href: `#/projects/${seg(p.id)}`, text: p.name }) : el("a", { href: "#/sessions", text: "Sessions" }), el("span", { class: "sep", text: "/" }));
    titleEl.textContent = sess.title || "Untitled session";
  };
  renderCrumb();

  const rename = async () => {
    const t = await modal("Rename session", (close) => form({}, async (f) => close(f.elements.t.value),
      field("Title", el("input", { name: "t", value: sess.title || "", maxlength: 200, autofocus: true })),
      el("div", { class: "actions" }, el("button", { type: "submit", class: "btn primary", text: "Save" }))));
    if (t === undefined) return;
    try { sess = { ...sess, ...(await api("PATCH", base, { title: t })) }; renderCrumb(); refreshRecents(); } catch (e) { toast(errorText(e), "error"); }
  };
  const move = async () => {
    const pid = await modal("Move to project", (close) => form({}, async (f) => close(f.elements.p.value),
      field("Project", el("select", { name: "p" }, el("option", { value: "", text: "No project" }), projects.map((p) => el("option", { value: p.id, text: p.name, selected: p.id === sess.project_id })))),
      el("p", { class: "hint", text: "The session picks up the project's instructions, memory and disabled tools on its next run." }),
      el("div", { class: "actions" }, el("a", { class: "btn ghost", href: "#/projects", text: "Manage projects" }), el("button", { type: "submit", class: "btn primary", text: "Move" }))));
    if (pid === undefined) return;
    try { sess = { ...sess, ...(await api("PATCH", base, { project_id: pid })) }; renderCrumb(); envCard.refresh(); ctxCard.refresh(); toast("Moved"); } catch (e) { toast(errorText(e), "error"); }
  };
  moreBtn.addEventListener("click", (ev) => {
    ev.stopPropagation();
    const items = [];
    if (canRun) items.push({ label: "Rename", icon: "edit", onclick: rename }, { label: "Move to project", icon: "folder", onclick: move });
    items.push({ label: "Workspace files", icon: "file", onclick: () => filesDialog(sess, canRun) },
      { label: "Download workspace (.tar.gz)", icon: "download", onclick: () => { location.href = `${base}/archive`; } });
    items.push("-", { heading: "View options" },
      { label: document.getElementById("app").dataset.rail === "hidden" ? "Show session rail" : "Hide session rail", icon: "rail", onclick: toggleRail });
    if (canRun) items.push("-", { label: "Delete session", icon: "trash", danger: true, onclick: async () => {
      if (!await confirmDialog("Delete session", "Delete this session, its history and its workspace record? This can't be undone.", "Delete", true)) return;
      try { await api("DELETE", base); refreshRecents(); go("#/sessions"); } catch (e) { toast(errorText(e), "error"); }
    } });
    menu(moreBtn, items);
  });

  // ---------- transcript ----------
  const transcript = el("div", { class: "transcript", "aria-live": "polite" });
  const approvals = el("div", { class: "approvals" });
  const toolChips = new Map(); // tool_use_id -> {box, out, state}
  const scroller = el("div", { class: "scroller" }, transcript, approvals);
  const atBottom = () => scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight < 80;
  const stick = (fn) => { const b = atBottom(); fn(); if (b) scroller.scrollTop = scroller.scrollHeight; };

  function toolChip(id, name, input) {
    const out = el("pre", { class: "tool-out", hidden: true });
    const st = el("span", { class: "tool-state running", title: "Running" });
    const box = el("details", { class: "tool" },
      el("summary", {}, st, icon("terminal"), el("code", { class: "tool-name", text: name }), el("span", { class: "tool-subj", text: subject(name, input) })),
      el("div", { class: "tool-body" }, el("div", { class: "label sm", text: "Input" }), el("pre", { text: pretty(typeof input === "string" ? safeParse(input) : input) }), out));
    const chip = { box, out, st };
    if (id) toolChips.set(id, chip);
    return box;
  }
  function finishTool(id, output, isError, name) {
    let c = toolChips.get(id);
    if (!c) { transcript.append(toolChip(id, name || "tool", {})); c = toolChips.get(id); }
    if (!c) return;
    c.st.className = `tool-state ${isError ? "err" : "ok"}`;
    c.st.title = isError ? "Failed" : "Done";
    c.out.hidden = false;
    c.out.textContent = output || "(no output)";
    c.out.before(el("div", { class: "label sm", text: isError ? "Error" : "Output" }));
  }
  function msgBox(role, ...body) {
    const who = { user: "You", assistant: "Agent" }[role] || role;
    return el("div", { class: `msg ${role}` }, el("div", { class: "who" }, role === "assistant" ? el("span", { class: "logo xs" }, icon("sparkle")) : null, el("span", { text: who })), ...body);
  }
  function renderMessage(role, blocks) {
    blocks = blocks || [];
    if (role === "user" && blocks.length && blocks.every((b) => b.type === "tool_result")) {
      for (const b of blocks) finishTool(b.tool_use_id, b.tool_output, b.is_error);
      return;
    }
    const texts = blocks.filter((b) => b.type === "text" && b.text);
    if (texts.length) transcript.append(msgBox(role, ...texts.map((b) => role === "assistant" ? richText(b.text) : el("div", { class: "text", text: b.text }))));
    for (const b of blocks.filter((x) => x.type === "tool_use")) transcript.append(toolChip(b.tool_use_id, b.tool_name, b.tool_input));
  }
  const note = (text, cls) => transcript.append(el("div", { class: `event ${cls || ""}`, text }));

  const cards = new Map();
  function addApproval(a) {
    if (cards.has(a.id)) return;
    const reason = el("input", { placeholder: "Reason (optional)", maxlength: 2000, "aria-label": "Reason" });
    const decide = async (decision) => {
      try { await api("POST", `/v1/approvals/${seg(a.id)}`, { decision, reason: reason.value }); }
      catch (e) { if (e.status !== 409) { toast(errorText(e), "error"); return; } }
      removeApproval(a.id);
    };
    const card = el("div", { class: "approval", role: "alert" },
      el("div", { class: "approval-head" }, icon("shield"), el("strong", { text: `Approve ${a.tool}?` }), el("span", { class: "muted sm", text: subject(a.tool, a.input) })),
      el("pre", { text: pretty(a.input) }),
      canRun ? el("div", { class: "approval-actions" }, reason,
        el("button", { type: "button", class: "btn danger-ghost", text: "Deny", onclick: () => decide("deny") }),
        el("button", { type: "button", class: "btn primary", text: "Approve", onclick: () => decide("approve") })) : el("p", { class: "muted", text: "Waiting for the session owner." }));
    cards.set(a.id, card);
    stick(() => approvals.append(card));
  }
  function removeApproval(aid) { const c = cards.get(aid); if (c) { c.remove(); cards.delete(aid); } }

  // ---------- composer ----------
  const input = el("textarea", { class: "composer-input", rows: 1, maxlength: 200000, placeholder: canRun ? "Message the agent…  (Enter to send, Shift+Enter for a new line)" : "Read-only", disabled: !canRun, "aria-label": "Message" });
  const autosize = () => { input.style.height = "auto"; input.style.height = `${Math.min(input.scrollHeight, 260)}px`; };
  input.addEventListener("input", autosize);
  const sendBtn = el("button", { type: "submit", class: "btn primary icon-only", title: "Send", "aria-label": "Send", disabled: !canRun }, icon("up"));
  const attach = el("input", { type: "file", multiple: true, hidden: true, onchange: async () => {
    const files = [...attach.files];
    attach.value = "";
    for (const f of files) {
      try { await rawPut(`${base}/files/content?path=${encodeURIComponent(f.name)}`, f); toast(`Uploaded ${f.name}`); }
      catch (e) { toast(`${f.name}: ${errorText(e)}`, "error"); }
    }
    changesCard.refresh();
  } });
  const composer = form({ class: "composer" }, async () => {
    const text = input.value;
    if (!text.trim()) return;
    const mineBox = msgBox("user", el("div", { class: "text", text }));
    stick(() => transcript.append(mineBox));
    try { await api("POST", `${base}/messages`, { text }); }
    catch (e) { mineBox.remove(); throw e; }
    input.value = "";
    autosize();
    setStatus("running");
  }, el("div", { class: "composer-box" }, input,
    el("div", { class: "composer-bar" },
      el("div", { class: "composer-tools" },
        el("button", { type: "button", class: "icon-btn", title: "Attach files to the workspace", "aria-label": "Attach files", disabled: !canRun, onclick: () => attach.click() }, icon("upload")),
        el("button", { type: "button", class: "icon-btn", title: "Insert a saved prompt", "aria-label": "Insert a saved prompt", disabled: !canRun, onclick: async () => {
          const t = await pickPrompt().catch((e) => toast(errorText(e), "error"));
          if (t) { input.value = input.value ? `${input.value}\n\n${t}` : t; autosize(); input.focus(); }
        } }, icon("book")), attach),
      el("div", { class: "composer-tools" }, stopBtn, sendBtn))));
  input.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !e.shiftKey && !e.isComposing) { e.preventDefault(); composer.requestSubmit(); }
  });

  function setStatus(s) {
    sess.status = s;
    statusEl.textContent = s.replace("_", " ");
    statusEl.className = `badge ${s}`;
    stopBtn.hidden = !(canRun && (s === "running" || s === "waiting_approval"));
    outCard.setRunning(s === "running" || s === "waiting_approval");
  }

  // ---------- rail ----------
  const envCard = environmentCard(sess, canRun, () => projects, (s) => { sess = { ...sess, ...s }; renderCrumb(); });
  const ctxCard = contextCard(base);
  const changesCard = changesCardFor(base, canRun);
  const outCard = outputsCard();
  const rail = el("aside", { class: "rail", "aria-label": "Session details" },
    el("div", { class: "rail-head" }, el("span", { class: "rail-title", text: "Session details" }), helpLink("session-rail"),
      el("button", { type: "button", class: "icon-btn", title: "Hide session rail (Ctrl+.)", "aria-label": "Hide session rail", onclick: toggleRail }, icon("x"))),
    envCard.node, ctxCard.node, changesCard.node, outCard.node);

  setMain(el("div", { class: "session" },
    el("div", { class: "session-main" },
      el("header", { class: "session-head" }, leftToggle(), el("div", { class: "session-heading" }, crumb, titleEl), statusEl,
        el("div", { class: "page-actions" }, railBtn, moreBtn)),
      scroller,
      el("div", { class: "composer-wrap" }, composer)),
    rail));
  document.getElementById("app").dataset.view = "session";
  titleEl.addEventListener("dblclick", () => { if (canRun) rename(); });
  setStatus(sess.status);

  // ---------- history ----------
  const msgs = await api("GET", `${base}/messages`);
  for (const m of msgs) {
    let blocks = [];
    try { blocks = typeof m.content === "string" ? JSON.parse(m.content) : m.content; } catch (_) { /* skip */ }
    renderMessage(m.role, blocks);
  }
  // Tool chips with no result yet were interrupted, unless a run is active.
  if (sess.status !== "running" && sess.status !== "waiting_approval") {
    for (const c of toolChips.values()) if (c.st.classList.contains("running")) { c.st.className = "tool-state err"; c.st.title = "Interrupted"; }
  }
  for (const a of await api("GET", `${base}/approvals?status=pending`)) addApproval({ id: a.id, tool: a.tool_name, input: a.tool_input });
  // Page through stored events to find where the live stream starts; keep
  // only the latest run for the Outputs card.
  let last = 0;
  let runEvents = [];
  for (let i = 0; i < 40; i++) {
    let page;
    try { page = await api("GET", `${base}/events?after=${last}`); } catch (_) { break; }
    for (const e of page) {
      if (e.type === "run_started") runEvents = [];
      runEvents.push(e);
      last = e.seq;
    }
    if (page.length < 500) break;
  }
  outCard.load(runEvents);
  scroller.scrollTop = scroller.scrollHeight;
  if (!msgs.length && canRun) input.focus();

  // ---------- live events ----------
  const es = new EventSource(`${base}/events?after=${last}`);
  state.cleanup.push(() => es.close());
  const on = (type, fn) => es.addEventListener(type, (ev) => {
    let d = {};
    try { d = JSON.parse(ev.data); } catch (_) { return; }
    fn(d, ev);
  });
  let live = null;
  const dropLive = () => { if (live) { live.box.remove(); live = null; } };
  const refreshAfterTools = debounce(() => { changesCard.refresh(); ctxCard.refresh(); }, 800);
  on("run_started", (d) => { setStatus("running"); outCard.runStarted(d); });
  on("assistant_delta", (d) => {
    if (d.reset) { dropLive(); return; }
    stick(() => {
      if (!live) {
        const text = el("div", { class: "text" });
        live = { text, box: msgBox("assistant", text) };
        live.box.classList.add("streaming");
        transcript.append(live.box);
      }
      live.text.textContent += d.text || "";
    });
  });
  on("assistant_message", (d) => {
    stick(() => { dropLive(); renderMessage("assistant", d.content); });
    if (d.usage && (d.usage.cache_read_tokens || d.usage.cache_write_tokens)) {
      ctxCard.setUsage(d.usage);
    }
  });
  on("tool_call", (d) => outCard.toolCall(d));
  on("tool_result", (d) => { stick(() => finishTool(d.tool_use_id, d.output, d.is_error, d.tool)); outCard.toolResult(d); refreshAfterTools(); });
  on("approval_requested", (d) => { setStatus("waiting_approval"); addApproval({ id: d.approval_id, tool: d.tool, input: d.input }); });
  on("approval_resolved", (d) => { removeApproval(d.approval_id); stick(() => note(`Approval ${d.status}`)); setStatus("running"); });
  on("context_compacted", (d) => { stick(() => note(`Earlier messages were summarized to free context (${d.messages_compacted} messages)`)); ctxCard.refresh(); });
  on("verification", (d) => {
    stick(() => {
      note(`Verify ${d.passed ? "passed" : "failed"}: ${d.command}`, d.passed ? "ok" : "error");
      if (!d.passed && d.output) transcript.append(el("pre", { class: "verify-out", text: d.output }));
    });
    outCard.verification(d);
  });
  on("error", (d) => { dropLive(); stick(() => note(`Error: ${d.error}`, "error")); });
  on("run_finished", (d) => {
    setStatus(d.status);
    stick(() => note(`Run finished · ${d.status}`));
    outCard.runFinished(d);
    changesCard.refresh();
    ctxCard.refresh();
    refreshRecents();
  });
});

function safeParse(s) { try { return JSON.parse(s); } catch (_) { return s; } }

async function rawPut(path, body) {
  const res = await fetch(path, { method: "PUT", credentials: "same-origin", body,
    headers: { "X-CSRF-Token": csrfToken(), "Content-Type": "application/octet-stream", "Accept": "application/json" } });
  if (!res.ok) {
    let m = res.statusText;
    try { m = (await res.json()).error || m; } catch (_) { /* non-JSON */ }
    throw new APIError(res.status, m);
  }
  return res.json();
}

// ---------- rail cards ----------

function railCard(id, title, iconName, opts = {}) {
  const open = !((state.prefs.rail_cards || {})[id] === false);
  const body = el("div", { class: "card-body" });
  const extra = el("span", { class: "card-extra" });
  const d = el("details", { class: "rail-card", open: open || null, "data-card": id },
    el("summary", {}, icon(iconName), el("span", { class: "card-title", text: title }), extra, icon("chevron")),
    body);
  d.addEventListener("toggle", () => {
    setPref("rail_cards", { ...(state.prefs.rail_cards || {}), [id]: d.open });
    if (d.open && opts.onOpen) opts.onOpen();
  });
  return { node: d, body, extra };
}

function kv(rows) {
  return el("dl", { class: "kv" }, rows.filter((r) => r[1] !== undefined && r[1] !== null && r[1] !== "").map(([k, v]) =>
    [el("dt", { text: k }), el("dd", {}, v instanceof Node ? v : String(v))]));
}

function environmentCard(sess, canRun, getProjects, onSession) {
  const c = railCard("environment", "Environment", "cpu");
  const base = `/v1/sessions/${seg(sess.id)}`;
  async function refresh() {
    let env;
    try { env = await api("GET", base + "/environment"); } catch (e) { c.body.replaceChildren(el("p", { class: "error", text: errorText(e) })); return; }
    const sb = env.sandbox;
    c.extra.textContent = sb.mode;
    const instrSrc = env.project ? "project" : "session";
    const instr = el("textarea", { rows: 4, maxlength: 20000, disabled: !canRun, "aria-label": "Instructions",
      value: env.project ? env.project.instructions : env.session.instructions, placeholder: env.project ? "Instructions for every session in this project" : "Instructions for this session" });
    const saveInstr = async () => {
      try {
        if (env.project) await api("PATCH", `/v1/projects/${seg(env.project.id)}`, { instructions: instr.value });
        else onSession(await api("PATCH", base, { config: { system_prompt: instr.value } }));
        toast("Instructions saved");
      } catch (e) { toast(errorText(e), "error"); }
    };
    const memory = env.project ? el("textarea", { rows: 4, maxlength: 20000, disabled: !canRun, "aria-label": "Project memory", value: env.project.memory,
      placeholder: "Facts worth remembering across this project's sessions" }) : null;
    const toolsList = el("div", { class: "tool-toggles" }, env.tools.map((t) => {
      const cb = el("input", { type: "checkbox", checked: t.enabled, disabled: !canRun || t.disabled_by_project, onchange: async () => {
        const off = env.tools.filter((x) => x.disabled_by_session && x.name !== t.name).map((x) => x.name);
        if (!cb.checked) off.push(t.name);
        try { onSession(await api("PATCH", base, { config: { disabled_tools: off } })); refresh(); }
        catch (e) { cb.checked = !cb.checked; toast(errorText(e), "error"); }
      } });
      return el("label", { class: "toggle-row", title: t.description },
        el("span", { class: "switch" }, cb, el("span", {})),
        el("code", { text: t.name }),
        t.disabled_by_project ? badge("off in project") : badge(t.decision === "allow" ? "auto" : t.decision === "ask" ? "asks" : "blocked", t.decision));
    }));
    c.body.replaceChildren(
      el("div", { class: "env-where" }, icon("shield"), el("div", {}, el("strong", { text: { docker: "Docker container", kubernetes: "Kubernetes pod", firecracker: "Firecracker microVM", local: "Local (no isolation)", none: "No command execution" }[sb.mode] || sb.mode }),
        el("p", { class: "muted sm", text: sb.isolation }))),
      kv([["Folder", el("span", {}, el("code", { text: env.workspace.path }), " ", el("button", { type: "button", class: "link sm", text: "Browse", onclick: () => filesDialog(sess, canRun) }))],
        ["Image", sb.image], ["Network", sb.network], ["Limits", sb.cpus ? `${sb.cpus} CPU · ${sb.memory} · ${sb.pids_limit} procs` : ""],
        ["Runtime", sb.runtime], ["Command timeout", sb.timeout],
        ["Model", `${env.model.alias}${env.model.model ? ` (${env.model.model})` : ""}`], ["Prompt caching", env.model.prompt_cache ? "on" : "off"],
        ["Project", env.project ? el("a", { href: `#/projects/${seg(env.project.id)}`, text: env.project.name }) : "none"]]),
      el("div", { class: "rail-section" }, el("div", { class: "section-head" }, el("span", { text: `Instructions (${instrSrc})` }),
        canRun ? el("button", { type: "button", class: "btn sm", text: "Save", onclick: saveInstr }) : null), instr),
      el("div", { class: "rail-section" }, el("div", { class: "section-head" }, el("span", { text: "Memory" }),
        memory && canRun ? el("button", { type: "button", class: "btn sm", text: "Save", onclick: async () => {
          try { await api("PATCH", `/v1/projects/${seg(env.project.id)}`, { memory: memory.value }); toast("Memory saved"); } catch (e) { toast(errorText(e), "error"); }
        } }) : null),
      memory || el("p", { class: "muted sm", text: "Memory belongs to a project. Move this session into a project to keep notes that carry over to its other sessions." })),
      el("div", { class: "rail-section" }, el("div", { class: "section-head" }, el("span", { text: "Tools" })), toolsList,
        el("p", { class: "hint", text: "Turned-off tools are hidden from the agent in this session. \"asks\" means you approve each call." })));
  }
  refresh();
  return { node: c.node, refresh };
}

function contextCard(base) {
  const c = railCard("context", "Context", "layers");
  let lastUsage = null;
  async function refresh() {
    let u;
    try { u = await api("GET", base + "/context"); } catch (e) { c.body.replaceChildren(el("p", { class: "error", text: errorText(e) })); return; }
    const pct = Math.min(100, u.percent);
    c.extra.textContent = `${pct.toFixed(0)}%`;
    const bar = el("div", { class: "meter", role: "meter", "aria-valuemin": 0, "aria-valuemax": 100, "aria-valuenow": pct.toFixed(0), "aria-label": "Context used" },
      el("div", { class: `meter-fill ${pct > u.compact_at * 100 ? "warn" : ""}` }), el("div", { class: "meter-mark", title: "Older messages are summarized past this point" }));
    bar.firstChild.style.width = `${pct}%`;
    bar.lastChild.style.left = `${u.compact_at * 100}%`;
    const max = Math.max(1, ...u.categories.map((x) => x.tokens));
    const breakdown = el("details", { class: "breakdown" }, el("summary", { text: "Breakdown" }),
      el("div", { class: "cats" }, u.categories.map((x) => {
        const b = el("div", { class: "cat-bar" }, el("div", {}));
        b.firstChild.style.width = `${(x.tokens / max) * 100}%`;
        return el("div", { class: "cat" }, el("span", { class: "cat-name", text: x.name }), b, el("span", { class: "cat-num", text: fmtNum(x.tokens) }));
      })));
    c.body.replaceChildren(
      el("div", { class: "ctx-top" }, el("strong", { text: `${pct.toFixed(1)}% used` }), el("span", { class: "muted sm", text: `${fmtNum(u.tokens)} of ${fmtNum(u.window)} tokens (estimate)` })),
      bar,
      el("p", { class: "hint", text: `At ${Math.round(u.compact_at * 100)}% the oldest messages are summarized automatically.${u.compacted_before ? " This session has been summarized before." : ""}` }),
      lastUsage ? el("p", { class: "hint", text: `Last call: ${fmtNum(lastUsage.input_tokens)} input tokens, ${fmtNum(lastUsage.cache_read_tokens || 0)} read from cache.` }) : "",
      breakdown);
  }
  refresh();
  return { node: c.node, refresh, setUsage: (u) => { lastUsage = u; refresh(); } };
}

function changesCardFor(base, canRun) {
  const c = railCard("changes", "Changes", "diff");
  async function refresh() {
    let ch;
    try { ch = await api("GET", base + "/changes"); } catch (e) { c.body.replaceChildren(el("p", { class: "error", text: errorText(e) })); return; }
    if (!ch.tracking) { c.body.replaceChildren(el("p", { class: "muted sm", text: "Change tracking is off on this server." })); return; }
    if (!ch.baseline) { c.extra.textContent = ""; c.body.replaceChildren(el("p", { class: "muted sm", text: "Changes appear here once the agent starts working. Files you upload don't count as changes." })); return; }
    c.extra.replaceChildren(ch.files.length ? el("span", {}, el("span", { class: "add", text: `+${ch.added}` }), " ", el("span", { class: "del", text: `−${ch.removed}` })) : "");
    if (!ch.files.length) {
      c.body.replaceChildren(el("p", { class: "muted sm", text: `No changes since ${relTime(ch.since)}.` }));
      return;
    }
    const list = el("div", { class: "change-list" }, ch.files.map((f) => el("button", { type: "button", class: "change", title: `View diff of ${f.path}`, onclick: () => diffDialog(base, f) },
      el("span", { class: `st ${f.status}`, text: { added: "A", modified: "M", deleted: "D" }[f.status], title: f.status }),
      el("span", { class: "change-path", text: f.path }),
      f.binary ? badge("binary") : f.too_large ? badge("large") : el("span", { class: "change-num" }, el("span", { class: "add", text: `+${f.added}` }), " ", el("span", { class: "del", text: `−${f.removed}` })))));
    c.body.replaceChildren(
      el("p", { class: "muted sm", text: `${ch.files.length} file${ch.files.length === 1 ? "" : "s"} changed since ${relTime(ch.since)}${ch.partial ? " (large workspace: some files compared by size only)" : ""}` }),
      list,
      el("div", { class: "row-actions" },
        el("a", { class: "btn sm", href: `${base}/archive`, download: "" }, icon("download"), el("span", { text: "Download all" })),
        canRun ? el("button", { type: "button", class: "btn sm", title: "Start counting changes from now", onclick: async () => {
          if (!await confirmDialog("Mark as reviewed", "Clear this list and track changes from now on? Files are not changed.", "Mark reviewed")) return;
          try { await api("POST", base + "/changes/reset"); refresh(); } catch (e) { toast(errorText(e), "error"); }
        } }, icon("check"), el("span", { text: "Mark reviewed" })) : null));
  }
  refresh();
  return { node: c.node, refresh };
}

async function diffDialog(base, f) {
  let d;
  try { d = await api("GET", `${base}/changes/diff?path=${encodeURIComponent(f.path)}`); } catch (e) { toast(errorText(e), "error"); return; }
  await modal(f.path, () => {
    if (d.binary) return el("p", { class: "muted", text: "Binary file; no line diff." });
    if (d.too_large) return el("p", { class: "muted", text: "File is too large to diff here. Download it to compare." });
    const rows = el("tbody");
    for (const o of d.ops) {
      if (o.k === "@") { rows.append(el("tr", { class: "hunk" }, el("td", { colspan: 3, text: "⋯" }))); continue; }
      rows.append(el("tr", { class: o.k === "+" ? "add" : o.k === "-" ? "del" : "" },
        el("td", { class: "ln", text: o.o || "" }), el("td", { class: "ln", text: o.n || "" }),
        el("td", { class: "code" }, el("span", { class: "sign", text: o.k === " " ? " " : o.k }), el("span", { text: (o.t || "").replace(/\n$/, "") }))));
    }
    return el("div", {},
      el("p", { class: "muted sm" }, `${d.status} · `, el("span", { class: "add", text: `+${d.added}` }), " ", el("span", { class: "del", text: `−${d.removed}` }), d.truncated ? " · diff truncated" : ""),
      el("div", { class: "diff-wrap" }, el("table", { class: "diff" }, rows)),
      el("div", { class: "actions" }, d.status !== "deleted" ? el("a", { class: "btn", href: `${base}/files/content?path=${encodeURIComponent(f.path)}`, download: "" }, icon("download"), el("span", { text: "Download file" })) : null));
  }, { wide: true });
}

function outputsCard() {
  const c = railCard("outputs", "Outputs", "terminal");
  const items = new Map(); // tool_use_id -> row state
  let runInfo = null;
  const list = el("div", { class: "outputs" });
  const head = el("div", { class: "out-head" });
  c.body.append(head, list);

  function paint() {
    const running = [...items.values()].filter((x) => x.status === "running").length;
    c.extra.textContent = running ? `${running} running` : "";
    head.replaceChildren(runInfo ? el("p", { class: "muted sm", text: runInfo }) : el("p", { class: "muted sm", text: "Nothing has run yet." }));
    list.replaceChildren(...[...items.values()].slice(-40).reverse().map((x) => {
      const det = el("details", { class: `out ${x.status}` },
        el("summary", {}, el("span", { class: `tool-state ${x.status === "running" ? "running" : x.status}` }), el("code", { text: x.tool }), el("span", { class: "tool-subj", text: x.subject }),
          el("span", { class: "out-time", text: x.end ? `${((x.end - x.start) / 1000).toFixed(1)}s` : "" })),
        el("pre", { text: x.output || (x.status === "running" ? "Running…" : "(no output)") }));
      return det;
    }));
  }
  const api_ = {
    node: c.node,
    setRunning(r) { c.node.classList.toggle("active", r); },
    load(evs) {
      let started = null;
      for (const e of evs) {
        let d = {};
        try { d = typeof e.data === "string" ? JSON.parse(e.data) : e.data; } catch (_) { continue; }
        const t = new Date(e.created_at).getTime();
        if (e.type === "run_started") { items.clear(); started = t; runInfo = `Last run started ${relTime(e.created_at)}${d.unattended ? " (scheduled)" : ""}`; }
        if (e.type === "tool_call") items.set(d.tool_use_id, { tool: d.tool, subject: subject(d.tool, d.input), status: "running", start: t });
        if (e.type === "tool_result") { const x = items.get(d.tool_use_id) || { tool: d.tool, subject: "", start: t }; Object.assign(x, { status: d.is_error ? "err" : "ok", output: d.output, end: t }); items.set(d.tool_use_id, x); }
        if (e.type === "verification") items.set(`v${e.seq}`, { tool: "verify", subject: d.command, status: d.passed ? "ok" : "err", output: d.output, start: t, end: t });
        if (e.type === "run_finished") runInfo = `Last run ${d.status} ${relTime(e.created_at)}`;
      }
      if (started === null && !evs.length) runInfo = null;
      paint();
    },
    runStarted(d) { items.clear(); runInfo = `Running now${d.unattended ? " (scheduled)" : ""}`; paint(); },
    toolCall(d) { items.set(d.tool_use_id, { tool: d.tool, subject: subject(d.tool, d.input), status: "running", start: Date.now() }); paint(); },
    toolResult(d) { const x = items.get(d.tool_use_id) || { tool: d.tool, subject: "", start: Date.now() }; Object.assign(x, { status: d.is_error ? "err" : "ok", output: d.output, end: Date.now() }); items.set(d.tool_use_id, x); paint(); },
    verification(d) { items.set(`v${Date.now()}`, { tool: "verify", subject: d.command, status: d.passed ? "ok" : "err", output: d.output, start: Date.now(), end: Date.now() }); paint(); },
    runFinished(d) {
      for (const x of items.values()) if (x.status === "running") { x.status = "err"; x.output = x.output || "Interrupted"; }
      runInfo = `Last run ${d.status} just now`;
      paint();
    },
  };
  paint();
  return api_;
}

// ---------- workspace files dialog ----------

export async function filesDialog(sess, canRun) {
  const base = `/v1/sessions/${seg(sess.id)}`;
  let dir = ".";
  const crumbs = el("div", { class: "crumbs" });
  const rows = el("tbody");
  const q = (p) => `?path=${encodeURIComponent(p)}`;
  const join = (a, b) => (a === "." ? b : `${a}/${b}`);
  const picker = el("input", { type: "file", multiple: true, hidden: true, onchange: () => upload() });
  async function load() {
    crumbs.replaceChildren(el("button", { type: "button", class: "link", text: "/workspace", onclick: () => { dir = "."; load(); } }));
    if (dir !== ".") dir.split("/").forEach((p, i, all) => {
      const target = all.slice(0, i + 1).join("/");
      crumbs.append(" / ", el("button", { type: "button", class: "link", text: p, onclick: () => { dir = target; load(); } }));
    });
    let data;
    try { data = await api("GET", `${base}/files${q(dir)}`); } catch (e) { rows.replaceChildren(el("tr", {}, el("td", { colspan: 4, class: "error", text: errorText(e) }))); return; }
    if (!data.entries.length) { rows.replaceChildren(el("tr", {}, el("td", { colspan: 4, class: "muted", text: "Empty folder" }))); return; }
    rows.replaceChildren(...data.entries.map((f) => {
      const name = f.type === "dir" ? el("button", { type: "button", class: "link", onclick: () => { dir = f.path; load(); } }, icon("folder"), el("span", { text: `${f.name}/` }))
        : f.type === "file" ? el("a", { href: `${base}/files/content${q(f.path)}`, download: f.name }, icon("file"), el("span", { text: f.name }))
          : el("span", { class: "muted", text: `${f.name} (not a regular file)` });
      return el("tr", {}, el("td", {}, name), el("td", { text: f.type === "file" ? fmtSize(f.size) : "" }), el("td", { text: relTime(f.modified) }),
        el("td", { class: "right" }, f.type === "file" ? el("button", { type: "button", class: "btn sm ghost", title: "Save a copy to Your library", onclick: async () => {
          try { await api("POST", "/v1/library/files/from-session", { session_id: sess.id, path: f.path }); toast(`Saved ${f.name} to your library`); } catch (e) { toast(errorText(e), "error"); }
        } }, icon("save"), el("span", { text: "Save" })) : null));
    }));
  }
  async function upload() {
    const files = [...picker.files];
    picker.value = "";
    for (const f of files) {
      try { await rawPut(`${base}/files/content${q(join(dir, f.name))}`, f); toast(`Uploaded ${f.name}`); }
      catch (e) { toast(`${f.name}: ${errorText(e)}`, "error"); }
    }
    load();
  }
  load();
  await modal("Workspace files", () => el("div", {},
    el("div", { class: "toolbar" }, crumbs, el("div", { class: "grow" }),
      canRun ? el("button", { type: "button", class: "btn sm", onclick: () => picker.click() }, icon("upload"), el("span", { text: "Upload" })) : null, picker,
      el("a", { class: "btn sm", href: `${base}/archive`, download: "" }, icon("download"), el("span", { text: "Download all" }))),
    el("div", { class: "table-wrap" }, el("table", { class: "table" }, el("thead", {}, el("tr", {}, ["Name", "Size", "Modified", ""].map((h) => el("th", { text: h })))), rows))), { wide: true });
}

