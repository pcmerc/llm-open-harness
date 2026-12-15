// Chat assistants: reusable setups for chats (instructions, knowledge
// files, a suggested or locked model, conversation starters, modes, and
// the MCP tools and skills they may use). Routes: #/chat/assistants and
// #/chat/assistants/{id}. The administrators' review tab is exported for
// the Administration page.
"use strict";

import { el, icon, api, seg, toast, errorText, modal, form, field, confirmDialog, relTime, fmtSize, fmtTime, emptyState, badge, linesToList, menu } from "../lib.js";
import { route, page, setMain, go, helpLink, state } from "../shell.js";
import { shareDialog } from "./session.js";

const plural = (n, one, many) => `${n} ${n === 1 ? one : many}`;

export const MODE_NAMES = { search: "Web search", analyze: "Analyze", image: "Image", research: "Research" };
const MODE_STATES = [["", "User's choice"], ["on", "On at the start"], ["off", "Off at the start"], ["hidden", "Not offered"]];

// The file types the server reads as knowledge: text and documents.
const KNOWLEDGE_ACCEPT = ".txt,.md,.markdown,.csv,.tsv,.json,.yaml,.yml,.xml,.html,.htm,.css,.js,.ts,.go,.py,.java,.c,.h,.cpp,.rs,.rb,.php,.sh,.sql,.toml,.ini,.log,"
  + ".pdf,.docx,.docm,.dotx,.doc,.xlsx,.xlsm,.xls,.pptx,.pptm,.ppt,.odt,.ods,.odp,.rtf,.epub,.eml,.msg,text/*";

const loadSettings = () => api("GET", "/v1/chat/settings").catch(() => ({}));
const loadModels = () => api("GET", "/v1/models").catch(() => []);

// reviewBadge shows where an assistant stands with organization sharing.
function reviewBadges(a) {
  const out = [];
  if (a.org) out.push(badge("Organization", "ok"));
  if (a.review === "pending") out.push(badge(a.org ? "Changes waiting for approval" : "Waiting for approval", "warn"));
  if (a.review === "rejected") out.push(badge(a.org ? "Changes not approved" : "Not approved", "bad"));
  return out;
}

const accessText = { owner: "", editor: "You co-edit it", team: "Shared with a team you're in", org: "Shared with the organization" };

const assistantCard = (a) => el("a", { href: `#/chat/assistants/${seg(a.id)}`, class: "card project-card" },
  el("div", { class: "card-title" }, icon("sparkle"), el("span", { text: a.spec.name })),
  a.spec.description ? el("p", { class: "muted", text: a.spec.description }) : null,
  el("div", { class: "row-badges" }, ...reviewBadges(a), a.access === "editor" ? badge("Co-editor") : null),
  el("div", { class: "muted sm", text: [a.access === "owner" ? "" : `By ${a.owner}`, `Updated ${relTime(a.updated_at)}`].filter(Boolean).join(" · ") }));

