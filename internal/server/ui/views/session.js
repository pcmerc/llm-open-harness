// Session view: transcript, composer, and the two right-hand panels: the
// Activity panel (Environment, Context, Changes, Outputs) and the Side panel
// (the agent's plan). Only one panel shows at a time.
"use strict";

import { el, fill, icon, api, seg, sendChecked, maskedNotice, DECLINED, effortName, relTime, fmtSize, fmtNum, pretty, richText, toast, errorText, modal, confirmDialog,
  menu, badge, form, field, debounce, csrfToken, APIError, extLink } from "../lib.js";
import { state, route, setMain, go, leftToggle, togglePanel, setPref, refreshRecents, helpLink, budgetNotice } from "../shell.js";
import { pickPrompt } from "./new.js";
import { contextButton } from "../context.js";
import { micButton, insertInto, speakButton, voiceOn, stopSpeaking } from "../voice.js";

// summary of a tool call for display ("go test ./...", "src/main.go").
function subject(name, input) {
  let v = input;
  if (typeof v === "string") { try { v = JSON.parse(v); } catch (_) { return ""; } }
  if (!v || typeof v !== "object") return "";
  if (name === SUBAGENT_TOOL) return `${v.agent || "subagent"}: ${String(v.description || "").slice(0, 120)}`;
  return String(v.command || v.path || v.url || v.pattern || v.query || "").split("\n")[0].slice(0, 120);
}

const PLAN_TOOL = "update_plan";
const SUBAGENT_TOOL = "run_subagent";

// Tool kinds for grouped summaries ("Read 2 files, ran 3 commands").
const KINDS = {
  bash: ["ran", "command", "commands"],
  read_file: ["read", "file", "files"],
  write_file: ["wrote", "file", "files"],
  edit_file: ["edited", "file", "files"],
  list_dir: ["listed", "folder", "folders"],
  search_files: ["searched", "time", "times"],
  http_fetch: ["fetched", "page", "pages"],
  run_subagent: ["ran", "subagent", "subagents"],
};
function groupLabel(calls) {
  const order = [];
  const count = new Map();
  for (const c of calls) {
    const k = KINDS[c.name] ? c.name : "other";
    if (!count.has(k)) order.push(k);
    count.set(k, (count.get(k) || 0) + 1);
  }
  if (calls.length === 1) {
    const c = calls[0];
    const k = KINDS[c.name];
    const verb = k ? k[0] : `used ${c.name}`;
    return cap(c.subject ? `${verb} ${c.subject}` : k ? `${verb} a ${k[1]}` : verb);
  }
  return cap(order.map((k) => {
    const n = count.get(k);
    if (k === "other") return `used ${n} other tool${n === 1 ? "" : "s"}`;
    const [verb, one, many] = KINDS[k];
    return `${verb} ${n} ${n === 1 ? one : many}`;
  }).join(", "));
}
const cap = (s) => s.charAt(0).toUpperCase() + s.slice(1);

// What the agent is doing, for the live status line.
function activityFor(name, input) {
  const s = subject(name, input);
  switch (name) {
    case "bash": return `Running ${s || "a command"}`;
    case "read_file": return `Reading ${s}`;
    case "write_file": return `Writing ${s}`;
    case "edit_file": return `Editing ${s}`;
    case "list_dir": case "search_files": return "Searching the workspace";
    case "http_fetch": return `Fetching ${s}`;
    case PLAN_TOOL: return "Updating the plan";
    case SUBAGENT_TOOL: return `Subagent ${s}`;
    default: return `Using ${name}`;
  }
}

function elapsed(ms) {
  const t = Math.max(0, Math.floor(ms / 1000));
  const h = Math.floor(t / 3600), m = Math.floor((t % 3600) / 60), sec = t % 60;
  return h ? `${h}h ${m}m` : m ? `${m}m ${sec}s` : `${sec}s`;
}

// renderPlan draws plan steps. collapse folds completed steps before the
// current one into "N earlier steps".
function renderPlan(steps, collapse) {
  const row = (s) => el("li", { class: `plan-step ${s.status}` },
    el("span", { class: "plan-mark", "aria-hidden": "true" }, s.status === "completed" ? icon("check") : null),
    el("span", { class: "plan-title", text: s.title }),
    el("span", { class: "sr-only", text: ` (${s.status.replace("_", " ")})` }));
  let firstOpen = steps.findIndex((s) => s.status !== "completed");
  if (firstOpen < 0) firstOpen = steps.length;
  const fold = collapse ? Math.max(0, firstOpen - 1) : 0;
  const list = el("ol", { class: "plan-list" });
  if (fold > 1) {
    const earlier = el("li", { class: "plan-earlier" });
    const btn = el("button", { type: "button", class: "link sm", text: `${fold} earlier step${fold === 1 ? "" : "s"}`, onclick: () => {
      earlier.replaceWith(...steps.slice(0, fold).map(row));
    } });
    earlier.append(btn);
    list.append(earlier, ...steps.slice(fold).map(row));
  } else {
    list.append(...steps.map(row));
  }
  return list;
}

