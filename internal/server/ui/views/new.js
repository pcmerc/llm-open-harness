// New: start a session from a prompt, a template or a saved prompt.
"use strict";

import { el, icon, api, seg, form, field, toast, errorText, modal, linesToList, effortName, sendChecked, maskedNotice, DECLINED, APIError } from "../lib.js";
import { state, route, setMain, page, go, canCreate, refreshRecents, helpLink } from "../shell.js";
import { gitOn, pickRepo, repoLabel } from "./git.js";

// pickPrompt lets the user choose a saved prompt; resolves with its text.
export async function pickPrompt() {
  const items = await api("GET", "/v1/library?kind=prompt");
  return modal("Insert a saved prompt", (close) => {
    if (!items.length) return el("div", {}, el("p", { class: "muted", text: "You have no saved prompts yet. Save one in Your library." }),
      el("div", { class: "actions" }, el("a", { class: "btn", href: "#/library", onclick: () => close(undefined), text: "Open library" })));
    const filter = el("input", { type: "search", placeholder: "Filter prompts", "aria-label": "Filter prompts", autofocus: true });
    const list = el("div", { class: "pick-list" });
    const show = () => {
      const f = filter.value.toLowerCase();
      list.replaceChildren(...items.filter((p) => !f || `${p.name} ${p.description} ${p.content}`.toLowerCase().includes(f)).map((p) =>
        el("button", { type: "button", class: "pick", onclick: () => close(p.content) },
          el("strong", { text: p.name }), el("span", { class: "muted sm", text: p.description || p.content.slice(0, 140) }))));
    };
    filter.addEventListener("input", show);
    show();
    return el("div", {}, filter, list);
  });
}