// editAssistant opens the editor for a new assistant (a null) or the
// version being edited of an existing one; it resolves to the saved
// assistant's detail, or undefined.
async function editAssistant(a, settings, models) {
  const sp = a ? (a.draft || a.spec) : { name: "", description: "", instructions: "", starters: [], model: "", model_locked: false, modes: {}, tools_all: true, tools: [], skills_all: true, skills: [] };
  let opts = { tools: [], skills: [], modes: [] };
  try { opts = await api("GET", "/v1/chat/assistants/options"); } catch (_) { /* offer none */ }
  const max = (settings.assistants && settings.assistants.max_starters) || 6;
  const modelSel = el("select", { name: "model" }, el("option", { value: "", text: "No preference (the user's model)" }),
    models.map((m) => el("option", { value: m.alias, text: m.alias })));
  if (sp.model && !models.some((m) => m.alias === sp.model)) modelSel.append(el("option", { value: sp.model, text: `${sp.model} (not available to you)` }));
  modelSel.value = sp.model || "";
  const lock = el("input", { type: "checkbox", name: "lock", checked: !!sp.model_locked });
  const syncLock = () => { lock.disabled = !modelSel.value; if (!modelSel.value) lock.checked = false; };
  modelSel.addEventListener("change", syncLock);
  syncLock();
  // Modes the server offers, and any the assistant already sets.
  const modeNames = [...new Set([...(opts.modes || []), ...Object.keys(sp.modes || {})])];
  const modeSels = modeNames.map((m) => {
    const s = el("select", { name: `mode-${m}`, "aria-label": MODE_NAMES[m] || m }, MODE_STATES.map(([v, t]) => el("option", { value: v, text: t })));
    s.value = (sp.modes && sp.modes[m]) || "";
    return { m, s };
  });
  // A list of names with an "all" switch: tools or skills.
  const picker = (label, allText, all, picked, list, hint) => {
    const allBox = el("input", { type: "checkbox", checked: !!all });
    const boxes = list.map((o) => ({ o, b: el("input", { type: "checkbox", checked: (picked || []).includes(o.name) }) }));
    // Names picked before that are no longer offered stay picked.
    for (const n of picked || []) if (!list.some((o) => o.name === n)) boxes.push({ o: { name: n, description: "No longer offered" }, b: el("input", { type: "checkbox", checked: true }) });
    const listBox = boxes.length ? el("div", { class: "check-list" }, boxes.map(({ o, b }) => el("label", { class: "check-row", title: o.description || "" }, b,
      el("span", { class: "mono sm", text: o.name }), o.description ? el("span", { class: "muted sm", text: o.description }) : null)))
      : el("p", { class: "muted sm", text: `No ${label === "MCP tools" ? label : label.toLowerCase()} are offered to you.` });
    const sync = () => { listBox.hidden = allBox.checked; };
    allBox.addEventListener("change", sync);
    sync();
    return { node: el("div", { class: "field" }, el("div", { class: "label", text: label }),
      el("label", { class: "check-row" }, allBox, el("span", { text: allText })),
      listBox,
      el("p", { class: "hint", text: hint })),
    value: () => ({ all: allBox.checked, names: boxes.filter(({ b }) => b.checked).map(({ o }) => o.name) }) };
  };
  const tools = picker("MCP tools", "All the MCP tools the user may use", sp.tools_all, sp.tools, opts.tools, "Tools from MCP servers enabled for Chat. Users still approve each tool call when the server asks for it.");
  const skills = picker("Skills", "All the skills the user may use", sp.skills_all, sp.skills, opts.skills, "Skills the model may load in these chats. Each user only gets the skills they may use themselves.");
  const title = a ? `Edit ${sp.name}` : "New assistant";
  return modal(title, (close) => form({ class: "assistant-form" }, async (f) => {
    const starters = linesToList(f.elements.starters.value);
    if (starters.length > max) { toast(`At most ${max} conversation starters`, "error"); return; }
    const t = tools.value(), k = skills.value();
    const body = { name: f.elements.name.value, description: f.elements.description.value, instructions: f.elements.instructions.value,
      starters, model: modelSel.value, model_locked: lock.checked,
      modes: Object.fromEntries(modeSels.filter(({ s }) => s.value).map(({ m, s }) => [m, s.value])),
      tools_all: t.all, tools: t.all ? [] : t.names, skills_all: k.all, skills: k.all ? [] : k.names };
    try {
      if (a) close(await api("PATCH", `/v1/chat/assistants/${seg(a.id)}`, body));
      else close(await api("POST", "/v1/chat/assistants", body));
    } catch (e) { toast(errorText(e), "error"); }
  },
  a && a.org ? el("p", { class: "notice", text: "This assistant is shared with the organization. Your changes wait for an administrator's approval; until then everyone keeps the approved version." }) : null,
  field("Name", el("input", { name: "name", value: sp.name, maxlength: 100, required: true, autofocus: true })),
  field("Description", el("input", { name: "description", value: sp.description, maxlength: 2000, placeholder: "What it helps with, shown to the people who use it" })),
  field("Instructions", el("textarea", { name: "instructions", value: sp.instructions, rows: 10, maxlength: 50000,
    placeholder: "How the model should work: its role, tone, format, what to do and not do." }),
  "Everyone who can use the assistant can read its instructions. Never put passwords or keys here."),
  field("Conversation starters", el("textarea", { name: "starters", value: (sp.starters || []).join("\n"), rows: 3, placeholder: "One per line" }),
    `Up to ${max}, shown as buttons on a new chat.`),
  el("div", { class: "field-row" }, field("Model", modelSel),
    el("label", { class: "check-row", title: "Users can't pick another model in its chats" }, lock, el("span", { text: "Always use this model" }))),
  modeSels.length ? el("div", { class: "field" }, el("div", { class: "label", text: "Modes" }),
    el("div", { class: "mode-grid" }, modeSels.map(({ m, s }) => el("label", { class: "mode-row" }, el("span", { text: MODE_NAMES[m] || m }), s))),
    el("p", { class: "hint", text: "Modes the server offers you. Not offered hides the button in this assistant's chats." })) : null,
  tools.node, skills.node,
  el("div", { class: "actions" }, el("button", { type: "submit", class: "btn primary", text: a ? "Save" : "Create" }))), { wide: true });
}