route(/^#\/s\/([^/]+)$/, async ([id]) => {
  const base = `/v1/sessions/${seg(id)}`;
  let sess = await api("GET", base);
  let models = null; // loaded when needed (the model menu, voice)
  const sessLocal = () => !!(models && (models.find((x) => x.alias === sess.model) || {}).local);
  let projects = [];
  try { projects = await api("GET", "/v1/projects"); } catch (_) { /* viewers */ }
  const role = state.me.user.role;
  const access = sess.access || (sess.user_id === state.me.user.id ? "owner" : "admin");
  const shared = access === "shared";
  const canRun = !shared && role !== "viewer" && (access === "owner" || role === "admin");
  const canShare = !shared && (access === "owner" ? role !== "viewer" : role === "admin");
  const app = document.getElementById("app");
  const timers = []; // cleared when the page is left (registered after setMain)

  // ---------- header ----------
  const titleEl = el("h1", { class: "session-title", text: sess.title || "Untitled session" });
  const crumb = el("div", { class: "crumb" });
  const statusEl = el("span", { class: "badge" });
  const stopBtn = el("button", { type: "button", class: "btn sm danger-ghost", hidden: true, onclick: async () => {
    try { await api("POST", `${base}/cancel`); toast("Cancelling…"); } catch (e) { toast(errorText(e), "error"); }
  } }, icon("stop"), el("span", { text: "Stop" }));
  const moreBtn = el("button", { type: "button", class: "icon-btn", title: "More", "aria-label": "Session menu", "aria-haspopup": "menu" }, icon("more"));
  const panelBtn = (name, iconName, label, keys) => el("button", { type: "button", class: "icon-btn panel-toggle", "data-panel": name,
    title: `${label} (${keys})`, "aria-label": label, "aria-pressed": String(app.dataset.panel === name), onclick: () => togglePanel(name) }, icon(iconName));
  const shareBtn = canShare ? el("button", { type: "button", class: "btn sm", title: "Share read-only with other users", onclick: () => shareDialog(base) }, icon("share"), el("span", { text: "Share" })) : null;
  const sharedBadge = shared ? el("span", { class: "badge info", title: "Someone shared this session with you. You can read it but not change it." }, "Shared with you · read-only") : null;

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
    try { sess = { ...sess, ...(await api("PATCH", base, { project_id: pid })) }; renderCrumb(); renderChips(); envCard.refresh(); refreshCtx(); toast("Moved"); } catch (e) { toast(errorText(e), "error"); }
  };
  moreBtn.addEventListener("click", (ev) => {
    ev.stopPropagation();
    const items = [];
    if (canRun) items.push({ label: "Rename", icon: "edit", onclick: rename }, { label: "Move to project", icon: "folder", onclick: move });
    if (canShare) items.push({ label: "Share", icon: "share", onclick: () => shareDialog(base) });
    if (!shared) {
      items.push({ label: "Workspace files", icon: "file", onclick: () => filesDialog(sess, canRun) },
        { label: "Download workspace (.tar.gz)", icon: "download", onclick: () => { location.href = `${base}/archive`; } });
    }
    items.push("-", { heading: "View options" },
      { label: app.dataset.panel === "activity" ? "Hide activity panel" : "Show activity panel", icon: "activity", onclick: () => togglePanel("activity") },
      { label: app.dataset.panel === "side" ? "Hide side panel" : "Show side panel", icon: "panel", onclick: () => togglePanel("side") });
    if (shared) items.push("-", { label: "Leave shared session", icon: "logout", danger: true, onclick: async () => {
      try { await api("DELETE", `${base}/shares/${seg(state.me.user.id)}`); refreshRecents(); go("#/new"); } catch (e) { toast(errorText(e), "error"); }
    } });
    if (canRun) items.push("-", { label: "Delete session", icon: "trash", danger: true, onclick: async () => {
      if (!await confirmDialog("Delete session", "Delete this session, its history and its workspace record? This can't be undone.", "Delete", true)) return;
      try { await api("DELETE", base); refreshRecents(); go("#/sessions"); } catch (e) { toast(errorText(e), "error"); }
    } });
    menu(moreBtn, items);
  });

  // ---------- transcript ----------
  const transcript = el("div", { class: "transcript", "aria-live": "polite" });
  const planDock = el("div", { class: "plan-dock", hidden: true });
  const statusLine = el("div", { class: "status-line", hidden: true, role: "status" });
  const approvals = el("div", { class: "approvals" });
  const toolChips = new Map(); // tool_use_id -> {box, out, st, group}
  const planCalls = new Set(); // update_plan tool_use ids: shown as the plan, not as chips
  const scroller = el("div", { class: "scroller" }, transcript, planDock, approvals, statusLine);
  const atBottom = () => scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight < 80;
  const stick = (fn) => { const b = atBottom(); fn(); if (b) scroller.scrollTop = scroller.scrollHeight; };

  // Consecutive tool calls share one collapsible group ("Ran 3 commands").
  let group = null;
  function currentGroup() {
    if (group && transcript.lastElementChild === group.node) return group;
    const label = el("span", { class: "group-label" });
    const marks = el("span", { class: "group-marks" });
    const body = el("div", { class: "group-body" });
    const node = el("details", { class: "tool-group" }, el("summary", {}, icon("terminal"), label, marks, icon("chevron")), body);
    group = { node, label, marks, body, calls: [] };
    transcript.append(node);
    return group;
  }
  function paintGroup(g) {
    g.label.textContent = groupLabel(g.calls);
    const running = g.calls.filter((c) => c.chip.st.classList.contains("running")).length;
    const failed = g.calls.filter((c) => c.chip.st.classList.contains("err")).length;
    fill(g.marks, running ? el("span", { class: "tool-state running", title: "Running" }) : null,
      failed ? el("span", { class: "group-err", text: `${failed} failed` }) : null);
  }
  function toolChip(id, name, input) {
    const out = el("pre", { class: "tool-out", hidden: true });
    const st = el("span", { class: "tool-state running", title: "Running" });
    const parsed = typeof input === "string" ? safeParse(input) : input;
    // A subagent's own tool calls are listed inside its call.
    const sub = name === SUBAGENT_TOOL ? el("div", { class: "sub-steps" }) : null;
    const subInfo = name === SUBAGENT_TOOL ? el("span", { class: "muted sm sub-info" }) : null;
    const inputView = name === SUBAGENT_TOOL && parsed && parsed.task
      ? el("div", {}, el("div", { class: "label sm", text: "Task" }), el("pre", { text: String(parsed.task) }))
      : el("div", {}, el("div", { class: "label sm", text: "Input" }), el("pre", { text: pretty(parsed) }));
    const box = el("details", { class: `tool${sub ? " subagent" : ""}` },
      el("summary", {}, st, el("code", { class: "tool-name", text: sub ? "subagent" : name }), el("span", { class: "tool-subj", text: subject(name, input) }), subInfo),
      el("div", { class: "tool-body" }, inputView, sub ? el("div", { class: "label sm", text: "Steps" }) : null, sub, out));
    const g = currentGroup();
    const chip = { box, out, st, group: g, sub, subInfo, steps: new Map() };
    g.calls.push({ name, subject: subject(name, input), chip });
    g.body.append(box);
    paintGroup(g);
    if (id) toolChips.set(id, chip);
    return chip;
  }
  // Subagent progress, from live or stored events (agent_id is the
  // run_subagent call).
  function subEvent(type, d) {
    const c = toolChips.get(d.agent_id);
    if (!c || !c.sub) return;
    if (type === "subagent_started") {
      c.subInfo.textContent = ` · ${d.model}${d.read_only ? " · read-only" : ""}`;
      return;
    }
    if (type === "subagent_finished") {
      c.subInfo.textContent += ` · ${d.status} · ${d.steps} step${d.steps === 1 ? "" : "s"} · ${fmtNum((d.input_tokens || 0) + (d.output_tokens || 0))} tokens`;
      if (!c.sub.childElementCount) c.sub.append(el("p", { class: "muted sm", text: "No tool calls." }));
      return;
    }
    let step = c.steps.get(d.tool_use_id);
    if (!step) {
      const st = el("span", { class: "tool-state running", title: "Running" });
      const out = el("pre", { class: "tool-out", hidden: true });
      const row = el("details", { class: "sub-step" }, el("summary", {}, st, el("code", { class: "tool-name", text: d.tool }), el("span", { class: "tool-subj", text: subject(d.tool, d.input) })),
        el("div", { class: "tool-body" }, el("pre", { text: pretty(typeof d.input === "string" ? safeParse(d.input) : d.input || {}) }), out));
      step = { st, out };
      c.steps.set(d.tool_use_id, step);
      c.sub.append(row);
    }
    if (type === "tool_result") {
      step.st.className = `tool-state ${d.is_error ? "err" : "ok"}`;
      step.st.title = d.is_error ? "Failed" : "Done";
      step.out.hidden = false;
      step.out.textContent = d.output || "(no output)";
    }
  }
  function finishTool(id, output, isError, name) {
    if (planCalls.has(id)) return;
    let c = toolChips.get(id);
    if (!c) c = toolChip(id, name || "tool", {});
    c.st.className = `tool-state ${isError ? "err" : "ok"}`;
    c.st.title = isError ? "Failed" : "Done";
    c.out.hidden = false;
    c.out.textContent = output || "(no output)";
    c.out.before(el("div", { class: "label sm", text: isError ? "Error" : "Output" }));
    paintGroup(c.group);
  }
  function msgBox(role, ...body) {
    const who = { user: "You", assistant: "Agent" }[role] || role;
    return el("div", { class: `msg ${role}` }, el("div", { class: "who" }, role === "assistant" ? el("span", { class: "logo xs" }, icon("sparkle")) : null, el("span", { text: who })), ...body);
  }
  // Chips for files attached to a message (workspace paths).
  function attChips(paths) {
    if (!paths || !paths.length) return null;
    return el("div", { class: "att-row msg-atts" }, paths.map((p) => el("span", { class: "att-chip", title: `${p} (in the workspace)` },
      icon(/\.(png|jpe?g|gif|webp)$/i.test(p) ? "layers" : "file"), el("span", { class: "att-name", text: p }))));
  }
  const attachedRe = /^<attached_(?:document|picture|file) path="((?:[^"\\]|\\.)*)"/;
  function renderMessage(role, blocks) {
    blocks = blocks || [];
    if (role === "user") {
      // Attached files show as chips, not as the text given to the model.
      const paths = [];
      blocks = blocks.filter((b) => {
        if (b.type === "media") { paths.push(b.media_name); return false; }
        const m = b.type === "text" && attachedRe.exec(b.text || "");
        if (m) { try { paths.push(JSON.parse(`"${m[1]}"`)); } catch (_) { paths.push(m[1]); } return false; }
        return true;
      });
      if (paths.length && !blocks.some((b) => b.type === "text" && b.text)) {
        transcript.append(msgBox("user", attChips(paths)));
        return;
      }
      if (paths.length) {
        const texts = blocks.filter((b) => b.type === "text" && b.text);
        transcript.append(msgBox("user", ...texts.map((b) => el("div", { class: "text", text: b.text })), attChips(paths)));
        return;
      }
    }
    if (role === "user" && blocks.length && blocks.every((b) => b.type === "tool_result")) {
      for (const b of blocks) finishTool(b.tool_use_id, b.tool_output, b.is_error);
      return;
    }
    const texts = blocks.filter((b) => b.type === "text" && b.text);
    // Reasoning a local model showed before answering: plain text, folded.
    const thoughts = role === "assistant" ? blocks.filter((b) => b.type === "thought" && b.text) : [];
    if (texts.length || thoughts.length) {
      const said = texts.map((b) => b.text).join("\n\n");
      const reader = role === "assistant" && said ? speakButton(() => said, { model: () => sess.model, local: sessLocal }) : null;
      transcript.append(msgBox(role, ...thoughts.map((b) => thoughtBox(b.text, false)),
        ...texts.map((b) => role === "assistant" ? richText(b.text) : el("div", { class: "text", text: b.text })),
        reader ? el("div", { class: "msg-actions" }, reader) : null));
    }
    for (const b of blocks.filter((x) => x.type === "tool_use")) {
      if (b.tool_name === PLAN_TOOL) { planCalls.add(b.tool_use_id); continue; }
      toolChip(b.tool_use_id, b.tool_name, b.tool_input);
    }
  }
  const note = (text, cls) => transcript.append(el("div", { class: `event ${cls || ""}`, text }));
  function thoughtBox(text, open) {
    const body = el("div", { class: "thought-text", text });
    const box = el("details", { class: "thought", open }, el("summary", {}, icon("sparkle"), el("span", { text: open ? "Thinking…" : "Reasoning" })), body);
    box.body = body;
    return box;
  }

  // ---------- plan ----------
  let plan = [];
  const sideBody = el("div", { class: "side-body" });
  function paintPlan() {
    const done = plan.filter((s) => s.status === "completed").length;
    planDock.hidden = !plan.length;
    if (plan.length) {
      const fill = el("div", { class: "meter-fill" });
      fill.style.width = `${(done / plan.length) * 100}%`;
      planDock.replaceChildren(el("div", { class: "plan-card" },
        el("div", { class: "plan-head" }, icon("plan"), el("strong", { text: "Plan" }), el("span", { class: "muted sm", text: `${done} of ${plan.length} done` }),
          el("button", { type: "button", class: "link sm", text: "Open in side panel", onclick: () => { if (app.dataset.panel !== "side") togglePanel("side"); } })),
        renderPlan(plan, true)));
      sideBody.replaceChildren(
        el("div", { class: "plan-progress" }, el("strong", { text: `${done} of ${plan.length} steps done` }),
          el("div", { class: "meter", role: "meter", "aria-valuemin": 0, "aria-valuemax": plan.length, "aria-valuenow": done, "aria-label": "Plan progress" }, fill)),
        renderPlan(plan, false));
    } else {
      sideBody.replaceChildren(el("div", { class: "side-empty" }, icon("plan"),
        el("p", { text: "No plan yet." }),
        el("p", { class: "muted sm", text: "For multi-step tasks the agent publishes its plan here and ticks steps off as it works." })));
    }
  }
  const loadPlan = async () => { try { plan = (await api("GET", `${base}/plan`)).steps || []; } catch (_) { plan = []; } paintPlan(); };

  // ---------- live status ----------
  let runStart = null;
  let activity = "";
  function paintStatus() {
    const on = sess.status === "running" || sess.status === "waiting_approval" || sess.status === "cancelling";
    statusLine.hidden = !on;
    if (!on) return;
    fill(statusLine, el("span", { class: "spinner", "aria-hidden": "true" }),
      el("span", { class: "status-text", text: sess.status === "waiting_approval" ? "Waiting for approval" : sess.status === "cancelling" ? "Stopping" : activity || "Thinking" }),
      runStart ? el("span", { class: "status-time", text: elapsed(Date.now() - runStart) }) : null);
  }
  timers.push(setInterval(() => { if (!statusLine.hidden) paintStatus(); }, 1000));
  const setActivity = (a) => { activity = a; paintStatus(); };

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
      el("div", { class: "approval-head" }, icon("shield"), el("strong", { text: `Approve ${a.tool}${a.agent ? " (subagent)" : ""}?` }), el("span", { class: "muted sm", text: subject(a.tool, a.input) })),
      el("pre", { text: pretty(a.input) }),
      canRun ? el("div", { class: "approval-actions" }, reason,
        el("button", { type: "button", class: "btn danger-ghost", text: "Deny", onclick: () => decide("deny") }),
        el("button", { type: "button", class: "btn primary", text: "Approve", onclick: () => decide("approve") })) : el("p", { class: "muted", text: "Waiting for the session owner." }));
    cards.set(a.id, card);
    stick(() => approvals.append(card));
  }
  function removeApproval(aid) { const c = cards.get(aid); if (c) { c.remove(); cards.delete(aid); } }

  // ---------- queue ----------
  const queueBox = el("div", { class: "queue", hidden: true });
  let queue = [];
  const busy = () => sess.status === "running" || sess.status === "waiting_approval" || sess.status === "cancelling";
  function paintQueue() {
    queueBox.hidden = !queue.length;
    if (!queue.length) return;
    const paused = !busy();
    fill(queueBox, 
      el("div", { class: "queue-head" }, icon("queue"),
        el("span", { text: paused ? `Queue paused · ${queue.length} waiting` : `Queued · runs after this turn` }),
        paused && canRun ? el("button", { type: "button", class: "btn sm", onclick: async () => {
          try { await api("POST", `${base}/queue/next`); } catch (e) { toast(errorText(e), "error"); }
        } }, icon("play"), el("span", { text: "Run next" })) : null),
      el("ol", { class: "queue-list" }, queue.map((q) => el("li", { class: "queue-item" },
        el("span", { class: "queue-text", text: q.text, title: q.text }),
        canRun ? el("button", { type: "button", class: "icon-btn sm", title: "Remove from queue", "aria-label": "Remove from queue", onclick: async () => {
          try { await api("DELETE", `${base}/queue/${seg(q.id)}`); loadQueue(); } catch (e) { toast(errorText(e), "error"); }
        } }, icon("x")) : null))));
  }
  const loadQueue = async () => { try { queue = await api("GET", `${base}/queue`); } catch (_) { queue = []; } paintQueue(); };

  // ---------- composer ----------
  const input = el("textarea", { class: "composer-input", rows: 1, maxlength: 200000, disabled: !canRun, "aria-label": "Message" });
  const autosize = () => { input.style.height = "auto"; input.style.height = `${Math.min(input.scrollHeight, 260)}px`; };
  input.addEventListener("input", autosize);
  const sendBtn = el("button", { type: "submit", class: "btn primary icon-only", title: "Send", "aria-label": "Send", disabled: !canRun }, icon("up"));
  // Files from the paper clip are saved in the workspace and attached to the
  // next message: the agent also gets a document's text, or the picture.
  const attached = []; // {path, node}
  const attRow = el("div", { class: "att-row" });
  const detach = (x) => { attached.splice(attached.indexOf(x), 1); x.node.remove(); };
  const attach = el("input", { type: "file", multiple: true, hidden: true, onchange: async () => {
    const files = [...attach.files];
    attach.value = "";
    for (const f of files) {
      const path = f.name.replace(/[\\/]/g, "_");
      try {
        await rawPut(`${base}/files/content?path=${encodeURIComponent(path)}`, f);
        if (attached.some((x) => x.path === path)) continue;
        const x = { path };
        x.node = el("div", { class: "att-chip", title: `${path} is saved in the workspace and attached to your next message` },
          icon(/\.(png|jpe?g|gif|webp)$/i.test(path) ? "layers" : "file"), el("span", { class: "att-name", text: path }),
          el("span", { class: "muted sm", text: fmtSize(f.size) }),
          el("button", { type: "button", class: "icon-btn sm", title: "Don't attach (the file stays in the workspace)", "aria-label": `Don't attach ${path}`, onclick: () => detach(x) }, icon("x")));
        attached.push(x);
        attRow.append(x.node);
      } catch (e) { toast(`${f.name}: ${errorText(e)}`, "error"); }
    }
    changesCard.refresh();
  } });
  // Web search is off by default in each session: queries leave the server
  // even when the sandbox has no network.
  let search = false;
  const searchBtn = el("button", { type: "button", class: "chip-toggle", "aria-pressed": "false", hidden: true, onclick: () => {
    search = !search;
    searchBtn.setAttribute("aria-pressed", String(search));
  } }, icon("globe"), el("span", { text: "Search" }));
  api("GET", `${base}/environment`).then((env) => {
    if (!env.web_search || !canRun) return;
    searchBtn.hidden = false;
    searchBtn.title = `Let the agent search the web with ${env.web_search} for this message. Only its search queries are sent to the search service, never your files.`;
  }).catch(() => {});
  // Voice input: the words land in the box to be checked before sending.
  const mic = micButton({ model: () => sess.model, local: sessLocal, insert: (t) => insertInto(input, t), disabled: () => !canRun });
  if (voiceOn()) loadModels().then(() => mic.refresh()).catch(() => {});
  let localEcho = null; // text this tab sent and already shows
  let forceQueue = false;
  const budget = budgetNotice();
  const composer = form({ class: "composer" }, async () => {
    const text = input.value;
    const paths = attached.map((x) => x.path);
    if (!text.trim() && !paths.length) return;
    const queueIt = forceQueue || busy();
    forceQueue = false;
    if (queueIt) {
      if (paths.length) { toast("Files can't be attached to a queued message; send it when the run ends", "error"); return; }
      const r = await sendChecked((x) => api("POST", `${base}/queue`, { text, web_search: search, ...x }));
      if (r === DECLINED) return;
      maskedNotice(r.guard && r.guard.masked);
      input.value = "";
      autosize();
      if (!r.started) toast("Queued");
      loadQueue();
      return;
    }
    const mineBox = msgBox("user", text.trim() ? el("div", { class: "text", text }) : null, attChips(paths));
    stick(() => transcript.append(mineBox));
    localEcho = text;
    // Mark running before the request: a fast run can finish (and its
    // run_finished arrive on the stream) before the POST returns.
    const prev = sess.status;
    setStatus("running");
    const undo = () => { mineBox.remove(); localEcho = null; setStatus(prev); };
    let r;
    try { r = await sendChecked((x) => api("POST", `${base}/messages`, { text, attachments: paths, web_search: search, ...x })); }
    catch (e) { undo(); throw e; }
    if (r === DECLINED) { undo(); return; }
    maskedNotice(r && r.guard && r.guard.masked);
    input.value = "";
    autosize();
    attached.splice(0);
    attRow.replaceChildren();
  }, budget.node, queueBox, el("div", { class: "composer-box" }, attRow, input,
    el("div", { class: "composer-bar" },
      el("div", { class: "composer-tools" },
        el("button", { type: "button", class: "icon-btn", title: "Attach files: they are saved in the workspace, and the agent also gets a document's text or the picture", "aria-label": "Attach files", disabled: !canRun, onclick: () => attach.click() }, icon("clip")),
        mic.node,
        el("button", { type: "button", class: "icon-btn", title: "Insert a saved prompt", "aria-label": "Insert a saved prompt", disabled: !canRun, onclick: async () => {
          const t = await pickPrompt().catch((e) => toast(errorText(e), "error"));
          if (t) { input.value = input.value ? `${input.value}\n\n${t}` : t; autosize(); input.focus(); }
        } }, icon("book")), attach, searchBtn),
      el("div", { class: "composer-tools" }, el("span", { class: "composer-hint" }), stopBtn, sendBtn))));
  input.addEventListener("keydown", (e) => {
    if (e.key !== "Enter" || e.shiftKey || e.isComposing) return;
    e.preventDefault();
    forceQueue = e.ctrlKey || e.metaKey;
    composer.requestSubmit();
  });

  // Chips under the composer: model, workspace folder, sandbox, project.
  const chips = el("div", { class: "composer-chips" });
  let sandboxMode = "";
  let ctxBtn = null; // the context popover's button, next to the model chip
  function refreshCtx() { ctxCard.refresh(); if (ctxBtn) ctxBtn.refresh(); }
  async function loadModels() {
    if (!models) models = await api("GET", "/v1/models");
    return models;
  }
  async function chooseModel(anchor) {
    try { await loadModels(); } catch (e) { toast(errorText(e), "error"); return; }
    menu(anchor, [{ heading: "Model for the next turn" }, ...models.map((m) => ({
      label: `${m.alias}${m.alias === sess.model ? " ✓" : ""}`, icon: "sparkle", onclick: async () => {
        if (m.alias === sess.model) return;
        try { sess = { ...sess, ...(await api("PATCH", base, { model: m.alias })) }; renderChips(); envCard.refresh(); refreshCtx(); mic.refresh(); toast(`Model: ${m.alias}`); }
        catch (e) { toast(errorText(e), "error"); }
      },
    }))]);
  }
  function renderChips() {
    const p = projects.find((x) => x.id === sess.project_id);
    const modelChip = el("button", { type: "button", class: "chip", title: canRun ? "Change the model (between turns)" : "Model", disabled: !canRun || busy() },
      icon("sparkle"), el("span", { text: sess.model }), canRun ? icon("down") : null);
    modelChip.addEventListener("click", (ev) => { ev.stopPropagation(); chooseModel(modelChip); });
    fill(chips, 
      shared ? el("span", { class: "chip static" }, icon("folder"), el("span", { text: "/workspace" }))
        : el("button", { type: "button", class: "chip", title: "Browse workspace files", onclick: () => filesDialog(sess, canRun) }, icon("folder"), el("span", { text: "/workspace" })),
      el("button", { type: "button", class: "chip", title: "Where commands run (opens the activity panel)", onclick: () => { if (app.dataset.panel !== "activity") togglePanel("activity"); } },
        icon("cpu"), el("span", { text: sandboxMode || "sandbox" })),
      p ? el("a", { class: "chip", href: `#/projects/${seg(p.id)}`, title: "Project" }, icon("book"), el("span", { text: p.name }))
        : canRun ? el("button", { type: "button", class: "chip ghost", title: "Move into a project", onclick: move }, icon("book"), el("span", { text: "No project" })) : null,
      el("span", { class: "grow" }),
      ctxBtn && ctxBtn.node,
      effortChip(),
      modelChip);
  }

  // Effort chip: shown when the session's model offers effort levels. A
  // change applies from the next turn, so it stays enabled during a run.
  function effortChip() {
    const picked = (sess.config && sess.config.effort) || "";
    if (!canRun) {
      return picked ? el("span", { class: "chip static", title: "Reasoning effort" }, icon("gauge"), el("span", { text: effortName(picked) })) : null;
    }
    const m = models && models.find((x) => x.alias === sess.model);
    if (!m || !m.efforts || !m.efforts.length) return null;
    const def = `Default${m.default_effort ? ` (${effortName(m.default_effort)})` : ""}`;
    const chip = el("button", { type: "button", class: "chip", "aria-haspopup": "menu",
      title: "Reasoning effort: how hard the model thinks before acting. Applies from the next turn." },
      icon("gauge"), el("span", { text: picked ? effortName(picked) : def }), icon("down"));
    const pick = async (e) => {
      if (e === picked) return;
      try {
        sess = { ...sess, ...(await api("PATCH", base, { config: { effort: e } })) };
        renderChips();
        toast(`Effort: ${e ? effortName(e) : def}${busy() ? " (from the next turn)" : ""}`);
      } catch (err) { toast(errorText(err), "error"); }
    };
    chip.addEventListener("click", (ev) => {
      ev.stopPropagation();
      menu(chip, [{ heading: "Effort" },
        { label: `${def}${picked ? "" : " ✓"}`, icon: "gauge", onclick: () => pick("") },
        ...m.efforts.map((e) => ({ label: `${effortName(e)}${e === picked ? " ✓" : ""}`, icon: "gauge", onclick: () => pick(e) }))]);
    });
    return chip;
  }

  function setStatus(s) {
    sess.status = s;
    statusEl.textContent = s.replace("_", " ");
    statusEl.className = `badge ${s}`;
    stopBtn.hidden = !(canRun && (s === "running" || s === "waiting_approval"));
    outCard.setRunning(s === "running" || s === "waiting_approval");
    const running = busy();
    input.placeholder = !canRun ? (shared ? "Read-only: shared with you" : "Read-only") : running
      ? "Queue a follow-up… (Enter to queue)" : "Message the agent… (Enter to send, Shift+Enter for a new line)";
    composer.querySelector(".composer-hint").textContent = canRun ? (running ? "↵ to queue" : "Ctrl/⌘↵ to queue") : "";
    sendBtn.replaceChildren(icon(running ? "queue" : "up"));
    sendBtn.title = running ? "Queue" : "Send";
    sendBtn.setAttribute("aria-label", sendBtn.title);
    if (!running) { runStart = null; activity = ""; }
    paintStatus();
    paintQueue();
    renderChips();
  }

  // The effort chip needs the model's levels; fetch them once in the background.
  if (canRun) loadModels().then(renderChips, () => {});

  // ---------- panels ----------
  const envCard = environmentCard(sess, canRun, shared, (s) => { sess = { ...sess, ...s }; renderCrumb(); }, (mode) => { sandboxMode = mode; renderChips(); });
  const ctxCard = contextCard(base);
  // Owners and admins may change the compaction point and compact now.
  ctxBtn = contextButton({
    load: () => api("GET", base + "/context"),
    setCompactAt: canRun ? async (v) => { sess = { ...sess, ...(await api("PATCH", base, { config: { compact_at: v } })) }; ctxCard.refresh(); } : null,
    compact: canRun ? () => api("POST", base + "/compact") : null,
    busy: () => busy(),
    onCompacted: () => ctxCard.refresh(),
  });
  renderChips();
  const changesCard = changesCardFor(base, canRun, shared);
  const outCard = outputsCard();
  const repoCard = repoCardFor(base, sess.repo);
  const panelHead = (title, help, name) => el("div", { class: "panel-head" }, el("span", { class: "panel-title", text: title }), help,
    el("button", { type: "button", class: "icon-btn", title: `Hide ${title.toLowerCase()}`, "aria-label": `Hide ${title.toLowerCase()}`, onclick: () => togglePanel(name) }, icon("x")));
  const activityPanel = el("aside", { class: "panel activity-panel", "aria-label": "Activity" },
    panelHead("Activity panel", helpLink("activity-panel"), "activity"), repoCard.node, envCard.node, ctxCard.node, changesCard.node, outCard.node);
  const sidePanel = el("aside", { class: "panel side-panel", "aria-label": "Side panel" },
    panelHead("Side panel", helpLink("side-panel"), "side"), el("div", { class: "side-section-title" }, icon("plan"), el("span", { text: "Plan" })), sideBody);

  setMain(el("div", { class: "session" },
    el("div", { class: "session-main" },
      el("header", { class: "session-head" }, leftToggle(), el("div", { class: "session-heading" }, crumb, titleEl), statusEl,
        el("div", { class: "page-actions" }, sharedBadge, shareBtn,
          panelBtn("activity", "activity", "Activity panel", "Ctrl+."), panelBtn("side", "panel", "Side panel", "Ctrl+Shift+."), moreBtn)),
      scroller,
      el("div", { class: "composer-wrap" }, composer, chips)),
    activityPanel, sidePanel));
  app.dataset.view = "session";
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
  if (!busy()) {
    for (const c of toolChips.values()) if (c.st.classList.contains("running")) { c.st.className = "tool-state err"; c.st.title = "Interrupted"; paintGroup(c.group); }
  }
  for (const a of await api("GET", `${base}/approvals?status=pending`)) addApproval({ id: a.id, tool: a.tool_name, input: a.tool_input });
  // Page through stored events to find where the live stream starts; keep
  // only the latest run for the Outputs card and the status line.
  let last = 0;
  let runEvents = [];
  let finished = null; // run_finished after the latest run_started
  for (let i = 0; i < 40; i++) {
    let page;
    try { page = await api("GET", `${base}/events?after=${last}`); } catch (_) { break; }
    for (const e of page) {
      if (e.type === "subagent_started" || e.type === "subagent_finished" || ((e.type === "tool_call" || e.type === "tool_result") && /"agent_id"/.test(typeof e.data === "string" ? e.data : JSON.stringify(e.data)))) {
        let d = {};
        try { d = typeof e.data === "string" ? JSON.parse(e.data) : e.data; } catch (_) { /* skip */ }
        if (d.agent_id) subEvent(e.type, d);
      }
      if (e.type === "run_started") { runEvents = []; finished = null; runStart = new Date(e.created_at).getTime(); }
      if (e.type === "run_finished") finished = e;
      runEvents.push(e);
      last = e.seq;
    }
    if (page.length < 500) break;
  }
  // A run that ended between loading the session and replaying its events
  // would otherwise leave the page showing "running": the live stream starts
  // after that run_finished.
  if (finished && busy()) {
    let d = {};
    try { d = typeof finished.data === "string" ? JSON.parse(finished.data) : finished.data; } catch (_) { /* keep */ }
    setStatus(d.status || "idle");
  }
  outCard.load(runEvents);
  if (runEvents.some((e) => e.type === "repo")) repoCard.refresh();
  await Promise.all([loadPlan(), loadQueue()]);
  paintStatus();
  scroller.scrollTop = scroller.scrollHeight;
  if (!msgs.length && canRun) input.focus();

  // ---------- live events ----------
  const es = new EventSource(`${base}/events?after=${last}`);
  state.cleanup.push(() => es.close());
  state.cleanup.push(() => { mic.stop(); stopSpeaking(); timers.forEach(clearInterval); });
  const on = (type, fn) => es.addEventListener(type, (ev) => {
    let d = {};
    try { d = JSON.parse(ev.data); } catch (_) { return; }
    fn(d, ev);
  });
  let live = null;
  const dropLive = () => { if (live) { live.box.remove(); live = null; } };
  const refreshAfterTools = debounce(() => { changesCard.refresh(); refreshCtx(); }, 800);
  on("run_started", (d) => {
    if ((d.text || d.attachments) && d.text !== localEcho) {
      stick(() => transcript.append(msgBox("user", d.text ? el("div", { class: "text", text: d.text }) : null, attChips(d.attachments))));
    }
    localEcho = null;
    runStart = Date.now();
    setActivity("Thinking");
    setStatus("running");
    outCard.runStarted(d);
  });
  on("assistant_delta", (d) => {
    if (d.reset) { dropLive(); return; }
    const reasoning = !!d.reasoning;
    const want = reasoning ? "Reasoning" : "Writing a response";
    if (activity !== want) setActivity(want);
    stick(() => {
      if (!live) {
        const text = el("div", { class: "text" });
        live = { text, thought: null, box: msgBox("assistant", text) };
        live.box.classList.add("streaming");
        transcript.append(live.box);
      }
      if (reasoning) {
        if (!live.thought) { live.thought = thoughtBox("", true); live.text.before(live.thought); }
        live.thought.body.textContent += d.reasoning;
        return;
      }
      live.text.textContent += d.text || "";
    });
  });
  on("assistant_message", (d) => {
    stick(() => { dropLive(); renderMessage("assistant", d.content); });
    setActivity("Thinking");
    if (d.usage && (d.usage.cache_read_tokens || d.usage.cache_write_tokens)) {
      ctxCard.setUsage(d.usage);
      if (ctxBtn) ctxBtn.refresh();
    }
  });
  on("tool_call", (d) => {
    if (d.agent_id) { setActivity(`Subagent: ${activityFor(d.tool, d.input)}`); stick(() => subEvent("tool_call", d)); outCard.toolCall(d); return; }
    setActivity(activityFor(d.tool, d.input)); if (d.tool !== PLAN_TOOL) outCard.toolCall(d);
  });
  on("subagent_started", (d) => subEvent("subagent_started", d));
  on("subagent_finished", (d) => subEvent("subagent_finished", d));
  on("tool_result", (d) => {
    if (d.agent_id) { stick(() => subEvent("tool_result", d)); outCard.toolResult(d); refreshAfterTools(); return; }
    setActivity("Thinking");
    if (d.tool === PLAN_TOOL) return;
    stick(() => finishTool(d.tool_use_id, d.output, d.is_error, d.tool));
    outCard.toolResult(d);
    refreshAfterTools();
  });
  on("repo", (d) => {
    const text = { cloning: `Cloning ${d.repo}`, ready: `Cloned ${d.repo}${d.branch ? ` (${d.branch})` : ""}${d.kept ? `; kept your files: ${d.kept.join(", ")}` : ""}`,
      pushed: `Pushed ${d.branch}`, pull_request: "Opened a pull request", failed: `Couldn't clone ${d.repo}: ${d.error}` }[d.state];
    if (text) stick(() => note(text, d.state === "failed" ? "error" : ""));
    if (d.state === "cloning") setActivity(`Cloning ${d.repo}`);
    repoCard.refresh();
  });
  on("plan_updated", (d) => { plan = d.steps || []; stick(paintPlan); });
  on("queue_changed", () => loadQueue());
  on("approval_requested", (d) => { setStatus("waiting_approval"); addApproval({ id: d.approval_id, tool: d.tool, input: d.input, agent: d.agent_id }); });
  on("approval_resolved", (d) => { removeApproval(d.approval_id); stick(() => note(`Approval ${d.status}`)); setStatus("running"); });
  on("model_fallback", (d) => stick(() => note(`${d.from} is unavailable right now, so ${d.to} answered instead`, "warn")));
  on("context_compacted", (d) => { stick(() => note(`Earlier messages were summarized to free context (${d.messages_compacted} messages)`)); refreshCtx(); });
  on("verification", (d) => {
    setActivity(`Verifying: ${d.command}`);
    stick(() => {
      note(`Verify ${d.passed ? "passed" : "failed"}: ${d.command}`, d.passed ? "ok" : "error");
      if (!d.passed && d.output) transcript.append(el("pre", { class: "verify-out", text: d.output }));
    });
    outCard.verification(d);
  });
  on("error", (d) => { dropLive(); stick(() => note(`Error: ${d.error}`, "error")); });
  on("run_finished", (d) => {
    budget.refresh();
    setStatus(d.status);
    stick(() => note(`Run finished · ${d.status}${runStart ? ` · ${elapsed(Date.now() - runStart)}` : ""}`));
    outCard.runFinished(d);
    repoCard.refresh();
    changesCard.refresh();
    refreshCtx();
    refreshRecents();
    loadQueue();
  });
});