route(/^#\/new$/, async (_, q) => {
  if (!canCreate()) { go("#/sessions"); return; }
  const draft = state.draft || {};
  state.draft = null;
  const [models, projects, explore, tools] = await Promise.all([
    api("GET", "/v1/models"), api("GET", "/v1/projects"), api("GET", "/v1/explore"), api("GET", "/v1/plugins")]);
  const prompt = el("textarea", { name: "prompt", class: "hero-input", rows: 5, required: true, maxlength: 200000,
    placeholder: "Describe the task. For example: add input validation to the signup form and cover it with tests.", value: draft.prompt || "" });
  const modelSel = el("select", { name: "model", "aria-label": "Model" }, models.map((m) => el("option", { value: m.alias, text: m.tools === false ? `${m.alias} (text only)` : m.alias })));
  const projectSel = el("select", { name: "project", "aria-label": "Project" },
    el("option", { value: "", text: "No project" }), projects.map((p) => el("option", { value: p.id, text: p.name })));
  projectSel.value = draft.project || q.get("project") || "";
  const syncModel = () => {
    const p = projects.find((x) => x.id === projectSel.value);
    if (p && p.default_model) modelSel.value = p.default_model;
  };
  // Effort only shows for models that offer levels; "" keeps the model default.
  const effortSel = el("select", { name: "effort", "aria-label": "Effort" });
  const effortPill = el("label", { class: "pill-select", title: "Reasoning effort: how hard the model thinks before acting" }, icon("gauge"), effortSel);
  const syncEffort = () => {
    const m = models.find((x) => x.alias === modelSel.value);
    const levels = (m && m.efforts) || [];
    const keep = levels.includes(effortSel.value) ? effortSel.value : "";
    effortSel.replaceChildren(
      el("option", { value: "", text: `Effort: default${m && m.default_effort ? ` (${effortName(m.default_effort)})` : ""}` }),
      ...levels.map((e) => el("option", { value: e, text: `Effort: ${effortName(e)}` })));
    effortSel.value = keep;
    effortPill.hidden = levels.length === 0;
  };
  // Repository: undefined follows the project's default, null is none.
  let repoChoice = draft.repo;
  const repoText = el("span", {});
  const repoBtn = el("button", { type: "button", class: "btn ghost sm", title: "Clone a Git repository into the workspace", hidden: !gitOn() || null, onclick: async () => {
    let r;
    try { r = await pickRepo(effectiveRepo()); } catch (e) { toast(errorText(e), "error"); return; }
    if (r !== undefined) { repoChoice = r; syncRepo(); }
  } }, icon("git"), repoText);
  const projectRepo = () => { const p = projects.find((x) => x.id === projectSel.value); return (p && p.config && p.config.repo) || null; };
  const effectiveRepo = () => (repoChoice === undefined ? projectRepo() : repoChoice);
  const syncRepo = () => {
    const r = effectiveRepo();
    repoText.textContent = r ? `${repoLabel(r)}${repoChoice === undefined ? " (project)" : ""}` : "Repository";
  };
  projectSel.addEventListener("change", () => { syncModel(); syncEffort(); syncRepo(); });
  syncRepo();
  modelSel.addEventListener("change", syncEffort);
  syncModel();
  if (draft.model) modelSel.value = draft.model;
  syncEffort();

  const title = el("input", { name: "title", maxlength: 200, placeholder: "Defaults to the first line of the task", value: draft.title || "" });
  const verify = el("textarea", { name: "verify", rows: 2, placeholder: "One command per line, e.g. go test ./...", value: (draft.verify || []).join("\n") });
  const instructions = el("textarea", { name: "instructions", rows: 3, maxlength: 20000, placeholder: "Extra instructions for this session only", value: draft.system_prompt || "" });
  const auto = el("div", { class: "check-grid" }, tools.tools.filter((t) => t.decision === "ask").map((t) =>
    el("label", { class: "check" }, el("input", { type: "checkbox", name: "auto", value: t.name }), el("code", { text: t.name }))));

  const submit = form({ class: "composer-hero" }, async (f) => {
    const text = prompt.value.trim();
    if (!text) return;
    const body = { model: modelSel.value, project_id: projectSel.value, title: title.value.trim() || text.split("\n")[0].slice(0, 80), config: {} };
    const v = linesToList(verify.value);
    if (v.length) body.config.verify_commands = v;
    if (effortSel.value && !effortPill.hidden) body.config.effort = effortSel.value;
    if (instructions.value.trim()) body.config.system_prompt = instructions.value.trim();
    const aa = [...f.querySelectorAll("input[name=auto]:checked")].map((c) => c.value);
    if (aa.length) body.config.auto_approve = aa;
    if (gitOn() && repoChoice !== undefined) body.repo = repoChoice || { host: "" };
    const s = await api("POST", "/v1/sessions", body);
    // Text the sensitive-data guard refuses (or the user chose not to
    // send) leaves no empty session behind, and stays here to be edited.
    const discard = () => api("DELETE", `/v1/sessions/${seg(s.id)}`).catch(() => {});
    let r;
    try { r = await sendChecked((x) => api("POST", `/v1/sessions/${seg(s.id)}/messages`, { text, ...x })); } catch (e) {
      if (e instanceof APIError && e.status === 422 && e.data && e.data.guard) { await discard(); throw e; }
      toast(`Session created, but the message failed: ${errorText(e)}`, "error");
    }
    if (r === DECLINED) { await discard(); return; }
    maskedNotice(r && r.guard && r.guard.masked);
    refreshRecents();
    go(`#/s/${seg(s.id)}`);
  },
  el("div", { class: "hero-box" }, prompt,
    el("div", { class: "hero-bar" },
      el("div", { class: "hero-opts" },
        el("label", { class: "pill-select" }, icon("folder"), projectSel),
        el("label", { class: "pill-select" }, icon("cpu"), modelSel),
        effortPill,
        repoBtn,
        el("button", { type: "button", class: "btn ghost sm", title: "Insert a saved prompt", onclick: async () => {
          const t = await pickPrompt().catch((e) => toast(errorText(e), "error"));
          if (t) { prompt.value = prompt.value ? `${prompt.value}\n\n${t}` : t; prompt.focus(); }
        } }, icon("book"), el("span", { text: "Saved prompts" }))),
      el("button", { type: "submit", class: "btn primary" }, el("span", { text: "Start" }), icon("play")))),
  el("details", { class: "advanced", open: !!(draft.verify || draft.system_prompt) || null },
    el("summary", { text: "Advanced options" }),
    el("div", { class: "grid-2" },
      field("Title", title),
      field("Verify commands", verify, "Run when the agent says it's done; failures go back to the agent to fix."),
      field("Session instructions", instructions),
      el("div", { class: "field" }, el("span", { class: "label", text: "Auto-approve these tools" }), auto,
        el("p", { class: "hint", text: "Normally these ask before running. Policy deny rules still apply." })))));
  prompt.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) { e.preventDefault(); submit.requestSubmit(); }
  });

  const tpl = el("div", { class: "chips" }, explore.templates.slice(0, 6).map((t) =>
    el("button", { type: "button", class: "chip", title: t.description, onclick: () => {
      prompt.value = t.prompt;
      if (t.verify_commands) verify.value = t.verify_commands.join("\n");
      if (t.system_prompt) instructions.value = t.system_prompt;
      prompt.focus();
    } }, icon("sparkle"), el("span", { text: t.name }))));

  setMain(page(el("div", { class: "title-row" }, el("span", {}), helpLink("new")), null,
    el("div", { class: "hero" },
      el("h1", { class: "hero-title", text: `What should we work on${state.me.user.name && !state.me.user.name.includes("@") ? `, ${state.me.user.name.split(" ")[0]}` : ""}?` }),
      el("p", { class: "muted center", text: "The agent works in a sandboxed workspace, asks before risky actions, and shows every change it makes." }),
      submit,
      el("div", { class: "hero-foot" }, el("span", { class: "muted sm", text: "Try a template:" }), tpl, el("a", { href: "#/explore", class: "sm", text: "More in Explore" })),
      el("p", { class: "muted sm center", text: "Ctrl+Enter to start" }))));
  prompt.focus();
});