// editorsDialog lists and changes an assistant's co-editors (owner).
async function editorsDialog(base, max) {
  const list = el("ul", { class: "share-list" });
  const load = async () => {
    let eds;
    try { eds = await api("GET", `${base}/editors`); } catch (e) { list.replaceChildren(el("li", { class: "error", text: errorText(e) })); return; }
    if (!eds.length) { list.replaceChildren(el("li", { class: "muted sm", text: "No co-editors yet." })); return; }
    list.replaceChildren(...eds.map((x) => el("li", { class: "share-row" },
      el("span", { class: "avatar sm", text: (x.name || x.email || "?").slice(0, 1).toUpperCase() }),
      el("span", { class: "share-who" }, el("span", { text: x.name || x.email }), x.name ? el("span", { class: "muted sm", text: x.email }) : null),
      el("span", { class: "muted sm", text: `added ${relTime(x.created_at)}` }),
      el("button", { type: "button", class: "btn sm danger-ghost", text: "Remove", onclick: async () => {
        try { await api("DELETE", `${base}/editors/${seg(x.user_id)}`); load(); } catch (e) { toast(errorText(e), "error"); }
      } }))));
  };
  load();
  return modal("Co-editors", () => el("div", {},
    el("p", { class: "muted", text: `Co-editors change the assistant's instructions, settings and knowledge files, and read the files. Only you share it, publish it, add co-editors or delete it. Up to ${max}.` }),
    form({ class: "share-form" }, async (f) => {
      try { await api("POST", `${base}/editors`, { email: f.elements.email.value }); f.reset(); load(); } catch (e) { toast(errorText(e), "error"); }
    }, el("input", { name: "email", type: "email", required: true, placeholder: "Email address", "aria-label": "Email address" }),
    el("button", { type: "submit", class: "btn primary", text: "Add" })),
    list));
}

route(/^#\/chat\/assistants$/, async () => {
  const [mine, shared, org, settings, models] = await Promise.all([api("GET", "/v1/chat/assistants"), api("GET", "/v1/chat/assistants?scope=shared"),
    api("GET", "/v1/chat/assistants?scope=org"), loadSettings(), loadModels()]);
  const can = !!(settings.assistants && settings.assistants.can_create);
  const add = can ? el("button", { type: "button", class: "btn primary", onclick: async () => {
    const a = await editAssistant(null, settings, models);
    if (a) go(`#/chat/assistants/${seg(a.id)}`);
  } }, icon("plus"), el("span", { text: "New assistant" })) : null;
  const seen = new Set([...mine, ...shared].map((a) => a.id));
  const orgOnly = org.filter((a) => !seen.has(a.id));
  setMain(page("Assistants", [helpLink("chat-assistants"), add],
    el("p", { class: "muted", text: "An assistant starts chats with set instructions, knowledge files, a model and modes. Share yours with teams, or ask an administrator to publish one for everyone." }),
    el("h3", { text: "Yours" }),
    mine.length ? el("div", { class: "card-grid" }, mine.map(assistantCard))
      : emptyState("sparkle", "No assistants yet", can ? "Make one for a task you repeat, or turn a chat project into one." : "Your role can use assistants but not make them."),
    shared.length ? el("h3", { text: "Shared with your teams" }) : null,
    shared.length ? el("div", { class: "card-grid" }, shared.map(assistantCard)) : null,
    orgOnly.length ? el("h3", { text: "Organization" }) : null,
    orgOnly.length ? el("div", { class: "card-grid" }, orgOnly.map(assistantCard)) : null));
});