// ---------- share dialog ----------

// shareDialog manages read-only shares of a session, chat, chat project
// or skill (base is its API path): with people by email and with teams.
// opts.title and opts.text describe what people get; opts.people false
// leaves out sharing by email; opts.allTeams lists every team (for
// administrators) instead of the caller's own.
export async function shareDialog(base, opts = {}) {
  const people = opts.people !== false;
  const list = el("ul", { class: "share-list" });
  const teamList = el("ul", { class: "share-list" });
  const teamPick = el("select", { name: "team", required: true, "aria-label": "Team" });
  const teamBox = el("div", { hidden: true });
  async function loadTeams() {
    let mine, sh;
    try {
      [mine, sh] = await Promise.all([api("GET", opts.allTeams ? "/v1/admin/teams" : "/v1/me/teams"), api("GET", `${base}/team-shares`)]);
    } catch (e) { teamBox.hidden = false; teamList.replaceChildren(el("li", { class: "error", text: errorText(e) })); return; }
    teamBox.hidden = !mine.length && !sh.length;
    const shared = new Set(sh.map((x) => x.team_id));
    const left = mine.filter((t) => !shared.has(t.id));
    teamPick.replaceChildren(...left.map((t) => el("option", { value: t.id, text: `${t.name} (${t.members} ${t.members === 1 ? "person" : "people"})` })));
    teamPick.closest("form").hidden = !left.length;
    if (!sh.length) { teamList.replaceChildren(el("li", { class: "muted sm", text: "Not shared with a team yet." })); return; }
    teamList.replaceChildren(...sh.map((x) => el("li", { class: "share-row" },
      el("span", { class: "avatar sm" }, icon("users")),
      el("span", { class: "share-who" }, el("span", { text: x.team_name }), el("span", { class: "muted sm", text: `${x.members} ${x.members === 1 ? "person" : "people"}` })),
      el("span", { class: "muted sm", text: `added ${relTime(x.created_at)}` }),
      el("button", { type: "button", class: "btn sm danger-ghost", text: "Remove", "aria-label": `Stop sharing with ${x.team_name}`, onclick: async () => {
        try { await api("DELETE", `${base}/team-shares/${seg(x.team_id)}`); loadTeams(); } catch (e) { toast(errorText(e), "error"); }
      } }))));
  }
  async function load() {
    if (!people) return;
    let sh;
    try { sh = await api("GET", `${base}/shares`); } catch (e) { list.replaceChildren(el("li", { class: "error", text: errorText(e) })); return; }
    if (!sh.length) { list.replaceChildren(el("li", { class: "muted sm", text: "Not shared with anyone yet." })); return; }
    list.replaceChildren(...sh.map((x) => el("li", { class: "share-row" },
      el("span", { class: "avatar sm", text: (x.name || x.email || "?").slice(0, 1).toUpperCase() }),
      el("span", { class: "share-who" }, el("span", { text: x.name || x.email }), x.name ? el("span", { class: "muted sm", text: x.email }) : null),
      el("span", { class: "muted sm", text: `added ${relTime(x.created_at)}` }),
      el("button", { type: "button", class: "btn sm danger-ghost", text: "Remove", onclick: async () => {
        try { await api("DELETE", `${base}/shares/${seg(x.user_id)}`); load(); } catch (e) { toast(errorText(e), "error"); }
      } }))));
  }
  teamBox.append(
    el("div", { class: "label sm", text: "Teams" }),
    form({ class: "share-form" }, async () => {
      try { await api("POST", `${base}/team-shares`, { team_id: teamPick.value }); loadTeams(); toast("Shared with the team"); }
      catch (e) { toast(errorText(e), "error"); }
    }, teamPick, el("button", { type: "submit", class: "btn primary" }, icon("users"), el("span", { text: "Share with team" }))),
    teamList);
  load();
  loadTeams();
  await modal(opts.title || "Share session", () => el("div", {},
    el("p", { class: "muted", text: opts.text || "People and teams you add can read this session: the transcript, plan, changes and outputs. They can't send messages, approve tool calls, change settings, see your private instructions or download workspace files." }),
    people ? form({ class: "share-form" }, async (f) => {
      try { await api("POST", `${base}/shares`, { email: f.elements.email.value }); f.reset(); load(); toast("Shared"); }
      catch (e) { toast(errorText(e), "error"); }
    }, el("input", { name: "email", type: "email", required: true, maxlength: 320, placeholder: "Email address of a user on this server", "aria-label": "Email address", autofocus: true }),
    el("button", { type: "submit", class: "btn primary" }, icon("share"), el("span", { text: "Share" }))) : null,
    people ? el("div", { class: "label sm", text: "Shared with" }) : null, people ? list : null,
    teamBox));
}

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

