// Scheduled: run a prompt on a cron schedule, unattended.
"use strict";

import { el, icon, api, seg, relTime, fmtTime, form, field, toast, errorText, modal, confirmDialog, emptyState, badge, sendChecked, DECLINED } from "../lib.js";
import { route, setMain, page, go, canCreate, helpLink } from "../shell.js";
import { pickPrompt } from "./new.js";

const PRESETS = [
  ["0 9 * * 1-5", "Weekdays at 09:00"],
  ["0 9 * * *", "Every day at 09:00"],
  ["0 9 * * 1", "Mondays at 09:00"],
  ["0 * * * *", "Every hour"],
  ["0 0 1 * *", "First of the month at 00:00"],
];

export function describeCron(c) {
  const p = PRESETS.find(([x]) => x === c);
  if (p) return p[1];
  return { "@hourly": "Every hour", "@daily": "Every day at 00:00", "@weekly": "Sundays at 00:00", "@monthly": "First of the month at 00:00" }[c] || c;
}

const localTZ = () => { try { return Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC"; } catch (_) { return "UTC"; } };

async function scheduleDialog(x, ctx) {
  const { models, projects, sessions } = ctx;
  const name = el("input", { name: "name", required: true, maxlength: 120, value: x ? x.name : "", autofocus: true, placeholder: "e.g. Nightly dependency check" });
  const prompt = el("textarea", { rows: 6, required: true, maxlength: 20000, value: x ? x.prompt : "", placeholder: "What the agent should do on each run" });
  const isPreset = !x || PRESETS.some(([c]) => c === x.cron);
  const preset = el("select", { "aria-label": "When" }, PRESETS.map(([c, l]) => el("option", { value: c, text: l })), el("option", { value: "custom", text: "Custom (cron)…" }));
  preset.value = x ? (isPreset ? x.cron : "custom") : PRESETS[0][0];
  const cron = el("input", { maxlength: 100, value: x ? x.cron : PRESETS[0][0], placeholder: "minute hour day month weekday", "aria-label": "Cron expression" });
  const cronRow = field("Cron expression", cron, "Five fields: minute hour day-of-month month day-of-week, e.g. 30 6 * * 1-5. Aliases: @hourly, @daily, @weekly, @monthly.");
  const syncCron = () => { cronRow.hidden = preset.value !== "custom"; if (preset.value !== "custom") cron.value = preset.value; };
  preset.addEventListener("change", syncCron);
  syncCron();
  let zones = [];
  try { zones = Intl.supportedValuesOf("timeZone"); } catch (_) { /* old browsers */ }
  const tz = el("input", { list: "tz-list", maxlength: 64, value: x ? x.timezone : localTZ(), "aria-label": "Time zone" });
  const tzList = el("datalist", { id: "tz-list" }, ["UTC", ...zones].map((z) => el("option", { value: z })));

  const target = el("select", {}, el("option", { value: "new", text: "Start a new session each run" }), el("option", { value: "session", text: "Continue an existing session" }));
  target.value = x && x.session_id ? "session" : "new";
  const project = el("select", {}, el("option", { value: "", text: "No project" }), projects.map((p) => el("option", { value: p.id, text: p.name, selected: x && x.project_id === p.id })));
  const session = el("select", {}, sessions.map((s) => el("option", { value: s.id, text: s.title || "Untitled session", selected: x && x.session_id === s.id })));
  const model = el("select", {}, models.map((m) => el("option", { value: m.alias, text: m.alias, selected: x && x.model === m.alias })));
  project.addEventListener("change", () => {
    const p = projects.find((y) => y.id === project.value);
    if (p && p.default_model) model.value = p.default_model;
  });
  const newRows = el("div", {}, field("Project", project, "New sessions go into this project and use its instructions and memory."), field("Model", model));
  const sessRow = field("Session", session, "Each run sends the prompt as a new message in this session.");
  const syncTarget = () => { newRows.hidden = target.value !== "new"; sessRow.hidden = target.value !== "session"; };
  target.addEventListener("change", syncTarget);
  syncTarget();
  const onApproval = el("select", {}, el("option", { value: "deny", text: "Deny automatically (recommended)" }), el("option", { value: "wait", text: "Wait for me to approve" }));
  onApproval.value = x ? x.on_approval : "deny";
  const enabled = el("input", { type: "checkbox", checked: x ? x.enabled : true });

  return modal(x ? "Edit schedule" : "New schedule", (close) => form({ class: "stack" }, async () => {
    const body = { name: name.value, prompt: prompt.value, cron: cron.value.trim(), timezone: tz.value.trim() || "UTC",
      on_approval: onApproval.value, enabled: enabled.checked,
      session_id: target.value === "session" ? session.value : "", project_id: target.value === "new" ? project.value : "", model: target.value === "new" ? model.value : "" };
    const r = await sendChecked((extra) => (x ? api("PATCH", `/v1/schedules/${seg(x.id)}`, { ...body, ...extra }) : api("POST", "/v1/schedules", { ...body, ...extra })));
    if (r !== DECLINED) close(r);
  },
  field("Name", name),
  el("div", { class: "field" }, el("div", { class: "label-row" }, el("label", { text: "Prompt" }),
    el("button", { type: "button", class: "link sm", text: "Insert saved prompt", onclick: async () => { const t = await pickPrompt().catch(() => null); if (t) prompt.value = t; } })), prompt),
  el("div", { class: "grid-2" }, field("When", preset), field("Time zone", tz)), tzList, cronRow,
  field("Where it runs", target), newRows, sessRow,
  field("When a tool needs approval", onApproval, "Scheduled runs have no one watching. \"Deny\" refuses tool calls that need approval and lets the agent continue; \"Wait\" pauses the run until you approve or the approval times out."),
  el("label", { class: "check" }, enabled, el("span", { text: "Enabled" })),
  el("div", { class: "actions" }, el("button", { type: "submit", class: "btn primary", text: x ? "Save" : "Create schedule" }))), { wide: true });
}

route(/^#\/scheduled$/, async () => {
  const [xs, models, projects, sessions] = await Promise.all([api("GET", "/v1/schedules"), api("GET", "/v1/models"), api("GET", "/v1/projects"), api("GET", "/v1/sessions?limit=100")]);
  const ctx = { models, projects, sessions };
  const pname = new Map(projects.map((p) => [p.id, p.name]));
  const sname = new Map(sessions.map((s) => [s.id, s.title || "Untitled session"]));
  const reload = () => go("#/scheduled");
  const add = canCreate() ? el("button", { type: "button", class: "btn primary", onclick: async () => { if (await scheduleDialog(null, ctx)) reload(); } }, icon("plus"), el("span", { text: "New schedule" })) : null;
  const body = !xs.length ? emptyState("clock", "No schedules", "Run a prompt automatically: nightly test runs, weekly dependency checks, daily summaries. Runs are unattended, so tools that need approval are denied unless you choose to wait.", add)
    : el("div", { class: "list" }, xs.map((x) => {
      const toggle = el("input", { type: "checkbox", checked: x.enabled, "aria-label": `Enable ${x.name}`, onchange: async () => {
        try { await api("PATCH", `/v1/schedules/${seg(x.id)}`, { enabled: toggle.checked }); reload(); } catch (e) { toggle.checked = !toggle.checked; toast(errorText(e), "error"); }
      } });
      const where = x.session_id ? `in "${sname.get(x.session_id) || "a session"}"` : x.project_id ? `new session in ${pname.get(x.project_id) || "a project"}` : "new session";
      return el("div", { class: "sched" },
        el("label", { class: "switch", title: x.enabled ? "Enabled" : "Disabled" }, toggle, el("span", {})),
        el("div", { class: "sched-main" },
          el("div", { class: "row-title", text: x.name }),
          el("div", { class: "row-sub", text: `${describeCron(x.cron)} (${x.timezone}) · ${where}${x.model ? ` · ${x.model}` : ""} · approvals: ${x.on_approval}` }),
          el("div", { class: "row-sub" },
            x.enabled ? el("span", { title: fmtTime(x.next_run_at), text: `Next ${relTime(x.next_run_at)}` }) : el("span", { text: "Paused" }),
            " · ",
            x.last_session_id ? el("a", { href: `#/s/${seg(x.last_session_id)}`, text: `Last run ${relTime(x.last_run_at)}` }) : el("span", { text: "Never run" }),
            x.last_status ? badge(x.last_status, x.last_status === "started" ? "idle" : "failed") : null),
          x.last_error ? el("p", { class: "error sm", text: x.last_error }) : null),
        el("div", { class: "row-actions" },
          el("button", { type: "button", class: "btn sm", title: "Run once now", onclick: async () => {
            try { const r = await api("POST", `/v1/schedules/${seg(x.id)}/run`); go(`#/s/${seg(r.session_id)}`); } catch (e) { toast(errorText(e), "error"); }
          } }, icon("play"), el("span", { text: "Run now" })),
          el("button", { type: "button", class: "btn sm", onclick: async () => { if (await scheduleDialog(x, ctx)) reload(); } }, icon("edit"), el("span", { text: "Edit" })),
          el("button", { type: "button", class: "btn sm ghost", title: "Delete", "aria-label": `Delete ${x.name}`, onclick: async () => {
            if (!await confirmDialog("Delete schedule", `Delete "${x.name}"? Sessions it already created are kept.`, "Delete", true)) return;
            try { await api("DELETE", `/v1/schedules/${seg(x.id)}`); reload(); } catch (e) { toast(errorText(e), "error"); }
          } }, icon("trash"))));
    }));
  setMain(page("Scheduled", [helpLink("scheduled"), xs.length ? add : null], body));
});
