// Chat projects: instructions and knowledge files shared by a group of
// chats. Routes: #/chat/projects and #/chat/projects/{id}. Separate from
// coding projects (#/projects).
"use strict";

import { el, icon, api, seg, toast, errorText, modal, form, field, confirmDialog, relTime, fmtSize, emptyState } from "../lib.js";
import { route, page, setMain, go, helpLink, canCreate, refreshRecents, assistantsOn } from "../shell.js";
import { shareDialog } from "./session.js";

async function editProject(p) {
  return modal(p ? "Edit project" : "New project", (close) => form({}, async (f) => {
    const body = { name: f.elements.name.value, description: f.elements.description.value, instructions: f.elements.instructions.value };
    try { close(p ? await api("PATCH", `/v1/chat/projects/${seg(p.id)}`, body) : await api("POST", "/v1/chat/projects", body)); } catch (e) { toast(errorText(e), "error"); }
  },
  field("Name", el("input", { name: "name", value: p ? p.name : "", maxlength: 120, required: true, autofocus: true })),
  field("Description", el("input", { name: "description", value: p ? p.description : "", maxlength: 500, placeholder: "What this project is for" })),
  field("Instructions", el("textarea", { name: "instructions", value: p ? p.instructions : "", rows: 8, maxlength: 20000,
    placeholder: "How the model should answer in this project's chats: tone, format, what to focus on." }),
  "Added to every chat in the project."),
  el("div", { class: "actions" }, el("button", { type: "submit", class: "btn primary", text: p ? "Save" : "Create" }))));
}

const projectCard = (p) => el("a", { href: `#/chat/projects/${seg(p.id)}`, class: "card project-card" },
  el("div", { class: "card-title" }, icon("folder"), el("span", { text: p.name })),
  p.description ? el("p", { class: "muted", text: p.description }) : null,
  el("div", { class: "muted sm", text: `Updated ${relTime(p.updated_at)}` }));

route(/^#\/chat\/projects$/, async () => {
  const [projects, shared] = await Promise.all([api("GET", "/v1/chat/projects"), api("GET", "/v1/chat/projects?scope=shared")]);
  const add = canCreate() ? el("button", { type: "button", class: "btn primary", onclick: async () => {
    const p = await editProject(null);
    if (p) go(`#/chat/projects/${seg(p.id)}`);
  } }, icon("plus"), el("span", { text: "New project" })) : null;
  setMain(page("Chat projects", [helpLink("chat-projects"), add],
    el("p", { class: "muted", text: "A project gives its chats shared instructions and knowledge files. Only you can see your projects, unless you share one with a team." }),
    projects.length ? el("div", { class: "card-grid" }, projects.map(projectCard))
      : emptyState("folder", "No projects yet", "Group chats that share instructions and reference files."),
    shared.length ? el("h3", { text: "Shared with your teams" }) : null,
    shared.length ? el("div", { class: "card-grid" }, shared.map(projectCard)) : null));
});