// repoCardFor shows the session's Git repository: where it came from, the
// branch the agent pushed and the pull request. Hidden without a repo.
function repoCardFor(base, initial) {
  const c = railCard("repo", "Repository", "git");
  function paint(r) {
    c.node.hidden = !r;
    if (!r) return;
    c.extra.replaceChildren(badge({ pending: "not cloned", ready: "cloned", failed: "failed" }[r.state] || r.state, r.state === "failed" ? "failed" : r.state === "ready" ? "ok" : ""));
    fill(c.body, kv([
      ["Repository", r.url ? extLink(r.url, r.repo) : r.repo],
      ["Host", r.host],
      ["Starts from", r.base_branch],
      ["Commit", r.head ? el("code", { text: r.head.slice(0, 12) }) : ""],
      ["Pushed branch", r.branch ? (r.branch_url ? extLink(r.branch_url, r.branch) : r.branch) : ""],
      ["Pull request", r.pr_url ? extLink(r.pr_url, "Open") : ""]]),
    r.error ? el("p", { class: "error sm", text: r.error }) : null,
    r.state === "pending" ? el("p", { class: "hint", text: "Cloned into the workspace when the first run starts." }) : null);
  }
  let shown = !!initial;
  async function refresh() {
    if (!shown) return; // a session's repository is fixed at creation
    try { paint((await api("GET", base)).repo); } catch (_) { /* keep */ }
  }
  paint(initial);
  return { node: c.node, refresh };
}

