// Projects: group sessions and share instructions, memory and defaults.
"use strict";

import { el, fill, icon, api, seg, relTime, form, field, toast, errorText, modal, confirmDialog, emptyState, tabs, linesToList, badge } from "../lib.js";
import { state, route, setMain, page, go, canCreate, refreshRecents, helpLink } from "../shell.js";
import { sessionRow } from "./account.js";
import { gitOn, pickRepo, repoLabel } from "./git.js";

async function createProject() {
  const p = await modal("New project", (close) => form({}, async (f) => {
    close(await api("POST", "/v1/projects", { name: f.elements.name.value.trim(), description: f.elements.desc.value.trim() }));
  },
  field("Name", el("input", { name: "name", required: true, maxlength: 100, autofocus: true, placeholder: "e.g. Billing service" })),
  field("Description", el("textarea", { name: "desc", rows: 2, maxlength: 2000, placeholder: "What this project is about (optional)" })),
  el("div", { class: "actions" }, el("button", { type: "submit", class: "btn primary", text: "Create project" }))));
  if (p) go(`#/projects/${seg(p.id)}`);
}

route(/^#\/projects$/, async () => {
  const ps = await api("GET", "/v1/projects");
  const add = canCreate() ? el("button", { type: "button", class: "btn primary", onclick: createProject }, icon("plus"), el("span", { text: "New project" })) : null;
  const body = ps.length ? el("div", { class: "card-grid" }, ps.map((p) => el("a", { class: "card project-card", href: `#/projects/${seg(p.id)}` },
    el("div", { class: "card-icon" }, icon("folder")),
    el("h3", { text: p.name }),
    el("p", { class: "muted", text: p.description || "No description" }),
    el("div", { class: "card-foot" }, p.default_model ? badge(p.default_model) : null, p.instructions ? badge("instructions") : null, p.memory ? badge("memory") : null,
      el("span", { class: "muted sm", text: `Updated ${relTime(p.updated_at)}` })))))
    : emptyState("folder", "No projects yet", "Projects group related sessions and give them shared instructions, memory and defaults.", add);
  setMain(page("Projects", [helpLink("projects"), ps.length ? add : null], body));
});