const modeLine = (sp) => {
  const parts = Object.keys(MODE_NAMES).filter((m) => sp.modes && sp.modes[m]).map((m) => `${MODE_NAMES[m]}: ${{ on: "on at the start", off: "off at the start", hidden: "not offered" }[sp.modes[m]]}`);
  return parts.length ? parts.join(" · ") : "The user's choice";
};
const namesLine = (all, names) => (all ? "All the user may use" : names && names.length ? names.join(", ") : "None");

// specCard shows one version of an assistant's settings.
function specCard(sp, heading) {
  return el("div", { class: "card" },
    heading ? el("h3", { text: heading }) : null,
    el("div", { class: "label sm", text: "Instructions" }),
    sp.instructions ? el("p", { class: "pre-wrap", text: sp.instructions }) : el("p", { class: "muted", text: "No instructions." }),
    el("dl", { class: "kv" },
      el("dt", { text: "Model" }), el("dd", { text: sp.model ? `${sp.model}${sp.model_locked ? " (always)" : " (suggested)"}` : "The user's model" }),
      el("dt", { text: "Modes" }), el("dd", { text: modeLine(sp) }),
      el("dt", { text: "MCP tools" }), el("dd", { text: namesLine(sp.tools_all, sp.tools) }),
      el("dt", { text: "Skills" }), el("dd", { text: namesLine(sp.skills_all, sp.skills) }),
      el("dt", { text: "Starters" }), el("dd", { text: sp.starters && sp.starters.length ? sp.starters.join(" · ") : "None" })));
}

const fileState = { added: "Added, waiting for approval", removed: "Removed, waiting for approval" };