route(/^#\/chat\/projects\/([^/]+)$/, async ([id]) => {
  const base = `/v1/chat/projects/${seg(id)}`;
  let { project, files, chats, access } = await api("GET", base);
  const mine = access === "owner";
  const editable = mine && canCreate();
  const limits = (await api("GET", "/v1/chat/settings")).project_limits;
  const filesBox = el("div", { class: "list" });
  const used = el("span", { class: "muted sm" });
  const fileInput = el("input", { type: "file", multiple: true, hidden: true, accept: ".txt,.md,.markdown,.csv,.tsv,.json,.yaml,.yml,.xml,.html,.css,.js,.ts,.go,.py,.java,.c,.h,.cpp,.rs,.rb,.php,.sh,.sql,.toml,.ini,.log,text/*" });
  const showFiles = () => {
    const total = files.reduce((n, f) => n + f.size, 0);
    used.textContent = `${files.length} of ${limits.max_files} files · ${fmtSize(total)} of ${fmtSize(limits.max_total_bytes)}`;
    filesBox.replaceChildren(...files.map((f) => el("div", { class: "row-link" }, icon("file"),
      el("div", { class: "row-main" }, el("div", { class: "row-title", text: f.name }), el("div", { class: "row-sub", text: `${fmtSize(f.size)} · added ${relTime(f.created_at)}` })),
      editable ? el("button", { type: "button", class: "icon-btn sm", title: "Remove", "aria-label": `Remove ${f.name}`, onclick: async () => {
        if (!await confirmDialog("Remove file", `Remove ${f.name} from the project?`, "Remove", true)) return;
        try { await api("DELETE", `${base}/files/${seg(f.id)}`); files = files.filter((x) => x.id !== f.id); showFiles(); } catch (e) { toast(errorText(e), "error"); }
      } }, icon("trash")) : null)));
    if (!files.length) filesBox.append(el("p", { class: "muted", text: editable ? "No files. Add text files (notes, docs, code) for the model to use in every chat here." : "No files." }));
  };
  fileInput.addEventListener("change", async () => {
    for (const f of [...fileInput.files]) {
      try {
        const added = await api("POST", `${base}/files?name=${seg(f.name.replace(/[\\/]/g, "_").slice(0, 200) || "file")}`, f);
        files.push(added);
        showFiles();
      } catch (e) { toast(`${f.name}: ${errorText(e)}`, "error"); }
    }
    fileInput.value = "";
  });
  showFiles();

  const info = el("div", { class: "card" });
  const showInfo = () => info.replaceChildren(
    el("h3", { text: "Instructions" }),
    project.instructions ? el("p", { class: "pre-wrap", text: project.instructions }) : el("p", { class: "muted", text: "No instructions." }));
  showInfo();
  const title = el("span", { text: project.name });
  const actions = [helpLink("chat-projects")];
  if (editable) {
    actions.push(
      el("button", { type: "button", class: "btn", title: "Share read-only with a team", onclick: () => shareDialog(base, { people: false, title: "Share project",
        text: "Teams you add can read this project's name, description, instructions and knowledge files. They can't change it, start chats in it or see your chats." }) },
      icon("share"), el("span", { text: "Share" })),
      el("button", { type: "button", class: "btn", onclick: async () => {
        const p = await editProject(project);
        if (p) { project = p; title.textContent = p.name; showInfo(); }
      } }, icon("edit"), el("span", { text: "Edit" })),
      el("button", { type: "button", class: "btn danger", onclick: async () => {
        if (!await confirmDialog("Delete project", `Delete "${project.name}" and its files? Its chats are kept, without the project.`, "Delete", true)) return;
        try { await api("DELETE", base); refreshRecents(); go("#/chat/projects"); } catch (e) { toast(errorText(e), "error"); }
      } }, icon("trash"), el("span", { text: "Delete" })),
      assistantsOn() ? el("button", { type: "button", class: "btn", title: "Make an assistant from this project's instructions and files", onclick: async () => {
        if (!await confirmDialog("Make an assistant", `Make an assistant from "${project.name}"? It gets a copy of the project's name, description, instructions and knowledge files; the project stays as it is.`, "Make assistant")) return;
        try { const a = await api("POST", "/v1/chat/assistants", { from_project: project.id }); go(`#/chat/assistants/${seg(a.id)}`); } catch (e) { toast(errorText(e), "error"); }
      } }, icon("sparkle"), el("span", { text: "Make assistant" })) : null,
      el("a", { href: `#/chat?project=${seg(project.id)}`, class: "btn primary" }, icon("plus"), el("span", { text: "New chat" })));
  }
  setMain(page("", actions,
    el("p", {}, el("a", { href: "#/chat/projects", text: "Chat projects" })),
    el("h1", { class: "page-title-inline" }, icon("folder"), title),
    project.description ? el("p", { class: "muted", text: project.description }) : null,
    mine ? null : el("p", { class: "muted sm" }, icon("users"), el("span", { text: " Shared with a team you're in. You can read it but not change it." })),
    info,
    el("div", { class: "section-head" }, el("h3", { text: "Knowledge files" }), used,
      editable ? el("button", { type: "button", class: "btn sm", onclick: () => fileInput.click() }, icon("upload"), el("span", { text: "Add files" })) : null, fileInput),
    filesBox,
    mine ? el("h3", { text: "Chats" }) : null,
    !mine ? null : chats.length ? el("div", { class: "list" }, chats.map((c) => el("a", { href: `#/chat/c/${seg(c.id)}`, class: "row-link" },
      el("div", { class: "row-main" }, el("div", { class: "row-title", text: c.title || "New chat" }), el("div", { class: "row-sub", text: relTime(c.updated_at) })))))
      : el("p", { class: "muted", text: "No chats in this project yet." })));
});