route(/^#\/projects\/([^/]+)$/, async ([id], q) => {
  const [data, models, tools] = await Promise.all([api("GET", `/v1/projects/${seg(id)}`), api("GET", "/v1/models"), api("GET", "/v1/plugins")]);
  let p = data.project;
  const base = `/v1/projects/${seg(id)}`;
  const save = async (patch, msg) => { p = await api("PATCH", base, patch); toast(msg || "Saved"); };
  const title = el("h1", { text: p.name });

  const sessionsTab = () => el("div", {},
    el("div", { class: "toolbar" }, el("p", { class: "muted", text: `${data.sessions.length} session${data.sessions.length === 1 ? "" : "s"}` }), el("div", { class: "grow" }),
      canCreate() ? el("a", { class: "btn primary", href: `#/new?project=${seg(p.id)}` }, icon("plus"), el("span", { text: "New session in project" })) : null),
    data.sessions.length ? el("div", { class: "list" }, data.sessions.map((s) => sessionRow(s))) : emptyState("chat", "No sessions in this project", "Start one here, or move an existing session into this project from its ⋯ menu."));

  const textTab = (key, label, hint, placeholder) => () => {
    const ta = el("textarea", { rows: 14, maxlength: 20000, value: p[key], placeholder, "aria-label": label });
    return form({}, async () => save({ [key]: ta.value }, `${label} saved`),
      el("p", { class: "hint", text: hint }), ta,
      el("div", { class: "actions" }, el("button", { type: "submit", class: "btn primary", text: `Save ${label.toLowerCase()}` })));
  };

  const defaultsTab = () => {
    const name = el("input", { name: "name", required: true, maxlength: 100, value: p.name });
    const desc = el("textarea", { rows: 2, maxlength: 2000, value: p.description });
    const model = el("select", {}, el("option", { value: "", text: "Server default" }), models.map((m) => el("option", { value: m.alias, text: m.alias, selected: m.alias === p.default_model })));
    const verify = el("textarea", { rows: 3, value: (p.config.verify_commands || []).join("\n"), placeholder: "One command per line, e.g. go test ./..." });
    const auto = el("div", { class: "check-grid" }, tools.tools.filter((t) => t.decision === "ask").map((t) =>
      el("label", { class: "check" }, el("input", { type: "checkbox", name: "auto", value: t.name, checked: (p.config.auto_approve || []).includes(t.name) }), el("code", { text: t.name }))));
    const off = el("div", { class: "check-grid" }, tools.tools.map((t) =>
      el("label", { class: "check" }, el("input", { type: "checkbox", name: "off", value: t.name, checked: (p.config.disabled_tools || []).includes(t.name) }), el("code", { text: t.name }))));
    // Network access narrows the server's sandbox allowlist (sandbox.network: proxy).
    const net = tools.sandbox_network || { mode: "none" };
    const cur = p.config.egress_hosts;
    const netMode = cur == null ? "inherit" : cur.length ? "restrict" : "off";
    const radio = (value, label) => el("label", { class: "check" }, el("input", { type: "radio", name: "net", value, checked: netMode === value }), el("span", { text: label }));
    const netHosts = el("textarea", { rows: 3, value: (cur || []).join("\n"), placeholder: "One host per line, e.g. pypi.org" });
    const network = net.mode === "proxy" ? el("fieldset", {}, el("legend", { text: "Network access" }),
      el("p", { class: "hint", text: `Hosts sandboxed commands may reach. The server allows: ${(net.allowed_hosts || []).join(", ")}. A project can only narrow that list.` }),
      el("div", { class: "check-grid" }, radio("inherit", "Server allowlist"), radio("restrict", "Only these hosts"), radio("off", "No network")),
      netHosts) : null;
    const egressHosts = (f) => {
      if (net.mode !== "proxy") return cur; // keep what's stored
      const mode = (f.querySelector("input[name=net]:checked") || {}).value || "inherit";
      if (mode === "inherit") return undefined;
      return mode === "off" ? [] : linesToList(netHosts.value).map((h) => h.toLowerCase());
    };
    // Default repository: cloned into new sessions and scheduled runs.
    let repo = p.config.repo || null;
    const repoText = el("span", {});
    const syncRepo = () => { repoText.textContent = repo ? `${repo.host}: ${repoLabel(repo)}` : "None"; };
    syncRepo();
    const repoField = gitOn() || repo ? el("div", { class: "field" }, el("span", { class: "label", text: "Default repository" }),
      el("div", { class: "row-actions" }, el("code", {}, repoText),
        gitOn() ? el("button", { type: "button", class: "btn sm", text: "Choose…", onclick: async () => {
          let r;
          try { r = await pickRepo(repo); } catch (e) { toast(errorText(e), "error"); return; }
          if (r !== undefined) { repo = r; syncRepo(); }
        } }) : null,
        el("button", { type: "button", class: "btn sm ghost", text: "Clear", onclick: () => { repo = null; syncRepo(); } })),
      el("p", { class: "hint", text: "New sessions and scheduled runs in this project clone this repository unless another is picked. Each person needs their own Git account connected." })) : null;
    return form({}, async (f) => {
      await save({ name: name.value.trim(), description: desc.value.trim(), default_model: model.value, config: {
        repo: repo || undefined,
        verify_commands: linesToList(verify.value),
        auto_approve: [...f.querySelectorAll("input[name=auto]:checked")].map((c) => c.value),
        disabled_tools: [...f.querySelectorAll("input[name=off]:checked")].map((c) => c.value),
        egress_hosts: egressHosts(f), subagents: p.config.subagents } });
      title.textContent = p.name;
    },
    field("Name", name), field("Description", desc),
    field("Default model", model, "New sessions in this project start with this model."),
    repoField,
    field("Verify commands", verify, "Run when the agent says it's done; failures go back to the agent to fix."),
    el("fieldset", {}, el("legend", { text: "Auto-approve" }), el("p", { class: "hint", text: "These tools normally ask for approval. Checked tools run without asking in this project's new sessions." }), auto),
    el("fieldset", {}, el("legend", { text: "Turn off tools" }), el("p", { class: "hint", text: "Checked tools are hidden from the agent in every session of this project." }), off),
    network,
    el("div", { class: "actions" }, el("button", { type: "submit", class: "btn primary", text: "Save settings" })));
  };

  // Subagents: named helpers the agent can hand tasks to in this
  // project's sessions. Saved straight away, with the rest of the config.
  const subagentsTab = () => {
    const box = el("div", {});
    const saveSubs = async (list, msg) => {
      await save({ config: { ...p.config, subagents: list } }, msg);
      paint();
    };
    const usable = tools.tools.filter((t) => t.name !== "run_subagent" && t.name !== "update_plan");
    const editor = (cur) => modal(cur ? `Edit ${cur.name}` : "New subagent", (close) => {
      const name = el("input", { name: "name", required: true, maxlength: 32, pattern: "[a-z][a-z0-9_\\-]{0,31}", value: cur ? cur.name : "", placeholder: "e.g. reviewer", autocomplete: "off", spellcheck: "false" });
      const desc = el("input", { name: "desc", required: true, maxlength: 300, value: cur ? cur.description : "", placeholder: "What it's for: the agent reads this to decide when to use it" });
      const instr = el("textarea", { name: "instr", rows: 6, maxlength: 20000, value: cur ? cur.instructions || "" : "", placeholder: "How it should work, e.g. Review the given files for SQL injection and missing auth checks. Report file:line and a fix." });
      const model = el("select", { name: "model" }, el("option", { value: "", text: "The session's model" }),
        models.filter((m) => m.tools !== false).map((m) => el("option", { value: m.alias, text: m.alias, selected: cur && cur.model === m.alias })));
      const picks = el("div", { class: "check-grid" }, usable.map((t) =>
        el("label", { class: "check" }, el("input", { type: "checkbox", name: "tool", value: t.name, checked: !!(cur && (cur.tools || []).includes(t.name)) }), el("code", { text: t.name }))));
      return form({}, async (f) => {
        const d = { name: name.value.trim(), description: desc.value.trim(), instructions: instr.value, model: model.value,
          tools: [...f.querySelectorAll("input[name=tool]:checked")].map((c) => c.value) };
        const list = (p.config.subagents || []).filter((x) => !cur || x.name !== cur.name);
        list.push(d);
        await saveSubs(list, `Subagent ${d.name} saved`);
        close(true);
      },
      field("Name", name, "Lowercase letters, digits, - and _. explore and general are built in."),
      field("Description", desc),
      field("Instructions", instr, "Added to the subagent's system prompt."),
      field("Model", model, "Only models that can call tools. A cheaper or local model suits simple searches."),
      el("fieldset", {}, el("legend", { text: "Tools" }), el("p", { class: "hint", text: "None ticked: the read-only tools. Subagents with only read-only tools can run several at once." }), picks),
      el("div", { class: "actions" }, el("button", { type: "submit", class: "btn primary", text: "Save subagent" })));
    }, { wide: true });
    function paint() {
      const list = p.config.subagents || [];
      fill(box,
        el("p", { class: "hint", text: "Besides the built-in explore (read-only, several at once) and general (all tools, one at a time), the agent in this project's sessions can hand tasks to these subagents. Every tool call a subagent makes follows the same policy and approvals." }),
        list.length ? el("div", { class: "subagent-list" }, list.map((d) => el("div", { class: "subagent-row" },
          el("div", { class: "grow" }, el("code", { text: d.name }), el("p", { class: "muted sm", text: d.description }),
            el("p", { class: "muted sm", text: [d.model ? `model ${d.model}` : "session model", d.tools && d.tools.length ? `tools: ${d.tools.join(", ")}` : "read-only tools"].join(" · ") })),
          el("button", { type: "button", class: "btn sm", text: "Edit", onclick: () => editor(d).catch((e) => toast(errorText(e), "error")) }),
          el("button", { type: "button", class: "btn sm ghost", text: "Delete", onclick: async () => {
            if (!await confirmDialog("Delete subagent", `Delete ${d.name}?`, "Delete", true)) return;
            try { await saveSubs(list.filter((x) => x.name !== d.name), "Subagent deleted"); } catch (e) { toast(errorText(e), "error"); }
          } }))))
          : emptyState("users", "No project subagents", "Add one for work this project repeats, such as reviewing or writing tests."),
        el("div", { class: "actions" }, el("button", { type: "button", class: "btn primary", onclick: () => editor(null).catch((e) => toast(errorText(e), "error")) }, icon("plus"), el("span", { text: "New subagent" }))));
    }
    paint();
    return box;
  };

  const dangerTab = () => el("div", { class: "danger-zone" },
    el("h3", { text: "Delete project" }),
    el("p", { text: "Sessions in the project are kept and moved out of it. Schedules that target the project are deleted." }),
    el("button", { type: "button", class: "btn danger", text: "Delete project", onclick: async () => {
      if (!await confirmDialog("Delete project", `Delete "${p.name}"? Its sessions are kept; its schedules are deleted.`, "Delete", true)) return;
      try { await api("DELETE", base); refreshRecents(); go("#/projects"); } catch (e) { toast(errorText(e), "error"); }
    } }));

  const items = [{ id: "sessions", label: "Sessions", render: sessionsTab }];
  if (canCreate()) items.push(
    { id: "instructions", label: "Instructions", render: textTab("instructions", "Instructions", "Added to the system prompt of every session in this project: conventions, how to build and test, what to avoid.", "e.g. Use Go 1.24. Run `make test` before finishing. Never edit generated files under gen/.") },
    { id: "memory", label: "Memory", render: textTab("memory", "Memory", "Notes that carry over between this project's sessions. Only you edit memory; the agent reads it but can't change it.", "e.g. The staging database is read-only. The flaky test TestUpload is tracked in issue 42.") },
    { id: "settings", label: "Settings", render: defaultsTab },
    { id: "subagents", label: "Subagents", render: subagentsTab },
    { id: "delete", label: "Delete", render: dangerTab });
  setMain(page(el("div", { class: "page-title" }, el("a", { class: "crumb", href: "#/projects", text: "Projects /" }), title),
    [helpLink("projects")],
    p.description ? el("p", { class: "lead", text: p.description }) : null,
    tabs(items, q.get("tab") || "sessions")));
});