route(/^#\/chat\/assistants\/([^/]+)$/, async ([id]) => {
  const base = `/v1/chat/assistants/${seg(id)}`;
  const [settings, models] = await Promise.all([loadSettings(), loadModels()]);
  let d = await api("GET", base);
  const content = el("div");
  const draw = () => {
    const a = d.assistant;
    const owner = a.access === "owner";
    const editable = (owner || a.access === "editor") && d.can_create;
    const files = a.files || [];
    const actions = [helpLink("chat-assistants"),
      el("a", { href: `#/chat?assistant=${seg(a.id)}`, class: "btn primary" }, icon("plus"), el("span", { text: "New chat" }))];
    if (editable) {
      actions.push(el("button", { type: "button", class: "btn", onclick: async () => {
        const x = await editAssistant(a, settings, models);
        if (x) { d = x; draw(); }
      } }, icon("edit"), el("span", { text: "Edit" })));
    }
    if (owner && d.can_create) {
      actions.push(el("button", { type: "button", class: "btn", title: "Share with teams, co-editors or the organization", "aria-haspopup": "menu", onclick: (ev) => {
        ev.stopPropagation();
        shareMenu(ev.currentTarget, a);
      } }, icon("share"), el("span", { text: "Share" })));
      actions.push(el("button", { type: "button", class: "btn danger", onclick: async () => {
        if (!await confirmDialog("Delete assistant", `Delete "${a.spec.name}" and its knowledge files? Chats started with it are kept and go on as plain chats.`, "Delete", true)) return;
        try { await api("DELETE", base); go("#/chat/assistants"); } catch (e) { toast(errorText(e), "error"); }
      } }, icon("trash"), el("span", { text: "Delete" })));
    }
    if (a.access === "editor") {
      actions.push(el("button", { type: "button", class: "btn danger-ghost", text: "Stop co-editing", onclick: async () => {
        if (!await confirmDialog("Stop co-editing", `Stop co-editing "${a.spec.name}"? You keep using it only if it is shared with you some other way.`, "Stop", true)) return;
        try { await api("DELETE", `${base}/editors/${seg(state.me.user.id)}`); go("#/chat/assistants"); } catch (e) { toast(errorText(e), "error"); }
      } }));
    }

    // Knowledge files: names for everyone; editors add, remove and read.
    const limits = d.limits || {};
    const draftFiles = files.filter((f) => f.state !== "removed");
    const used = `${draftFiles.length} of ${limits.max_files} files · ${fmtSize(draftFiles.reduce((n, f) => n + f.size, 0))} of ${fmtSize(limits.max_total_bytes)} of text`;
    const fileInput = el("input", { type: "file", multiple: true, hidden: true, accept: KNOWLEDGE_ACCEPT });
    fileInput.addEventListener("change", async () => {
      for (const f of [...fileInput.files]) {
        try { await api("POST", `${base}/files?name=${seg(f.name.replace(/[\\/]/g, "_").slice(0, 200) || "file")}`, f); } catch (e) { toast(`${f.name}: ${errorText(e)}`, "error"); }
      }
      fileInput.value = "";
      d = await api("GET", base);
      draw();
    });
    const fileRows = files.map((f) => el("div", { class: `row-link ${f.state === "removed" ? "struck" : ""}` }, icon("file"),
      el("div", { class: "row-main" }, el("div", { class: "row-title", text: f.name }),
        el("div", { class: "row-sub", text: [`${fmtSize(f.size)} of text`, `added ${relTime(f.created_at)}`, fileState[f.state] || ""].filter(Boolean).join(" · ") })),
      editable ? el("button", { type: "button", class: "icon-btn sm", title: "View text", "aria-label": `View ${f.name}`, onclick: async () => {
        try {
          const x = await api("GET", `${base}/files/${seg(f.id)}`);
          modal(f.name, () => el("pre", { class: "file-view", text: x.content }), { wide: true });
        } catch (e) { toast(errorText(e), "error"); }
      } }, icon("eye")) : null,
      editable && f.state !== "removed" ? el("button", { type: "button", class: "icon-btn sm", title: "Remove", "aria-label": `Remove ${f.name}`, onclick: async () => {
        if (!await confirmDialog("Remove file", `Remove ${f.name} from the assistant?`, "Remove", true)) return;
        try { await api("DELETE", `${base}/files/${seg(f.id)}`); d = await api("GET", base); draw(); } catch (e) { toast(errorText(e), "error"); }
      } }, icon("trash")) : null));

    // Where it stands with organization sharing.
    let status = null;
    if (a.access === "owner" || a.access === "editor") {
      if (a.review === "pending") {
        status = el("p", { class: "notice" }, el("span", { text: a.org ? "Your changes wait for an administrator's approval. Everyone uses the approved version until then. " : "Waiting for an administrator to approve sharing it with the organization. " }),
          a.org ? el("button", { type: "button", class: "btn sm", text: "Discard changes", onclick: discard }) : null);
      } else if (a.review === "rejected") {
        status = el("p", { class: "notice bad" }, el("span", { text: `${a.org ? "Your changes weren't approved" : "Sharing with the organization wasn't approved"}${a.review_note ? `: “${a.review_note}”` : "."} ` }),
          a.org ? el("button", { type: "button", class: "btn sm", text: "Discard changes", onclick: discard }) : null);
      }
    }
    const usage = el("div", { class: "muted sm" });
    if (a.access === "owner" || a.access === "editor") {
      api("GET", `${base}/usage`).then((u) => {
        usage.textContent = `Used in ${plural(u.chats, "chat", "chats")} by ${plural(u.people, "person", "people")} · ${plural(u.messages_30d, "message", "messages")} in the last 30 days${u.last_used ? ` · last used ${relTime(u.last_used)}` : ""}`;
      }).catch(() => {});
    }
    content.replaceChildren(page("", actions,
      el("p", {}, el("a", { href: "#/chat/assistants", text: "Assistants" })),
      el("h1", { class: "page-title-inline" }, icon("sparkle"), el("span", { text: a.spec.name })),
      el("div", { class: "row-badges" }, ...reviewBadges(a)),
      a.spec.description ? el("p", { class: "muted", text: a.spec.description }) : null,
      el("p", { class: "muted sm", text: [a.access === "owner" ? "Yours" : `By ${a.owner}`, accessText[a.access]].filter(Boolean).join(" · ") }),
      a.spec.model && !a.model_usable ? el("p", { class: "notice", text: `Its model, ${a.spec.model}, isn't available to you${a.spec.model_locked ? ", so you can't chat with it" : "; your chats use your own model"}.` }) : null,
      status, usage,
      specCard(a.spec, a.draft ? "Approved version" : ""),
      a.draft ? specCard(a.draft, "Changes waiting for approval") : null,
      el("div", { class: "section-head" }, el("h3", { text: "Knowledge files" }), editable ? el("span", { class: "muted sm", text: used }) : null,
        editable ? el("button", { type: "button", class: "btn sm", onclick: () => fileInput.click() }, icon("upload"), el("span", { text: "Add files" })) : null, fileInput),
      el("div", { class: "list" }, fileRows.length ? fileRows : [el("p", { class: "muted", text: editable ? "No files. Add text files or documents (PDF, Word, Excel, PowerPoint and more): their text is used in every chat with the assistant." : "No files." })]),
      editable ? null : el("p", { class: "muted sm", text: "You see the files' names; their contents reach the model in your chats, not this page." })));
  };
  const discard = async () => {
    if (!await confirmDialog("Discard changes", "Drop the changes waiting for approval? The approved version stays.", "Discard", true)) return;
    try { d = await api("DELETE", `${base}/draft`); draw(); } catch (e) { toast(errorText(e), "error"); }
  };
  const shareMenu = (anchor, a) => {
    const items = [
      { label: "Teams…", icon: "users", onclick: () => shareDialog(base, { people: false, title: "Share assistant",
        text: "People in the teams you add can start chats with this assistant and read its name, description, instructions and the names of its knowledge files. They can't change it or read the files themselves." }) },
      { label: "Co-editors…", icon: "edit", onclick: () => editorsDialog(base, (settings.assistants && settings.assistants.max_editors) || 10) },
      "-",
    ];
    if (a.org) {
      items.push({ label: "Stop sharing with the organization", icon: "x", danger: true, onclick: async () => {
        if (!await confirmDialog("Stop sharing with the organization", "People who only reach it through the organization lose it, also in their chats. Sharing it again needs a new approval. Changes waiting for approval apply now.", "Stop sharing", true)) return;
        try { d = await api("DELETE", `${base}/publish`); draw(); } catch (e) { toast(errorText(e), "error"); }
      } });
    } else if (a.review === "pending") {
      items.push({ label: "Withdraw the request", icon: "x", onclick: async () => {
        try { d = await api("DELETE", `${base}/publish`); draw(); } catch (e) { toast(errorText(e), "error"); }
      } });
    } else {
      items.push({ label: "Share with the organization…", icon: "globe", onclick: async () => {
        if (!await confirmDialog("Share with the organization", "An administrator reviews the assistant (its instructions, settings and knowledge files) before everyone can use it. Later changes are reviewed too.", "Ask for approval")) return;
        try { d = await api("POST", `${base}/publish`); draw(); toast("Sent for approval"); } catch (e) { toast(errorText(e), "error"); }
      } });
    }
    menu(anchor, items);
  };
  draw();
  setMain(content);
});

