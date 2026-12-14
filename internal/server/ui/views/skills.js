// Skills: instructions models load when a task calls for them, in Chat and
// in coding sessions. Private to their owner until an administrator shares
// them; administrators also install them from GitHub at a pinned commit.
"use strict";

import { el, icon, api, seg, relTime, fmtSize, form, field, toast, errorText, modal, confirmDialog, emptyState, badge, csrfToken, APIError } from "../lib.js";
import { state, route, setMain, page, go, canCreate, isAdmin, helpLink } from "../shell.js";
import { shareDialog } from "./session.js";

const base = () => (location.hash.startsWith("#/chat/") ? "#/chat/skills" : "#/skills");

function skillDialog(sk, instructions) {
  return modal(sk ? `Edit ${sk.name}` : "New skill", (close) => form({}, async (f) => {
    const body = { name: f.elements.name.value.trim(), description: f.elements.desc.value.trim(), instructions: f.elements.body.value };
    close(sk ? await api("PATCH", `/v1/skills/${seg(sk.id)}`, body) : await api("POST", "/v1/skills", body));
  },
  field("Name", el("input", { name: "name", required: true, maxlength: 64, pattern: "[a-z0-9]+(-[a-z0-9]+)*", value: sk ? sk.name : "", autofocus: true,
    placeholder: "e.g. release-notes" }), "Lowercase letters, digits and hyphens. Start a message with /name to use it."),
  field("When to use it", el("textarea", { name: "desc", rows: 2, required: true, maxlength: 1024, value: sk ? sk.description : "",
    placeholder: "e.g. Write release notes from a list of changes. Use when the user asks for release notes or a changelog." }),
  "Models read this to decide when the skill fits, so say what it does and when to use it."),
  field("Instructions", el("textarea", { name: "body", rows: 14, required: true, value: instructions || "",
    placeholder: "Markdown instructions the model follows when it uses the skill." })),
  sk && sk.shared && !isAdmin() ? el("p", { class: "muted sm", text: "This skill is shared. Saving a change stops sharing it until an administrator shares it again." }) : null,
  el("div", { class: "actions" }, el("button", { type: "submit", class: "btn primary", text: "Save" }))), { wide: true });
}

async function postZip(file, replace) {
  const res = await fetch(`/v1/skills/import${replace ? "?replace=1" : ""}`, { method: "POST", credentials: "same-origin", body: file,
    headers: { "X-CSRF-Token": csrfToken(), "Content-Type": "application/zip", "Accept": "application/json" } });
  let data = null;
  try { data = await res.json(); } catch (_) { /* non-JSON */ }
  if (!res.ok) throw new APIError(res.status, (data && data.error) || res.statusText);
  return data;
}

async function importZip(file) {
  try {
    let r;
    try { r = await postZip(file, false); } catch (e) {
      if (!(e instanceof APIError) || e.status !== 409) throw e;
      if (!await confirmDialog("Replace skill", `${errorText(e)}. Replace it with the one in ${file.name}?`, "Replace")) return false;
      r = await postZip(file, true);
    }
    toast(`Imported ${r.skill.name}${r.skipped.length ? ` (left out ${r.skipped.length === 1 ? "1 file that isn't text" : `${r.skipped.length} files that aren't text`})` : ""}`);
    return true;
  } catch (e) { toast(`${file.name}: ${errorText(e)}`, "error"); return false; }
}

