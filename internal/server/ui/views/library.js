// Your library: saved prompts and files you reuse across sessions.
"use strict";

import { el, icon, api, seg, relTime, fmtSize, form, field, toast, errorText, modal, confirmDialog, emptyState, tabs, csrfToken, APIError } from "../lib.js";
import { state, route, setMain, page, go, canCreate, helpLink } from "../shell.js";

async function promptDialog(item) {
  return modal(item ? "Edit prompt" : "New saved prompt", (close) => form({}, async (f) => {
    const body = { name: f.elements.name.value.trim(), description: f.elements.desc.value.trim(), content: f.elements.content.value };
    close(item ? await api("PATCH", `/v1/library/${seg(item.id)}`, body) : await api("POST", "/v1/library/prompts", body));
  },
  field("Name", el("input", { name: "name", required: true, maxlength: 100, value: item ? item.name : "", autofocus: true })),
  field("Description", el("input", { name: "desc", maxlength: 500, value: item ? item.description : "" })),
  field("Prompt", el("textarea", { name: "content", rows: 10, required: true, maxlength: 100000, value: item ? item.content : "" })),
  el("div", { class: "actions" }, el("button", { type: "submit", class: "btn primary", text: "Save" }))), { wide: true });
}

async function pickSession() {
  const ss = await api("GET", "/v1/sessions?limit=100");
  return modal("Copy to which session?", (close) => ss.length ? el("div", { class: "pick-list" }, ss.map((s) =>
    el("button", { type: "button", class: "pick", onclick: () => close(s.id) }, el("strong", { text: s.title || "Untitled session" }), el("span", { class: "muted sm", text: relTime(s.updated_at) }))))
    : el("p", { class: "muted", text: "You have no sessions yet." }));
}

async function upload(files) {
  for (const f of files) {
    try {
      const res = await fetch(`/v1/library/files?name=${encodeURIComponent(f.name)}`, { method: "PUT", credentials: "same-origin", body: f,
        headers: { "X-CSRF-Token": csrfToken(), "Content-Type": "application/octet-stream", "Accept": "application/json" } });
      if (!res.ok) { let m = res.statusText; try { m = (await res.json()).error || m; } catch (_) { /* non-JSON */ } throw new APIError(res.status, m); }
      toast(`Saved ${f.name}`);
    } catch (e) { toast(`${f.name}: ${errorText(e)}`, "error"); }
  }
}

route(/^#\/library$/, async (_, q) => {
  const items = await api("GET", "/v1/library");
  const prompts = items.filter((i) => i.kind === "prompt");
  const files = items.filter((i) => i.kind === "file");
  const reload = (tab) => go(`#/library?tab=${tab}`);
  const remove = async (it, tab) => {
    if (!await confirmDialog("Delete", `Delete "${it.name}" from your library?`, "Delete", true)) return;
    try { await api("DELETE", `/v1/library/${seg(it.id)}`); reload(tab); } catch (e) { toast(errorText(e), "error"); }
  };

  const promptsTab = () => {
    const add = el("button", { type: "button", class: "btn primary", onclick: async () => { if (await promptDialog()) reload("prompts"); } }, icon("plus"), el("span", { text: "New prompt" }));
    if (!prompts.length) return emptyState("book", "No saved prompts", "Save prompts you use often, then insert them when you start or continue a session.", add);
    return el("div", {}, el("div", { class: "toolbar" }, el("div", { class: "grow" }), add),
      el("div", { class: "card-grid" }, prompts.map((p) => el("div", { class: "card" },
        el("h3", { text: p.name }),
        p.description ? el("p", { class: "muted", text: p.description }) : null,
        el("pre", { class: "prompt-preview", text: p.content.slice(0, 400) }),
        el("div", { class: "card-foot" },
          canCreate() ? el("button", { type: "button", class: "btn sm primary", onclick: () => { state.draft = { prompt: p.content }; go("#/new"); } }, icon("play"), el("span", { text: "Use" })) : null,
          el("button", { type: "button", class: "btn sm", onclick: async () => { if (await promptDialog(p)) reload("prompts"); } }, icon("edit"), el("span", { text: "Edit" })),
          el("button", { type: "button", class: "btn sm ghost", title: "Delete", "aria-label": `Delete ${p.name}`, onclick: () => remove(p, "prompts") }, icon("trash")))))));
  };

  const filesTab = () => {
    const picker = el("input", { type: "file", multiple: true, hidden: true, onchange: async () => { await upload([...picker.files]); reload("files"); } });
    const add = el("button", { type: "button", class: "btn primary", onclick: () => picker.click() }, icon("upload"), el("span", { text: "Upload files" }));
    if (!files.length) return el("div", {}, picker, emptyState("file", "No files", "Keep files you reuse, like datasets or config templates, and copy them into any session's workspace. You can also save files from a session's workspace.", add));
    return el("div", {}, picker, el("div", { class: "toolbar" }, el("div", { class: "grow" }), add),
      el("div", { class: "table-wrap" }, el("table", { class: "table" },
        el("thead", {}, el("tr", {}, ["Name", "Size", "Updated", ""].map((h) => el("th", { text: h })))),
        el("tbody", {}, files.map((f) => el("tr", {},
          el("td", {}, el("a", { href: `/v1/library/${seg(f.id)}/content`, download: f.name }, icon("file"), el("span", { text: f.name })), f.description ? el("div", { class: "muted sm", text: f.description }) : null),
          el("td", { text: fmtSize(f.size) }), el("td", { text: relTime(f.updated_at) }),
          el("td", { class: "right" },
            canCreate() ? el("button", { type: "button", class: "btn sm", onclick: async () => {
              const sid = await pickSession();
              if (!sid) return;
              try { const r = await api("POST", `/v1/library/${seg(f.id)}/copy-to-session`, { session_id: sid }); toast(`Copied to /workspace/${r.path}`); } catch (e) { toast(errorText(e), "error"); }
            } }, icon("copy"), el("span", { text: "Copy to session" })) : null,
            el("button", { type: "button", class: "btn sm ghost", title: "Delete", "aria-label": `Delete ${f.name}`, onclick: () => remove(f, "files") }, icon("trash")))))))));
  };

  setMain(page("Your library", [helpLink("library")],
    el("p", { class: "lead", text: "Your library is private to you. Administrators can't browse it." }),
    tabs([{ id: "prompts", label: `Prompts (${prompts.length})`, render: promptsTab }, { id: "files", label: `Files (${files.length})`, render: filesTab }], q.get("tab") || "prompts")));
});