// ---------- administration ----------

// reviewDialog shows administrators what an approval would make live.
async function reviewDialog(id, reload) {
  const base = `/v1/admin/assistants/${seg(id)}`;
  let r;
  try { r = await api("GET", base); } catch (e) { toast(errorText(e), "error"); return; }
  const pending = r.review === "pending";
  const fileRows = (r.reviewed_files || []).map((f) => el("div", { class: "row-link" }, icon("file"),
    el("div", { class: "row-main" }, el("div", { class: "row-title", text: f.name }),
      el("div", { class: "row-sub", text: [`${fmtSize(f.size)} of text`, f.state === "added" ? "new" : ""].filter(Boolean).join(" · ") })),
    el("button", { type: "button", class: "icon-btn sm", title: "Read", "aria-label": `Read ${f.name}`, onclick: async () => {
      try {
        const x = await api("GET", `${base}/files/${seg(f.id)}`);
        modal(f.name, () => el("pre", { class: "file-view", text: x.content }), { wide: true });
      } catch (e) { toast(errorText(e), "error"); }
    } }, icon("eye"))));
  const removed = (r.live_files || []).filter((f) => !(r.reviewed_files || []).some((x) => x.id === f.id));
  await modal(`Review: ${r.reviewed.name}`, (close) => el("div", { class: "assistant-review" },
    el("p", { class: "muted", text: `Owner: ${r.owner} · ${r.org ? (pending ? "Shared with the organization; a change waits for approval" : "Shared with the organization") : "Asks to be shared with the organization"} · updated ${fmtTime(r.updated_at)}` }),
    r.usage ? el("p", { class: "muted sm", text: `Used in ${plural(r.usage.chats, "chat", "chats")} by ${plural(r.usage.people, "person", "people")} · ${plural(r.usage.messages_30d, "message", "messages")} in the last 30 days` }) : null,
    r.reviewed.description ? el("p", { text: r.reviewed.description }) : null,
    specCard(r.reviewed, pending && r.org ? "Proposed version" : ""),
    pending && r.org ? el("details", {}, el("summary", { text: "Approved version (live now)" }), specCard(r.live, "")) : null,
    el("h3", { text: "Knowledge files" }),
    el("div", { class: "list" }, fileRows.length ? fileRows : [el("p", { class: "muted", text: "No files." })]),
    removed.length ? el("p", { class: "muted sm", text: `Removed by this change: ${removed.map((f) => f.name).join(", ")}` }) : null,
    el("div", { class: "actions" },
      r.org ? el("button", { type: "button", class: "btn danger-ghost", text: "Stop sharing with the organization", onclick: async () => {
        if (!await confirmDialog("Stop sharing with the organization", "Everyone who only reaches it through the organization loses it. Changes waiting for approval are dropped; the owner keeps the approved version.", "Stop sharing", true)) return;
        try { await api("POST", `${base}/unpublish`); toast("No longer shared with the organization"); close(true); } catch (e) { toast(errorText(e), "error"); }
      } }) : null,
      pending ? el("button", { type: "button", class: "btn", text: "Reject…", onclick: async () => {
        const note = await modal("Reject", (c2) => form({}, async (f) => c2(f.elements.note.value),
          field("Note to the owner", el("textarea", { name: "note", rows: 3, maxlength: 2000, placeholder: "What to change (optional)" })),
          el("div", { class: "actions" }, el("button", { type: "submit", class: "btn primary", text: "Reject" }))));
        if (note === undefined) return;
        try { await api("POST", `${base}/reject`, { note }); toast("Rejected"); close(true); } catch (e) { toast(errorText(e), "error"); }
      } }) : null,
      pending ? el("button", { type: "button", class: "btn primary", text: "Approve", onclick: async () => {
        try { await api("POST", `${base}/approve`, { hash: r.hash }); toast("Approved"); close(true); } catch (e) { toast(errorText(e), "error"); }
      } }) : null)), { wide: true });
  reload();
}