function kv(rows) {
  return el("dl", { class: "kv" }, rows.filter((r) => r[1] !== undefined && r[1] !== null && r[1] !== "").map(([k, v]) =>
    [el("dt", { text: k }), el("dd", {}, v instanceof Node ? v : String(v))]));
}

function environmentCard(sess, canRun, shared, onSession, onMode) {
  const c = railCard("environment", "Environment", "cpu");
  const base = `/v1/sessions/${seg(sess.id)}`;
  async function refresh() {
    let env;
    try { env = await api("GET", base + "/environment"); } catch (e) { c.body.replaceChildren(el("p", { class: "error", text: errorText(e) })); return; }
    const sb = env.sandbox;
    c.extra.textContent = sb.mode;
    onMode(sb.mode);
    const instrSrc = env.project ? "project" : "session";
    const where = el("div", { class: "env-where" }, icon("shield"), el("div", {}, el("strong", { text: { docker: "Docker container", kubernetes: "Kubernetes pod", firecracker: "Firecracker microVM", local: "Local (no isolation)", none: "No command execution" }[sb.mode] || sb.mode }),
      el("p", { class: "muted sm", text: sb.isolation })));
    if (shared) {
      // Guests see where it runs, not the owner's instructions or memory.
      c.body.replaceChildren(where,
        kv([["Folder", el("code", { text: env.workspace.path })], ["Image", sb.image], ["Network", sb.network],
          ["Limits", sb.cpus ? `${sb.cpus} CPU · ${sb.memory} · ${sb.pids_limit} procs` : ""], ["Command timeout", sb.timeout],
          ["Model", `${env.model.alias}${env.model.model ? ` (${env.model.model})` : ""}`], ["Project", env.project ? env.project.name : "none"]]),
        el("p", { class: "hint", text: "Shared with you read-only. Instructions, memory and tool settings are visible to the owner only." }));
      return;
    }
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
      where,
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

function changesCardFor(base, canRun, shared) {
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
    const list = el("div", { class: "change-list" }, ch.files.map((f) => el("button", { type: "button", class: "change", title: `View diff of ${f.path}`, onclick: () => diffDialog(base, f, shared) },
      el("span", { class: `st ${f.status}`, text: { added: "A", modified: "M", deleted: "D" }[f.status], title: f.status }),
      el("span", { class: "change-path", text: f.path }),
      f.binary ? badge("binary") : f.too_large ? badge("large") : el("span", { class: "change-num" }, el("span", { class: "add", text: `+${f.added}` }), " ", el("span", { class: "del", text: `−${f.removed}` })))));
    c.body.replaceChildren(
      el("p", { class: "muted sm", text: `${ch.files.length} file${ch.files.length === 1 ? "" : "s"} changed since ${relTime(ch.since)}${ch.partial ? " (large workspace: some files compared by size only)" : ""}` }),
      list,
      el("div", { class: "row-actions" },
        shared ? null : el("a", { class: "btn sm", href: `${base}/archive`, download: "" }, icon("download"), el("span", { text: "Download all" })),
        canRun ? el("button", { type: "button", class: "btn sm", title: "Start counting changes from now", onclick: async () => {
          if (!await confirmDialog("Mark as reviewed", "Clear this list and track changes from now on? Files are not changed.", "Mark reviewed")) return;
          try { await api("POST", base + "/changes/reset"); refresh(); } catch (e) { toast(errorText(e), "error"); }
        } }, icon("check"), el("span", { text: "Mark reviewed" })) : null));
  }
  refresh();
  return { node: c.node, refresh };
}

async function diffDialog(base, f, shared) {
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
      el("div", { class: "actions" }, d.status !== "deleted" && !shared ? el("a", { class: "btn", href: `${base}/files/content?path=${encodeURIComponent(f.path)}`, download: "" }, icon("download"), el("span", { text: "Download file" })) : null));
  }, { wide: true });
}