// githubDialog lets an administrator review and install skills from a
// GitHub repository at one commit.
function githubDialog() {
  return modal("Install skills from GitHub", (close) => {
    const results = el("div");
    let last = null;
    const preview = form({}, async (f) => {
      last = { repo: f.elements.repo.value.trim(), commit: f.elements.commit.value.trim(), path: f.elements.path.value.trim() };
      results.replaceChildren(el("p", { class: "muted", text: "Downloading…" }));
      try { showResults(await api("POST", "/v1/admin/skills/github/preview", last)); } catch (e) { results.replaceChildren(el("p", { class: "error", text: errorText(e) })); }
    },
    field("Repository", el("input", { name: "repo", required: true, placeholder: "owner/name or https://github.com/owner/name", autofocus: true })),
    field("Commit", el("input", { name: "commit", required: true, pattern: "[0-9a-fA-F]{40}|[0-9a-fA-F]{64}", placeholder: "full commit id (40 characters)" }),
      "A full commit id, not a branch or tag, so what you install is exactly what you reviewed."),
    field("Folder (optional)", el("input", { name: "path", placeholder: "e.g. skills" }), "Only skills under this folder are read. Claude Code plugins keep theirs in skills/<name>/."),
    el("div", { class: "actions" }, el("button", { type: "submit", class: "btn", text: "Find skills" })));

    const showResults = (pv) => {
      const boxes = [];
      const share = el("input", { type: "checkbox", checked: true });
      const rows = pv.skills.map((s) => {
        const cb = el("input", { type: "checkbox", disabled: !!s.error, "aria-label": `Install ${s.name || s.dir}` });
        if (!s.error) boxes.push({ cb, dir: s.dir });
        return el("label", { class: "check-row skill-found" }, cb,
          el("div", { class: "grow" },
            el("div", {}, el("strong", { text: s.name || s.dir }), el("span", { class: "muted sm", text: ` ${s.dir || "(top)"}` }),
              s.installed ? badge("installed", "info") : null, s.scripts ? badge(`${s.scripts} script${s.scripts === 1 ? "" : "s"}`, "warn") : null),
            s.error ? el("div", { class: "error sm", text: s.error }) : el("div", { class: "muted sm", text: s.description }),
            s.files ? el("div", { class: "muted sm", text: `${s.files.length} file${s.files.length === 1 ? "" : "s"} · ${fmtSize(s.size)}` }) : null,
            s.skipped && s.skipped.length ? el("div", { class: "muted sm", text: `Left out: ${s.skipped.join(", ")}` }) : null));
      });
      results.replaceChildren(el("p", { class: "muted sm", text: `Found in ${pv.source}` }), el("div", { class: "stack" }, rows),
        el("label", { class: "check-row" }, share, el("span", { text: "Share with everyone (recommended for installed skills)" })),
        el("p", { class: "muted sm", text: "Read a skill's files before you install it: shared skills guide every user's models. Installing a name you already have replaces it." }),
        el("div", { class: "actions" }, el("button", { type: "button", class: "btn primary", text: "Install selected", onclick: async () => {
          const dirs = boxes.filter((b) => b.cb.checked).map((b) => b.dir);
          if (!dirs.length) { toast("Choose at least one skill", "error"); return; }
          try {
            const done = await api("POST", "/v1/admin/skills/github/install", { ...last, dirs, share: share.checked });
            toast(`Installed ${done.map((s) => s.name).join(", ")}`);
            close(true);
          } catch (e) { toast(errorText(e), "error"); }
        } })));
    };
    return el("div", {}, preview, results);
  }, { wide: true });
}

function sourceText(sk) {
  if (sk.source === "github") return `From ${sk.origin}`;
  if (sk.source === "upload") return "Imported from a zip";
  return "Written here";
}

function skillCard(sk, reload) {
  const mine = sk.mine;
  const toggle = async (body, msg) => {
    try { await api("PATCH", `/v1/skills/${seg(sk.id)}`, body); toast(msg); reload(); } catch (e) { toast(errorText(e), "error"); }
  };
  const on = mine || isAdmin() ? sk.enabled : sk.enabled && !sk.off;
  return el("div", { class: "card skill-card" },
    el("div", { class: "card-head" }, el("h3", {}, el("a", { href: `${base()}/${seg(sk.id)}`, text: sk.name })),
      el("label", { class: "switch", title: mine || isAdmin() ? "Turn on or off" : "Turn on or off for you" },
        el("input", { type: "checkbox", checked: on, "aria-label": `Use ${sk.name}`, onchange: (e) => {
          if (mine || isAdmin()) toggle({ enabled: e.target.checked }, e.target.checked ? "Skill on" : "Skill off");
          else toggle({ off: !e.target.checked }, e.target.checked ? "Skill on for you" : "Skill off for you");
        } }), el("span", {}))),
    el("p", { class: "muted", text: sk.description }),
    el("div", { class: "card-foot" },
      sk.shared ? badge("shared", "info") : sk.team ? badge("your team", "info") : badge("private"),
      sk.source === "github" ? badge("GitHub") : null,
      sk.owner && !mine ? el("span", { class: "muted sm", text: sk.owner }) : null,
      el("span", { class: "muted sm grow", text: `${sk.file_count} file${sk.file_count === 1 ? "" : "s"} · updated ${relTime(sk.updated_at)}` }),
      isAdmin() ? el("button", { type: "button", class: "btn sm", onclick: () => toggle({ shared: !sk.shared }, sk.shared ? "No longer shared" : "Shared with everyone") },
        icon("share"), el("span", { text: sk.shared ? "Unshare" : "Share" })) : null));
}