// assistantsAdminTab is the Administration page's Assistants tab.
export function assistantsAdminTab() {
  const box = el("div");
  const rows = (list, empty) => (list.length ? el("div", { class: "list" }, list.map((a) => el("button", { type: "button", class: "row-link", onclick: () => reviewDialog(a.id, load) },
    icon("sparkle"), el("div", { class: "row-main" }, el("div", { class: "row-title", text: a.name }),
      el("div", { class: "row-sub", text: [`By ${a.owner}`, a.org && a.review === "pending" ? "Change to an organization assistant" : "", `updated ${relTime(a.updated_at)}`].filter(Boolean).join(" · ") })),
    icon("chevron")))) : el("p", { class: "muted", text: empty }));
  async function load() {
    let x;
    try { x = await api("GET", "/v1/admin/assistants"); } catch (e) { box.replaceChildren(el("p", { class: "error", text: errorText(e) })); return; }
    box.replaceChildren(el("h3", { text: `Waiting for approval (${x.pending.length})` }), rows(x.pending, "Nothing waits for approval."),
      el("h3", { text: `Shared with the organization (${x.org.length})` }), rows(x.org, "No assistant is shared with the organization."));
  }
  load();
  return el("div", {},
    el("p", { class: "muted" }, el("span", { text: "People ask to share assistants with everyone; you approve each one, and each later change, after reading it. Private and team assistants aren't shown here. " }), helpLink("assistants-admin", true)),
    box);
}