// Outputs rows: a subagent's calls are keyed apart from the main agent's
// (their ids come from different conversations) and marked.
const outKey = (d) => (d.agent_id ? `${d.agent_id}/${d.tool_use_id}` : d.tool_use_id);
const outName = (d) => (d.agent_id ? `↳ ${d.tool}` : d.tool);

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
        if ((e.type === "tool_call" || e.type === "tool_result") && d.tool === PLAN_TOOL) continue; // shown as the plan
        if (e.type === "run_started") { items.clear(); started = t; runInfo = `Last run started ${relTime(e.created_at)}${d.unattended ? " (scheduled)" : ""}`; }
        if (e.type === "tool_call") items.set(outKey(d), { tool: outName(d), subject: subject(d.tool, d.input), status: "running", start: t });
        if (e.type === "tool_result") { const x = items.get(outKey(d)) || { tool: outName(d), subject: "", start: t }; Object.assign(x, { status: d.is_error ? "err" : "ok", output: d.output, end: t }); items.set(outKey(d), x); }
        if (e.type === "verification") items.set(`v${e.seq}`, { tool: "verify", subject: d.command, status: d.passed ? "ok" : "err", output: d.output, start: t, end: t });
        if (e.type === "run_finished") runInfo = `Last run ${d.status} ${relTime(e.created_at)}`;
      }
      if (started === null && !evs.length) runInfo = null;
      paint();
    },
    runStarted(d) { items.clear(); runInfo = `Running now${d.unattended ? " (scheduled)" : ""}`; paint(); },
    toolCall(d) { items.set(outKey(d), { tool: outName(d), subject: subject(d.tool, d.input), status: "running", start: Date.now() }); paint(); },
    toolResult(d) { const x = items.get(outKey(d)) || { tool: outName(d), subject: "", start: Date.now() }; Object.assign(x, { status: d.is_error ? "err" : "ok", output: d.output, end: Date.now() }); items.set(outKey(d), x); paint(); },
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