route(/^#\/(?:chat\/)?skills$/, async (_, q) => {
  const all = q.get("all") === "1" && isAdmin();
  const list = await api("GET", `/v1/skills${all ? "?all=1" : ""}`);
  const reload = () => go(`${base()}${all ? "?all=1" : ""}`);
  const picker = el("input", { type: "file", accept: ".zip,application/zip", hidden: true, onchange: async () => {
    const f = picker.files[0];
    if (f && await importZip(f)) reload();
  } });
  const actions = [helpLink("skills"),
    isAdmin() ? el("a", { class: "btn ghost", href: all ? base() : `${base()}?all=1`, text: all ? "Mine and shared" : "All users" }) : null,
    isAdmin() && state.me.skills_github ? el("button", { type: "button", class: "btn", onclick: async () => { if (await githubDialog()) reload(); } }, icon("download"), el("span", { text: "From GitHub" })) : null,
    canCreate() ? el("button", { type: "button", class: "btn", onclick: () => picker.click() }, icon("upload"), el("span", { text: "Import zip" })) : null,
    canCreate() ? el("button", { type: "button", class: "btn primary", onclick: async () => { if (await skillDialog()) reload(); } }, icon("plus"), el("span", { text: "New skill" })) : null];
  const mine = list.filter((s) => s.mine);
  const others = list.filter((s) => !s.mine);
  const body = [];
  if (!list.length) {
    body.push(emptyState("wand", "No skills yet", "A skill is a set of instructions for one kind of task, like writing release notes in your team's format. Models load a skill when a task calls for it, or when you start a message with /name.",
      canCreate() ? el("button", { type: "button", class: "btn primary", onclick: async () => { if (await skillDialog()) reload(); } }, icon("plus"), el("span", { text: "New skill" })) : null));
  } else {
    if (mine.length || canCreate()) {
      body.push(el("h2", { class: "list-heading", text: "Yours" }),
        mine.length ? el("div", { class: "card-grid" }, mine.map((s) => skillCard(s, reload))) : el("p", { class: "muted", text: "You haven't made any skills." }));
    }
    if (others.length) {
      body.push(el("h2", { class: "list-heading", text: all ? "Other users'" : "Shared with you" }),
        el("div", { class: "card-grid" }, others.map((s) => skillCard(s, reload))));
    }
  }
  const scripts = state.me.skill_scripts ? "Skill scripts run in the sandbox without network." : "Skill scripts don't run on this server; models follow the instructions without them.";
  setMain(page("Skills", actions, picker,
    el("p", { class: "lead", text: `Instructions your models load when a task calls for them, in Chat and in coding sessions. Start a message with /name to use one directly. Your skills are private until an administrator shares them with everyone or with a team. ${scripts}` }),
    ...body));
});

route(/^#\/(?:chat\/)?skills\/([0-9a-f]{32})$/, async ([id]) => {
  const d = await api("GET", `/v1/skills/${seg(id)}`);
  const sk = d.skill;
  const canEdit = sk.mine || isAdmin();
  const viewer = el("div", { class: "skill-file" });
  const showFile = async (p) => {
    viewer.replaceChildren(el("p", { class: "muted", text: "Loading…" }));
    try {
      const f = await api("GET", `/v1/skills/${seg(id)}/files?path=${encodeURIComponent(p)}`);
      viewer.replaceChildren(el("h3", {}, el("code", { text: f.path })), el("pre", { class: "prompt-preview", text: f.content }));
    } catch (e) { viewer.replaceChildren(el("p", { class: "error", text: errorText(e) })); }
  };
  const actions = [helpLink("skills"),
    el("a", { class: "btn", href: `/v1/skills/${seg(id)}/export`, download: `${sk.name}.zip` }, icon("download"), el("span", { text: "Export" })),
    isAdmin() ? el("button", { type: "button", class: "btn", title: "Give this skill to teams", onclick: () => shareDialog(`/v1/skills/${seg(id)}`, { people: false, allTeams: true, title: "Share skill with teams",
      text: "Members of the teams you add can use this skill in Chat and coding sessions, and read its files. They can turn it off for themselves but not change it." }) },
    icon("users"), el("span", { text: "Teams" })) : null,
    canEdit ? el("button", { type: "button", class: "btn", onclick: async () => { if (await skillDialog(sk, d.instructions)) go(`${base()}/${seg(id)}`); } }, icon("edit"), el("span", { text: "Edit" })) : null,
    canEdit ? el("button", { type: "button", class: "btn danger", onclick: async () => {
      if (!await confirmDialog("Delete skill", `Delete ${sk.name}?${sk.shared ? " It is shared, so it goes away for everyone." : ""}`, "Delete", true)) return;
      try { await api("DELETE", `/v1/skills/${seg(id)}`); toast("Skill deleted"); go(base()); } catch (e) { toast(errorText(e), "error"); }
    } }, icon("trash"), el("span", { text: "Delete" })) : null];
  setMain(page(el("div", { class: "title-back" }, el("a", { class: "icon-btn", href: base(), title: "All skills", "aria-label": "All skills" }, icon("left")), el("h1", {}, el("code", { text: sk.name }))), actions,
    el("p", { class: "lead", text: sk.description }),
    el("div", { class: "card-foot" }, sk.shared ? badge("shared with everyone", "info") : sk.team ? badge("shared with your team", "info") : badge("private"), sk.enabled ? null : badge("off", "warn"),
      sk.off ? badge("off for you", "warn") : null, sk.scripts ? badge(`${sk.scripts} script${sk.scripts === 1 ? "" : "s"}`, state.me.skill_scripts ? "info" : "") : null,
      el("span", { class: "muted sm", text: `${sourceText(sk)} · ${fmtSize(sk.size)} · updated ${relTime(sk.updated_at)}${sk.owner ? ` · owner ${sk.owner}` : ""}` })),
    el("div", { class: "card" }, el("h2", { text: "Instructions" }), el("pre", { class: "prompt-preview", text: d.instructions })),
    d.files.length > 1 ? el("div", { class: "card" }, el("h2", { text: "Files" }),
      el("ul", { class: "file-list" }, d.files.map((f) => el("li", {}, el("button", { type: "button", class: "link-btn", onclick: () => showFile(f.path) },
        icon("file"), el("span", { text: f.path })), el("span", { class: "muted sm", text: ` ${fmtSize(f.size)}` })))), viewer) : null));
});
