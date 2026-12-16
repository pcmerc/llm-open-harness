// Chat: conversations with a model, separate from coding sessions. Routes:
// #/chat (new chat), #/chat/c/{id} (a chat) and #/chat/all (every chat).
//
// A chat's messages form a tree: editing a message or regenerating an
// answer adds a sibling, shown with < 2/3 > arrows. Model text is rendered
// with markdown() from lib.js, which builds every node with el().
"use strict";

import { el, fill, icon, api, seg, toast, errorText, modal, form, field, confirmDialog, menu, sendChecked, maskedNotice, DECLINED, relTime, fmtSize, markdown, extLink,
  copyText, streamPost, emptyState, effortName, debounce } from "../lib.js";
import { state, route, page, setMain, go, leftToggle, helpLink, refreshRecents, canCreate, setPref, budgetNotice, assistantsOn } from "../shell.js";
import { shareDialog } from "./session.js";
import { artifactPane, artifactCard, splitFences, KIND_NAMES } from "./artifacts.js";
import { contextButton } from "../context.js";
import { micButton, insertInto, speakButton, conversation, voiceOn, stopSpeaking } from "../voice.js";

const IMAGE_TYPES = ["image/png", "image/jpeg", "image/gif", "image/webp"];

// Documents (PDF, Office, OpenDocument, EPUB, email, web pages, text) are
// read on the server and work with every model; pictures need a model that
// can see them.
const depthName = (n) => n.charAt(0).toUpperCase() + n.slice(1);
const depthHint = (d) => `up to ${d.searches} searches and ${d.pages} pages, at most ${Math.round(d.timeout_seconds / 60)} minutes`;
const extOf = (name) => { const i = name.lastIndexOf("."); return i >= 0 ? name.slice(i).toLowerCase() : ""; };

// pending is a message to send once the new chat's page has opened.
let pending = null;

async function loadModels() {
  try { return await api("GET", "/v1/models"); } catch (_) { return []; }
}

async function loadSettings() {
  try { return await api("GET", "/v1/chat/settings"); } catch (_) { return { attachments: { max_bytes: 10 << 20, max_per_message: 5 }, max_message_chars: 100000 }; }
}

function greeting() {
  const h = new Date().getHours();
  const part = h < 5 ? "evening" : h < 12 ? "morning" : h < 18 ? "afternoon" : "evening";
  const full = state.me.user.name || "";
  const name = full.includes("@") ? "" : full.split(" ")[0];
  return `Good ${part}${name ? `, ${name}` : ""}`;
}

// ---------- composer ----------

// composer builds the message box with attachments and the model picker.
// opts: {models, settings, model, effort, search, image, analyze, research, assistant, onSend({text, attachments, model, effort, web_search, image, image_size, image_count, analyze, research}), onSearch, onStop, placeholder, extra}
// assistant (a chat assistant's settings) hides the modes it doesn't offer
// and fixes the model it always uses; the server enforces both.
function composer(opts) {
  const { models, settings } = opts;
  const asp = opts.assistant || null;
  const hidden = (m) => !!(asp && asp.modes && asp.modes[m] === "hidden");
  const locked = asp && asp.model_locked ? models.find((m) => m.alias === asp.model) : null;
  let model = locked || models.find((m) => m.alias === opts.model) || models[0];
  let effort = opts.effort || "";
  let busy = false;
  const atts = []; // {file, info, status: uploading|ready|error, node}
  const modelWatchers = [];

  const input = el("textarea", { class: "composer-input", rows: 1, maxlength: settings.max_message_chars || 100000,
    placeholder: opts.placeholder || "Message", "aria-label": "Message" });
  const grow = () => { input.style.height = "auto"; input.style.height = `${Math.min(input.scrollHeight, 260)}px`; };
  input.addEventListener("input", grow);
  const attRow = el("div", { class: "att-row" });
  const fileInput = el("input", { type: "file", multiple: true, hidden: true });
  const kinds = () => (model && model.attachments) || [];
  // The vision model reads pictures (and scanned PDFs) for models that can't.
  const viaVision = () => (model && model.read_by_vision) || [];
  const seesImages = () => kinds().includes("image") || viaVision().includes("image");
  const readsScans = () => kinds().includes("pdf") || viaVision().includes("pdf");
  const docTypes = settings.document_types || [];
  const accept = () => [...(seesImages() ? IMAGE_TYPES : []), ...docTypes];
  const canAttach = (f) => (IMAGE_TYPES.includes(f.type) ? seesImages() : docTypes.includes(extOf(f.name)) || f.type === "application/pdf");
  const attachBtn = el("button", { type: "button", class: "icon-btn", "aria-label": "Attach files", onclick: () => fileInput.click() }, icon("clip"));
  const sendBtn = el("button", { type: "submit", class: "send-btn", title: "Send (Enter)", "aria-label": "Send" }, icon("send"));
  const stopBtn = el("button", { type: "button", class: "send-btn stop", title: "Stop", "aria-label": "Stop", onclick: () => opts.onStop && opts.onStop() }, icon("stop"));
  const modelSel = el("select", { class: "chip-select", "aria-label": "Model" },
    models.map((m) => el("option", { value: m.alias, text: m.alias })));
  const effortSel = el("select", { class: "chip-select", "aria-label": "Effort" });
  // Web search is off unless the user turns it on; the choice is remembered.
  const searchOK = !!settings.web_search && !hidden("search");
  let search = !!(searchOK && opts.search);
  const searchBtn = searchOK ? el("button", { type: "button", class: "chip-toggle", "aria-pressed": String(search),
    title: `Search the web with ${settings.web_search} when a message needs it. Your question (not the chat) is sent to the search service.`,
    onclick: () => {
      search = !search;
      searchBtn.setAttribute("aria-pressed", String(search));
      if (opts.onSearch) opts.onSearch(search);
    } }, icon("globe"), el("span", { text: "Search" })) : null;

  // Image: the message goes straight to the image model as its prompt.
  const img = settings.images && settings.images.enabled && !hidden("image") ? settings.images : null;
  let imageMode = !!(img && opts.image);
  const imageBlocked = () => !!(img && img.not_for_local && model && model.local);
  const sizeSel = img && img.sizes.length > 1 ? el("select", { class: "chip-select", "aria-label": "Image size", title: "Image size" },
    img.sizes.map((s) => el("option", { value: s, text: s.replace("x", " × ") }))) : null;
  const countSel = img && img.max_images > 1 ? el("select", { class: "chip-select", "aria-label": "Number of images", title: "Number of images" },
    Array.from({ length: img.max_images }, (_, i) => el("option", { value: String(i + 1), text: i ? `${i + 1} images` : "1 image" }))) : null;
  if (sizeSel && opts.imageSize) sizeSel.value = opts.imageSize;
  if (countSel && opts.imageCount) countSel.value = String(opts.imageCount);
  const imageBtn = img ? el("button", { type: "button", class: "chip-toggle", "aria-pressed": "false", onclick: () => {
    imageMode = !imageMode;
    if (imageMode) { analyzeMode = false; researchMode = false; }
    refreshTools();
    input.focus();
  } }, icon("image"), el("span", { text: "Image" })) : null;

  // Analyze: the model runs Python on the chat's files in the sandbox.
  const code = settings.code && settings.code.enabled && !hidden("analyze") ? settings.code : null;
  let analyzeMode = !!(code && opts.analyze);
  const analyzeBtn = code ? el("button", { type: "button", class: "chip-toggle", "aria-pressed": "false", onclick: () => {
    analyzeMode = !analyzeMode;
    if (analyzeMode) { imageMode = false; researchMode = false; }
    refreshTools();
    input.focus();
  } }, icon("chart"), el("span", { text: "Analyze" })) : null;

  // Research: the model drafts a research plan to edit and start; then the
  // app searches, reads and has the model write a report with sources.
  const rs = settings.research && settings.research.enabled && !hidden("research") ? settings.research : null;
  let researchMode = !!(rs && opts.research);
  const depthSel = rs ? el("select", { class: "chip-select", "aria-label": "Research depth", title: "How far the research goes" },
    rs.depths.map((d) => el("option", { value: d.name, text: depthName(d.name), title: depthHint(d) }))) : null;
  if (depthSel) depthSel.value = rs.depths.some((d) => d.name === opts.research) ? opts.research : rs.default;
  const researchBtn = rs ? el("button", { type: "button", class: "chip-toggle", "aria-pressed": "false", onclick: () => {
    researchMode = !researchMode;
    if (researchMode) { imageMode = false; analyzeMode = false; }
    refreshTools();
    input.focus();
  } }, icon("compass"), el("span", { text: "Research" })) : null;

  const refreshTools = () => {
    const a = accept();
    fileInput.setAttribute("accept", a.join(","));
    if (imageBtn) {
      if (imageBlocked()) imageMode = false;
      imageBtn.disabled = imageBlocked();
      imageBtn.setAttribute("aria-pressed", String(imageMode));
      imageBtn.title = imageBlocked() ? "Image generation uses a cloud model, which isn't used with local models"
        : `Make a picture: the message goes to ${img.model || "the image model"} as its description`;
      if (sizeSel) sizeSel.hidden = !imageMode;
      if (countSel) countSel.hidden = !imageMode;
      input.maxLength = imageMode ? img.max_chars : settings.max_message_chars || 100000;
    }
    input.placeholder = imageMode ? "Describe the image to make" : researchMode ? "What should be researched?" : opts.placeholder || "Message";
    if (searchBtn) searchBtn.hidden = imageMode || researchMode;
    if (researchBtn) {
      researchBtn.setAttribute("aria-pressed", String(researchMode));
      researchBtn.title = "Research: the model plans searches for you to check, then reads many web pages and this chat's files and writes a report with sources";
      depthSel.hidden = !researchMode;
      const d = rs.depths.find((x) => x.name === depthSel.value);
      if (d) depthSel.title = `Depth: ${depthHint(d)}`;
    }
    if (analyzeBtn) {
      analyzeBtn.setAttribute("aria-pressed", String(analyzeMode));
      analyzeBtn.title = "Analyze: the model runs Python on this chat's files (in a sandbox with no network) to calculate and make charts and files"
        + (code.approval === "always" ? ". You approve each run." : "");
    }
    attachBtn.disabled = !a.length || busy || imageMode;
    attachBtn.title = !seesImages() ? "Attach documents (this model can't see images)"
      : kinds().includes("image") ? "Attach images or documents" : "Attach images or documents (a vision model describes images for this model)";
    effortSel.replaceChildren(el("option", { value: "", text: "Default effort" }), ...((model && model.efforts) || []).map((e) => el("option", { value: e, text: effortName(e) })));
    effortSel.value = model && model.efforts && model.efforts.includes(effort) ? effort : "";
    effortSel.hidden = !(model && model.efforts && model.efforts.length);
    sendBtn.hidden = busy;
    stopBtn.hidden = !busy;
    if (mic) mic.refresh();
    for (const x of atts) {
      const scan = !!x.info && x.info.media_type === "application/pdf" && !x.info.read;
      x.node.classList.toggle("bad", !!x.info && ((IMAGE_TYPES.includes(x.info.media_type) && !seesImages()) || (scan && !readsScans())));
    }
  };
  if (model) modelSel.value = model.alias;
  if (locked) {
    modelSel.disabled = true;
    modelSel.title = `${asp.name} always uses ${locked.alias}`;
  }
  modelSel.addEventListener("change", () => {
    model = models.find((m) => m.alias === modelSel.value);
    refreshTools();
    if (opts.onModel) opts.onModel(model.alias);
    for (const fn of modelWatchers) fn();
  });
  effortSel.addEventListener("change", () => { effort = effortSel.value; });
  if (depthSel) depthSel.addEventListener("change", refreshTools);

  const addFiles = async (files) => {
    for (const f of files) {
      const max = settings.attachments.max_per_message;
      if (atts.length >= max) { toast(`At most ${max} files per message`, "error"); break; }
      if (f.size > settings.attachments.max_bytes) { toast(`${f.name} is larger than ${fmtSize(settings.attachments.max_bytes)}`, "error"); continue; }
      if (!canAttach(f)) {
        toast(IMAGE_TYPES.includes(f.type) ? `${model ? model.alias : "This model"} can't see images` : `${f.name} isn't a kind of file chat can read`, "error");
        continue;
      }
      const x = { file: f, info: null, status: "uploading" };
      const rm = el("button", { type: "button", class: "icon-btn sm", title: "Remove", "aria-label": `Remove ${f.name}`, onclick: async () => {
        atts.splice(atts.indexOf(x), 1);
        x.node.remove();
        if (x.info) api("DELETE", `/v1/chat/attachments/${seg(x.info.id)}`).catch(() => {});
      } }, icon("x"));
      x.node = el("div", { class: "att-chip uploading" }, icon(IMAGE_TYPES.includes(f.type) ? "layers" : "file"),
        el("span", { class: "att-name", text: f.name }), el("span", { class: "muted sm", text: fmtSize(f.size) }), rm);
      atts.push(x);
      attRow.append(x.node);
      try {
        x.info = await api("POST", `/v1/chat/attachments?name=${seg(f.name.replace(/[\\/]/g, "_").slice(0, 200) || "file")}`, f);
        x.status = "ready";
        x.node.classList.remove("uploading");
        if (x.info.media_type === "application/pdf" && !x.info.read) {
          x.node.querySelector(".muted").textContent = `${fmtSize(f.size)} · no text found`;
          x.node.title = "No text was found (it may be scanned pages). Models that read PDFs, or the vision model, can still read it.";
        }
        refreshTools();
      } catch (e) {
        x.status = "error";
        x.node.classList.replace("uploading", "bad");
        toast(`${f.name}: ${errorText(e)}`, "error");
      }
    }
  };
  fileInput.addEventListener("change", () => { addFiles([...fileInput.files]); fileInput.value = ""; });

  const budget = budgetNotice();
  // submit sends what is in the box; false when it wasn't sent.
  const submit = async () => {
    if (busy) return false;
    const text = input.value;
    if (!text.trim() && !atts.length) return false;
    if (atts.some((x) => x.status === "uploading")) { toast("Wait for the files to upload"); return false; }
    if (atts.some((x) => x.status === "error")) { toast("Remove the files that failed to upload", "error"); return false; }
    const msg = { text, attachments: atts.map((x) => x.info.id), model: model && model.alias, effort, web_search: search };
    if (imageMode) {
      if (atts.length) { toast("The image model takes text only: remove the files", "error"); return false; }
      if (!text.trim()) return false;
      Object.assign(msg, { web_search: false, image: true, image_size: sizeSel ? sizeSel.value : "", image_count: countSel ? Number(countSel.value) : 0 });
    } else if (analyzeMode) {
      msg.analyze = true;
    } else if (researchMode) {
      Object.assign(msg, { web_search: false, research: depthSel.value });
    }
    const ok = await opts.onSend(msg);
    budget.refresh();
    if (ok !== false) {
      input.value = "";
      grow();
      atts.splice(0);
      attRow.replaceChildren();
    }
    return ok !== false;
  };
  // Voice input: the words land in the box to be checked before sending.
  const mic = micButton({ model: () => model && model.alias, local: () => !!(model && model.local), insert: (t) => insertInto(input, t), disabled: () => busy });
  const f = el("form", { class: "composer chat-composer", onsubmit: (ev) => { ev.preventDefault(); submit(); } },
  budget.node,
  el("div", { class: "composer-box" }, attRow, input,
    el("div", { class: "composer-bar" },
      el("div", { class: "composer-tools" }, attachBtn, fileInput, mic.node, searchBtn, researchBtn, depthSel, analyzeBtn, imageBtn, sizeSel, countSel, modelSel, effortSel, opts.extra || null),
      el("div", { class: "composer-tools" }, stopBtn, sendBtn))));
  input.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !e.shiftKey && !e.isComposing) { e.preventDefault(); f.requestSubmit(); }
  });
  input.addEventListener("paste", (e) => {
    const files = [...(e.clipboardData ? e.clipboardData.files : [])];
    if (files.length) { e.preventDefault(); addFiles(files); }
  });
  f.addEventListener("dragover", (e) => { e.preventDefault(); f.classList.add("drop"); });
  f.addEventListener("dragleave", () => f.classList.remove("drop"));
  f.addEventListener("drop", (e) => { e.preventDefault(); f.classList.remove("drop"); addFiles([...e.dataTransfer.files]); });
  refreshTools();
  return {
    node: f,
    focus: () => input.focus(),
    setText: (t) => { input.value = t; grow(); },
    setBusy: (b) => { busy = b; refreshTools(); },
    // send sends text as if typed (hands-free).
    send: (t) => { input.value = t; grow(); return submit(); },
    stopVoice: () => mic.stop(),
    onModelChange: (fn) => modelWatchers.push(fn),
    model: () => model && model.alias,
    local: () => !!(model && model.local),
    search: () => search,
    image: () => imageMode,
    analyze: () => analyzeMode,
    // The research depth picked, or "" when Research is off.
    research: () => (researchMode ? depthSel.value : ""),
    // The size and number of pictures picked next to the Image button.
    imageOpts: () => ({ image_size: sizeSel ? sizeSel.value : "", image_count: countSel ? Number(countSel.value) : 0 }),
  };
}


// ---------- new chat ----------

// startModes are the modes a chat with an assistant starts with: those it
// turns on (one of Research, Analyze and Image), and web search as it
// says, else as the user left it.
function startModes(asp, prefSearch) {
  const m = (asp && asp.modes) || {};
  const out = { search: m.search === "on" ? true : m.search === "off" || m.search === "hidden" ? false : !!prefSearch };
  if (m.research === "on") out.research = "default";
  else if (m.analyze === "on") out.analyze = true;
  else if (m.image === "on") out.image = true;
  return out;
}

// assistantChoices lists the assistants a user can start chats with.
async function assistantChoices() {
  if (!assistantsOn()) return [];
  const lists = await Promise.all(["", "?scope=shared", "?scope=org"].map((q) => api("GET", `/v1/chat/assistants${q}`).catch(() => [])));
  const seen = new Set();
  return lists.flat().filter((a) => !seen.has(a.id) && seen.add(a.id));
}

route(/^#\/chat$/, async (_, q) => {
  const assistantId = q.get("assistant") || "";
  const [models, settings, projects, choices, detail] = await Promise.all([loadModels(), loadSettings(), api("GET", "/v1/chat/projects").catch(() => []),
    assistantChoices(), assistantId ? api("GET", `/v1/chat/assistants/${seg(assistantId)}`).catch((e) => { toast(errorText(e), "error"); return null; }) : null]);
  const asst = detail ? detail.assistant : null;
  const asp = asst ? asst.spec : null;
  let projectId = q.get("project") || "";
  if (projectId && !projects.some((p) => p.id === projectId)) projectId = "";
  const projectSel = el("select", { class: "chip-select", "aria-label": "Project" },
    el("option", { value: "", text: "No project" }), projects.map((p) => el("option", { value: p.id, text: p.name })));
  projectSel.value = projectId;
  const lastModel = (state.prefs.chat && state.prefs.chat.model) || "";
  const hfSlot = el("span", { class: "hf-slot" });
  let hf = null;
  const start = startModes(asp, state.prefs.chat && state.prefs.chat.search);
  const box = composer({ models, settings, model: asp && asst.model_usable ? asp.model : lastModel, assistant: asp,
    placeholder: asp ? `Message ${asp.name}` : "How can I help you today?", extra: hfSlot, ...start,
    // An assistant's choice of model isn't remembered as the user's own.
    onModel: (m) => { if (!asp) setPref("chat", { ...(state.prefs.chat || {}), model: m }); },
    onSearch: (on) => { if (!asp) setPref("chat", { ...(state.prefs.chat || {}), search: on }); },
    onSend: async (msg) => {
      if (!canCreate()) return false;
      try {
        const body = { project_id: projectSel.value, model: msg.model || "" };
        if (asst) body.assistant_id = asst.id;
        const c = await api("POST", "/v1/chats", body);
        pending = { chatId: c.id, body: { ...msg, parent_id: "" } };
        if (hf) hf.carry(); // hands-free goes on in the new chat
        go(`#/chat/c/${seg(c.id)}`);
        return true;
      } catch (e) { toast(errorText(e), "error"); return false; }
    } });
  if (voiceOn() && canCreate()) {
    hf = conversation({ model: box.model, local: box.local, submit: (t) => box.send(t), answer: () => "" });
    hfSlot.append(hf.node);
    box.onModelChange(() => hf.refresh());
  }
  const proj = projects.find((p) => p.id === projectId);
  // The assistant picker: picking one opens a new chat with it.
  let assistantSel = null;
  if (choices.length || asst) {
    assistantSel = el("select", { class: "chip-select", "aria-label": "Assistant" },
      el("option", { value: "", text: "No assistant" }), choices.map((a) => el("option", { value: a.id, text: a.spec.name })));
    if (asst && !choices.some((a) => a.id === asst.id)) assistantSel.append(el("option", { value: asst.id, text: asp.name }));
    assistantSel.value = asst ? asst.id : "";
    assistantSel.addEventListener("change", () => {
      const p = new URLSearchParams();
      if (assistantSel.value) p.set("assistant", assistantSel.value);
      if (projectSel.value) p.set("project", projectSel.value);
      go(`#/chat${p.toString() ? `?${p}` : ""}`);
    });
  }
  const starters = asp && asp.starters && asp.starters.length && canCreate()
    ? el("div", { class: "starters" }, asp.starters.map((t) => el("button", { type: "button", class: "chip", text: t, onclick: () => box.send(t) }))) : null;
  const hero = asp
    ? el("div", { class: "assistant-hero" },
      el("h1", { class: "chat-greeting" }, el("span", { class: "logo" }, icon("sparkle")), el("span", { text: asp.name })),
      asp.description ? el("p", { class: "muted", text: asp.description }) : null,
      el("p", { class: "muted sm" }, el("a", { href: `#/chat/assistants/${seg(asst.id)}`, text: "About this assistant" }),
        el("span", { text: asst.access === "owner" ? "" : ` · by ${asst.owner}` })),
      asp.model_locked && !asst.model_usable ? el("p", { class: "error", text: `${asp.name} uses ${asp.model}, which isn't available to you.` }) : null)
    : el("h1", { class: "chat-greeting" }, el("span", { class: "logo" }, icon("sparkle")), el("span", { text: greeting() }));
  setMain(page("", [helpLink(asp ? "chat-assistants" : "chat")],
    el("div", { class: "chat-hero" },
      hero,
      proj ? el("p", { class: "muted" }, "In project ", el("a", { href: `#/chat/projects/${seg(proj.id)}`, text: proj.name })) : null,
      canCreate() ? box.node : el("p", { class: "muted", text: "Your role can read chats but not start them." }),
      starters,
      el("div", { class: "composer-chips" }, el("span", { class: "chip static" }, icon("folder"), projectSel),
        assistantSel ? el("span", { class: "chip static" }, icon("sparkle"), assistantSel) : null),
      models.length ? null : el("p", { class: "error", text: "No model is available to you. Ask an administrator." }))));
  state.cleanup.push(() => { box.stopVoice(); if (hf) hf.stop(); });
  box.focus();
});

// ---------- one chat ----------

// thread works out the branch shown: the path from the root to the leaf,
// and each message's siblings (its other versions).
function thread(messages, leaf) {
  const byId = new Map(messages.map((m) => [m.id, m]));
  const kids = new Map();
  for (const m of messages) {
    if (!kids.has(m.parent_id)) kids.set(m.parent_id, []);
    kids.get(m.parent_id).push(m);
  }
  let cur = byId.get(leaf);
  if (!cur && messages.length) {
    cur = messages[0];
    while (kids.has(cur.id)) { const k = kids.get(cur.id); cur = k[k.length - 1]; }
  }
  const path = [];
  for (let n = 0; cur && n <= messages.length; n++) { path.unshift(cur); cur = byId.get(cur.parent_id); }
  const siblings = (m) => (kids.get(m.parent_id) || []).filter((x) => x.role === m.role);
  return { path, siblings };
}

// leafFrom is the end of the newest branch below message id.
function leafFrom(messages, id) {
  let cur = messages.find((m) => m.id === id);
  if (!cur) return "";
  for (let n = 0; n <= messages.length; n++) {
    const kids = messages.filter((m) => m.parent_id === cur.id);
    if (!kids.length) break;
    cur = kids[kids.length - 1];
  }
  return cur.id;
}

function messageText(m) {
  return m.parts.filter((p) => p.type === "text").map((p) => p.text).join("\n\n");
}

const hostOf = (u) => { try { return new URL(u).host; } catch (_) { return u; } };

route(/^#\/chat\/c\/([^/]+)$/, async ([id], q) => {
  const base = `/v1/chats/${seg(id)}`;
  const [detail, models, settings] = await Promise.all([api("GET", base), loadModels(), loadSettings()]);
  // Pending MCP approvals show on their tool calls, also when the answer
  // runs in another tab and only the stored message is loaded here.
  const withApprovals = (d) => {
    for (const a of d.approvals || []) {
      const m = d.messages.find((x) => x.id === a.message_id);
      if (!m) continue;
      const part = { type: "tool", tool_id: a.tool_use_id, name: a.tool, content: a.subject, status: "approval", approval_id: a.id };
      const i = m.parts.findIndex((x) => x.type === "tool" && x.tool_id === a.tool_use_id);
      if (i >= 0) m.parts[i] = { ...m.parts[i], status: "approval", approval_id: a.id }; else m.parts.push(part);
    }
    return d.messages;
  };
  let chat = detail.chat;
  let messages = withApprovals(detail);
  let artifacts = detail.artifacts || [];
  const apply = (d) => { chat = d.chat; messages = withApprovals(d); artifacts = d.artifacts || []; pane.set(artifacts); };
  // Someone else's chat shared with this user: read-only. Branch arrows
  // only change what this page shows, never the owner's chat.
  const shared = detail.access === "shared";
  const canWrite = () => canCreate() && !shared;
  // The chat's assistant, while the user can still use it.
  let asst = null;
  if (chat.assistant_id && !shared && assistantsOn()) {
    try { asst = (await api("GET", `/v1/chat/assistants/${seg(chat.assistant_id)}`)).assistant; } catch (_) { /* gone or no longer shared */ }
  }
  // ?m= (from search) shows the branch holding that message.
  const focusId = q.get("m");
  if (focusId && messages.some((m) => m.id === focusId)) chat.current_leaf = leafFrom(messages, focusId);
  // Artifacts open in a pane beside the thread.
  const pageNode = el("div", { class: "session chat-page" });
  const pane = artifactPane({ base, canWrite: () => canWrite() && !streaming && !chat.running,
    onChanged: async () => { try { apply(await api("GET", base)); draw(); } catch (e) { toast(errorText(e), "error"); } },
    onClose: () => pageNode.classList.remove("with-artifact") });
  pane.set(detail.artifacts);
  const openArtifact = (aid, version) => { pageNode.classList.add("with-artifact"); pane.open(aid, version); };
  let streaming = false; // this page is writing an answer
  let liveId = null;
  let alive = true;

  const titleEl = el("span", { class: "session-title", title: "Rename (double-click)" });
  const projectEl = el("span", { class: "chat-project" });
  const setTitle = () => {
    titleEl.textContent = chat.title || "New chat";
    document.title = `${chat.title || "New chat"} · Open Harness`;
  };
  setTitle();
  const showProject = async () => {
    projectEl.replaceChildren();
    if (asst) projectEl.append(el("a", { href: `#/chat/assistants/${seg(asst.id)}`, class: "crumb", title: "This chat's assistant" }, icon("sparkle"), el("span", { text: asst.spec.name })), el("span", { class: "crumb", text: "/" }));
    else if (chat.assistant_id && !shared && assistantsOn()) projectEl.append(el("span", { class: "crumb muted", title: "The assistant this chat started with was deleted or is no longer shared with you" }, icon("sparkle"), el("span", { text: "Assistant unavailable" })), el("span", { class: "crumb", text: "/" }));
    if (!chat.project_id || shared) return;
    try {
      const p = (await api("GET", `/v1/chat/projects/${seg(chat.project_id)}`)).project;
      projectEl.append(el("a", { href: `#/chat/projects/${seg(p.id)}`, class: "crumb" }, icon("folder"), el("span", { text: p.name })), el("span", { class: "crumb", text: "/" }));
    } catch (_) { /* project gone */ }
  };
  showProject();

  const rename = async () => {
    if (!canWrite()) return;
    const t = await modal("Rename chat", (close) => form({}, async (f) => close(f.elements.t.value),
      field("Title", el("input", { name: "t", value: chat.title || "", maxlength: 120, autofocus: true })),
      el("div", { class: "actions" }, el("button", { type: "submit", class: "btn primary", text: "Save" }))));
    if (t === undefined) return;
    try { chat = await api("PATCH", base, { title: t }); setTitle(); refreshRecents(); } catch (e) { toast(errorText(e), "error"); }
  };
  titleEl.addEventListener("dblclick", rename);
  const moveToProject = async () => {
    const projects = await api("GET", "/v1/chat/projects");
    const pid = await modal("Move to project", (close) => {
      const sel = el("select", { name: "p" }, el("option", { value: "", text: "No project" }), projects.map((p) => el("option", { value: p.id, text: p.name })));
      sel.value = chat.project_id || "";
      return form({}, async () => close(sel.value), field("Project", sel),
        el("p", { class: "hint", text: "The project's instructions and files are used from the next answer on." }),
        el("div", { class: "actions" }, el("button", { type: "submit", class: "btn primary", text: "Move" })));
    });
    if (pid === undefined) return;
    try { chat = await api("PATCH", base, { project_id: pid }); showProject(); } catch (e) { toast(errorText(e), "error"); }
  };
  const share = () => shareDialog(base, { title: "Share chat",
    text: "People and teams you add can read this chat: every version of its messages, the files attached to it, and the pages, searches and memories it used. They can't write in it, change it or see your other chats, projects or memories." });
  const leave = async () => {
    if (!await confirmDialog("Leave shared chat", "Remove this chat from your list? You'll need to be shared it again to read it.", "Leave", true)) return;
    try { await api("DELETE", `${base}/shares/${seg(state.me.user.id)}`); refreshRecents(); go("#/chat"); } catch (e) { toast(errorText(e), "error"); }
  };
  const artsBtn = el("button", { type: "button", class: "btn sm", title: "This chat's artifacts", "aria-haspopup": "menu" });
  const showArtsBtn = () => {
    artsBtn.hidden = !artifacts.length;
    artsBtn.replaceChildren(icon("layers"), el("span", { text: `Artifacts (${artifacts.length})` }));
  };
  artsBtn.addEventListener("click", (ev) => {
    ev.stopPropagation();
    menu(artsBtn, [...artifacts].sort((a, b) => (a.updated_at < b.updated_at ? 1 : -1))
      .map((a) => ({ label: `${a.title} (${KIND_NAMES[a.kind] || a.kind})`, icon: "file", onclick: () => openArtifact(a.id, pane.latest(a.id, new Set(thread(messages, chat.current_leaf).path.map((m) => m.id)))) })));
  });
  const moreBtn = el("button", { type: "button", class: "icon-btn", hidden: !canWrite() && !shared, title: "Chat options", "aria-label": "Chat options", "aria-haspopup": "menu" }, icon("more"));
  moreBtn.addEventListener("click", (ev) => {
    ev.stopPropagation();
    if (shared) { menu(moreBtn, [{ label: "Leave shared chat", icon: "logout", danger: true, onclick: leave }]); return; }
    const items = [{ label: "Rename", icon: "edit", onclick: rename }, { label: "Move to project", icon: "folder", onclick: moveToProject },
      { label: "Share", icon: "share", onclick: share },
      "-", { label: "Delete", icon: "trash", danger: true, onclick: async () => {
        if (!await confirmDialog("Delete chat", `Delete "${chat.title || "New chat"}" and its messages? This can't be undone.`, "Delete", true)) return;
        try { await api("DELETE", base); refreshRecents(); go("#/chat"); } catch (e) { toast(errorText(e), "error"); }
      } }];
    if (canWrite()) menu(moreBtn, items);
  });

  const list = el("div", { class: "chat-thread", role: "log", "aria-live": "polite", "aria-relevant": "additions" });
  const scroller = el("div", { class: "scroller" }, list);
  const atBottom = () => scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight < 120;
  const nodes = new Map();

  // The context popover sits by the model picker; it estimates for the
  // model picked there. Only the owner sees it (it reads the whole chat).
  const ctxSlot = el("span", { class: "ctx-slot" });
  const hfSlot = el("span", { class: "hf-slot" });
  const box = composer({ models, settings, model: chat.model, placeholder: "Reply…", extra: [ctxSlot, hfSlot], assistant: asst ? asst.spec : null,
    // A chat started with Image on stays in Image mode.
    image: !!(pending && pending.chatId === id && pending.body.image),
    imageSize: pending && pending.chatId === id ? pending.body.image_size : "",
    imageCount: pending && pending.chatId === id ? pending.body.image_count : 0,
    // So do Analyze and Research.
    analyze: !!(pending && pending.chatId === id && pending.body.analyze),
    research: pending && pending.chatId === id ? pending.body.research || "" : "",
    search: state.prefs.chat && state.prefs.chat.search,
    onModel: (m) => { setPref("chat", { ...(state.prefs.chat || {}), model: m }); if (ctxBtn) ctxBtn.refresh(); },
    onSearch: (on) => setPref("chat", { ...(state.prefs.chat || {}), search: on }),
    onSend: (msg) => {
      const { path } = thread(messages, chat.current_leaf);
      const last = path[path.length - 1];
      if (last && last.role === "user") {
        toast("The last message has no answer: regenerate it, or edit it", "error");
        return false;
      }
      return send(`${base}/messages`, { ...msg, parent_id: last ? last.id : "" });
    },
    onStop: () => api("POST", `${base}/stop`).catch((e) => toast(errorText(e), "error")) });
  const withModel = (path) => (box.model() ? `${path}?model=${seg(box.model())}` : path);
  const ctxBtn = shared ? null : contextButton({
    load: () => api("GET", withModel(`${base}/context`)),
    setCompactAt: canWrite() ? async (v) => { chat = { ...chat, ...(await api("PATCH", base, { compact_at: v })) }; } : null,
    compact: canWrite() ? () => api("POST", withModel(`${base}/compact`)) : null,
    busy: () => streaming || chat.running,
  });
  if (ctxBtn) ctxSlot.append(ctxBtn.node);
  // Answers are read aloud by the voice for the model that wrote them.
  const modelLocal = (alias) => { const m = models.find((x) => x.alias === alias); return m ? !!m.local : box.local(); };
  const lastAnswer = () => {
    const { path } = thread(messages, chat.current_leaf);
    const m = path[path.length - 1];
    return m && m.role === "assistant" && m.status !== "error" ? messageText(m) : "";
  };
  // Hands-free: talk with the model; it reads each answer aloud.
  const hf = voiceOn() && canWrite() ? conversation({ model: box.model, local: box.local, submit: (t) => box.send(t), answer: lastAnswer,
    canRun: () => canWrite() }) : null;
  if (hf) { hfSlot.append(hf.node); box.onModelChange(() => hf.refresh()); }

  // Remember saves (an edited part of) a message to memory, with any model:
  // the user writes the memory, not the model.
  const canRemember = () => canWrite() && settings.memory_available && settings.memory_enabled;
  const remember = async (text) => {
    const max = settings.memory_max_chars || 500;
    const saved = await modal("Save to memory", (close) => form({}, async (f) => {
      const content = f.elements.content.value.trim();
      if (!content) return;
      try { close(await api("POST", "/v1/chat/memories", { content })); } catch (e) { toast(errorText(e), "error"); }
    },
    field("Memory", el("textarea", { name: "content", value: text.trim().slice(0, max), rows: 4, maxlength: max, required: true, autofocus: true }),
      `Shorten it to the fact worth keeping (up to ${max} characters). It's given to the model in all your chats.`),
    el("div", { class: "actions" }, el("button", { type: "submit", class: "btn primary", text: "Save" }))));
    if (saved) toast("Saved to memory");
  };

  // ---------- rendering ----------

  const versionNav = (m, sibs) => {
    if (sibs.length < 2) return null;
    const i = sibs.findIndex((x) => x.id === m.id);
    const pick = async (j) => {
      if (streaming || chat.running) return;
      if (shared) { chat.current_leaf = leafFrom(messages, sibs[j].id); draw(); return; }
      try { const r = await api("POST", `${base}/leaf`, { message_id: sibs[j].id }); chat.current_leaf = r.current_leaf; draw(); if (ctxBtn) ctxBtn.refresh(); } catch (e) { toast(errorText(e), "error"); }
    };
    return el("span", { class: "versions" },
      el("button", { type: "button", class: "icon-btn sm", "aria-label": "Previous version", title: "Previous version", disabled: i <= 0, onclick: () => pick(i - 1) }, icon("left")),
      el("span", { class: "muted sm", text: `${i + 1} / ${sibs.length}` }),
      el("button", { type: "button", class: "icon-btn sm", "aria-label": "Next version", title: "Next version", disabled: i >= sibs.length - 1, onclick: () => pick(i + 1) }, icon("right")));
  };

  const attachmentsOf = (m) => m.attachments.length ? el("div", { class: "msg-atts" }, m.attachments.map((a) => {
    const href = `/v1/chat/attachments/${seg(a.id)}`;
    if (a.media_type.startsWith("image/")) {
      return el("a", { href, target: "_blank", rel: "noopener", class: "att-img-link", title: a.name },
        el("img", { src: href, alt: a.name, class: "att-img", loading: "lazy" }));
    }
    const meta = [a.pages ? `${a.pages} page${a.pages === 1 ? "" : "s"}` : "", fmtSize(a.size),
      a.read === "vision" ? "read by a vision model" : a.read ? "" : "no text found"].filter(Boolean).join(" · ");
    return el("a", { href, class: "att-chip", title: `Download ${a.name}` }, icon("file"), el("span", { class: "att-name", text: a.name }), el("span", { class: "muted sm", text: meta }));
  })) : null;

  // Files an answer made: pictures (from the image model or code runs)
  // shown with a download link, and other files as download chips.
  const generatedOf = (m) => {
    if (!m.attachments.length) return null;
    const pics = m.attachments.filter((a) => IMAGE_TYPES.includes(a.media_type));
    const files = m.attachments.filter((a) => !IMAGE_TYPES.includes(a.media_type));
    return el("div", {}, pics.length ? el("div", { class: "gen-images" }, pics.map((a) => {
      const href = `/v1/chat/attachments/${seg(a.id)}`;
      return el("figure", { class: "gen-image" },
        el("a", { href, target: "_blank", rel: "noopener", title: "Open full size" }, el("img", { src: href, alt: imageAlt(m, a), loading: "lazy" })),
        el("figcaption", {}, el("a", { href, download: a.name, class: "muted sm" }, icon("download"), el("span", { text: `${a.name} · ${fmtSize(a.size)}` }))));
    })) : null, files.length ? el("div", { class: "msg-atts gen-files" }, files.map((a) =>
      el("a", { href: `/v1/chat/attachments/${seg(a.id)}`, download: a.name, class: "att-chip", title: `Download ${a.name}` },
        icon("download"), el("span", { class: "att-name", text: a.name }), el("span", { class: "muted sm", text: fmtSize(a.size) })))) : null);
  };
  const imageAlt = (m, a) => {
    const p = m.parts.find((x) => x.type === "tool" && x.name === "generate_image" && x.content);
    return p ? `Generated image: ${p.content}` : a.name;
  };

  const toolNode = (p, m, isLast) => {
    if (p.name === "create_artifact" || p.name === "update_artifact") {
      if (p.status === "done" && p.artifact_id) return artifactCard(p, openArtifact);
      const label = p.status === "running" ? (p.name === "create_artifact" ? "Writing an artifact" : "Changing an artifact")
        : p.name === "create_artifact" ? "Couldn't save the artifact" : "Couldn't change the artifact";
      return el("div", { class: `tool-line ${p.status}` }, icon("file"), el("span", { text: `${label}${p.content ? ` “${p.content}”` : ""}` }),
        p.status === "error" && p.detail ? el("span", { class: "muted", text: ` — ${p.detail}` }) : null);
    }
    if (p.name === "web_fetch") {
      if (p.status === "blocked") {
        const allow = isLast && !streaming && !chat.running && canWrite() ? el("button", { type: "button", class: "btn sm primary", onclick: () => {
          send(`${base}/messages`, { text: `You may read this page: ${p.url}`, parent_id: m.id, model: box.model(), web_search: box.search(), analyze: box.analyze() });
        } }, icon("check"), el("span", { text: "Allow and continue" })) : null;
        return el("div", { class: "tool-card blocked" }, icon("globe"),
          el("div", { class: "tool-body" }, el("div", {}, "Wants to read ", extLink(p.url, hostOf(p.url))),
            el("div", { class: "muted sm", text: "Pages are only read when you give the link, so the model can't send your chat to a site of its choosing." })), allow);
      }
      const label = p.status === "running" ? "Reading" : p.status === "error" ? "Couldn't read" : "Read";
      return el("div", { class: `tool-line ${p.status}` }, icon("globe"), el("span", { text: `${label} ` }), extLink(p.url, hostOf(p.url)),
        p.detail ? el("span", { class: "muted", text: p.status === "error" ? ` — ${p.detail}` : ` — ${p.detail}` }) : null);
    }
    if (p.name === "memory_save") {
      const label = p.status === "done" ? "Saved to memory" : p.status === "running" ? "Saving to memory" : "Memory not saved";
      return el("div", { class: `tool-line ${p.status}` }, icon("brain"), el("a", { href: "#/chat/memory", text: label }),
        el("span", { class: "muted", text: `: “${p.content || ""}”${p.status === "error" && p.detail ? ` (${p.detail})` : ""}` }));
    }
    if (p.name === "memory_delete") {
      return el("div", { class: `tool-line ${p.status}` }, icon("brain"), el("a", { href: "#/chat/memory", text: p.status === "done" ? "Removed a memory" : "Memory not removed" }),
        p.status === "error" && p.detail ? el("span", { class: "muted", text: ` (${p.detail})` }) : null);
    }
    if (p.name === "generate_image") {
      const label = p.status === "running" ? "Making an image of" : p.status === "error" ? "Couldn't make an image of" : "Made an image of";
      return el("div", { class: `tool-line ${p.status}` }, icon("image"), el("span", { text: `${label} “${p.content || ""}”` }),
        p.status === "error" && p.detail ? el("span", { class: "muted", text: ` — ${p.detail}` }) : null);
    }
    if (p.name === "web_search") {
      const label = p.status === "running" ? "Searching the web for" : p.status === "error" ? "Couldn't search the web for" : "Searched the web for";
      return el("div", { class: `tool-line ${p.status}` }, icon("search"), el("span", { text: `${label} “${p.content || ""}”` }),
        p.detail ? el("span", { class: "muted", text: ` — ${p.detail}` }) : null);
    }
    if (p.name === "search_project_files") {
      const label = p.status === "running" ? "Searching the project's files for" : p.status === "error" ? "Couldn't search the project's files for" : "Searched the project's files for";
      return el("div", { class: `tool-line ${p.status}` }, icon("folder"), el("span", { text: `${label} “${p.content || ""}”` }),
        p.status === "error" && p.detail ? el("span", { class: "muted", text: ` — ${p.detail}` }) : null);
    }
    if (p.name === "read_file") {
      const label = p.status === "running" ? "Reading" : p.status === "error" ? "Couldn't read" : "Read";
      return el("div", { class: `tool-line ${p.status}` }, icon("eye"), el("span", { text: `${label} ${p.content || "a file"} with the vision model` }),
        p.status === "error" && p.detail ? el("span", { class: "muted", text: ` — ${p.detail}` }) : null);
    }
    if (p.name === "use_skill" || p.name === "read_skill_file" || p.name === "run_skill_script") {
      const verbs = { use_skill: ["Loading the skill", "Used the skill", "Couldn't load the skill"],
        read_skill_file: ["Reading", "Read", "Couldn't read"], run_skill_script: ["Running", "Ran", "Couldn't run"] }[p.name];
      const label = p.status === "running" ? verbs[0] : p.status === "error" ? verbs[2] : verbs[1];
      return el("div", { class: `tool-line ${p.status}` }, icon("wand"), el("span", { text: `${label} ` }), el("code", { text: p.content || "" }),
        p.detail ? el("span", { class: "muted", text: ` — ${p.detail}` }) : null);
    }
    if (p.name === "run_code") return codeNode(p);
    if (p.name.startsWith("mcp__")) return mcpNode(p);
    return el("div", { class: `tool-line ${p.status}` }, icon("plug"), el("span", { text: p.name }));
  };

  // A tool from an MCP server the administrator offers in Chat. A call that
  // needs approval waits here until the chat's owner approves or denies it.
  // Approve and Deny for a tool call waiting for the chat's owner.
  const approvalActions = (p) => {
    const decide = async (approve, btns) => {
      btns.forEach((b) => { b.disabled = true; });
      try {
        await api("POST", `${base}/approvals/${encodeURIComponent(p.approval_id)}`, { approve });
        p.status = approve ? "running" : "error";
        if (!approve) p.detail = "The user denied this tool call.";
        delete p.approval_id;
        draw();
      } catch (e) {
        btns.forEach((b) => { b.disabled = false; });
        toast(errorText(e), "error");
      }
    };
    if (!canWrite() || !p.approval_id) return el("p", { class: "muted sm", text: "Waiting for the chat's owner to approve it." });
    const yes = el("button", { type: "button", class: "btn sm primary" }, icon("check"), el("span", { text: "Approve" }));
    const no = el("button", { type: "button", class: "btn sm" }, icon("x"), el("span", { text: "Deny" }));
    yes.onclick = () => decide(true, [yes, no]);
    no.onclick = () => decide(false, [yes, no]);
    return el("div", { class: "tool-actions" }, yes, no);
  };

  // A Python run: the code and what it printed, folded away once it ran.
  const codeNode = (p) => {
    const codeBlock = el("pre", { class: "code-run-src" }, el("code", { text: p.code || "" }));
    if (p.status === "approval") {
      return el("div", { class: "tool-card approval" }, icon("chart"),
        el("div", { class: "tool-body" }, el("div", {}, "Wants to run Python"), codeBlock,
          el("div", { class: "muted sm", text: "It runs in a sandbox with no network, on a copy of this chat's files. Files it saves are added to the chat." })),
        approvalActions(p));
    }
    const label = p.status === "running" ? "Running Python…" : p.status === "error" ? "Python run failed" : "Ran Python";
    return el("details", { class: `code-run ${p.status}` },
      el("summary", { class: `tool-line ${p.status}` }, icon("chart"), el("span", { text: label }),
        p.detail ? el("span", { class: "muted", text: ` — ${p.detail}` }) : null),
      codeBlock, p.output ? el("pre", { class: "code-run-out", "aria-label": "Output" }, el("code", { text: p.output })) : null);
  };

  const mcpNode = (p) => {
    const [server, ...rest] = p.name.slice(5).split("__");
    const tool = rest.join("__") || server;
    const args = p.content ? el("code", { class: "tool-args", text: p.content }) : null;
    if (p.status === "approval") {
      const actions = approvalActions(p);
      return el("div", { class: "tool-card approval" }, icon("plug"),
        el("div", { class: "tool-body" },
          el("div", {}, "Wants to use ", el("strong", { text: tool }), el("span", { class: "muted", text: ` from ${server}` })), args,
          el("div", { class: "muted sm", text: "Its result goes back to the model. Approve only if you expect this call." })), actions);
    }
    const label = p.status === "running" ? "Using" : p.status === "error" ? "Couldn't use" : "Used";
    return el("div", { class: `tool-line ${p.status}` }, icon("plug"), el("span", { text: `${label} ` }), el("strong", { text: tool }),
      el("span", { class: "muted", text: ` (${server}) ` }), args,
      p.status === "error" && p.detail ? el("span", { class: "muted", text: ` — ${p.detail}` }) : null);
  };

  // What a new answer is asked to be: a research plan, or an ordinary
  // answer with the composer's Search and Analyze.
  const modes = (research) => ((research || box.research()) ? { research: research || box.research() } : { web_search: box.search(), analyze: box.analyze() });
  const researchOf = (m) => { const p = m.parts.find((x) => x.type === "research"); return p && p.research ? p.research.depth : ""; };

  // Research: a plan to edit and start, then the run's progress.
  const planEdits = new Map(); // message id -> {depth, plan} being edited
  const research = settings.research && settings.research.enabled ? settings.research : null;
  const STEP_ICONS = { search: "search", read: "globe", file: "file", review: "refresh", write: "edit", wait: "clock" };
  const researchNode = (r, m, isLast) => {
    const busy = streaming || chat.running;
    const stopped = m.status === "error" || m.status === "stopped";
    const canStart = research && canWrite() && isLast && !busy && (r.stage === "plan" || (r.stage === "running" && stopped));
    if (r.stage === "plan") return planCard(r, m, canStart);
    const running = m.status === "streaming";
    const counts = [`${r.searches || 0} search${r.searches === 1 ? "" : "es"}`, `${r.pages || 0} page${r.pages === 1 ? "" : "s"} tried`,
      `${(r.sources || []).length} source${(r.sources || []).length === 1 ? "" : "s"}`].join(" · ");
    const head = running ? (r.words ? `Writing the report — ${r.words} words so far` : "Researching…")
      : r.stage === "done" ? "Research done" : stopped ? "Research didn't finish" : "Research";
    const steps = (r.activity || []).map((a) => el("li", { class: `research-step ${a.status}` }, icon(STEP_ICONS[a.kind] || "compass"),
      a.url ? extLink(a.url, a.text || hostOf(a.url)) : el("span", { text: a.text }),
      a.detail ? el("span", { class: "muted", text: ` — ${a.detail}` }) : null));
    const sources = (r.sources || []).map((x) => el("li", { value: String(x.n) },
      x.kind === "web" ? extLink(x.url, x.title || hostOf(x.url)) : el("span", {}, icon("file"), el("span", { text: ` ${x.title} (a file of this chat)` }))));
    return el("div", { class: `research-card ${running ? "running" : r.stage}` },
      el("div", { class: "research-head" }, icon("compass"), el("strong", { text: head }),
        el("span", { class: "muted sm", text: ` ${depthName(r.depth || "")} · ${counts}` })),
      el("details", { class: "research-more", open: running }, el("summary", { class: "muted sm", text: "Plan and activity" }),
        el("ol", { class: "research-plan-list" }, (r.plan || []).map((s) => el("li", { text: s.question }))),
        steps.length ? el("ul", { class: "research-steps" }, steps) : null),
      sources.length ? el("details", { class: "research-more" }, el("summary", { class: "muted sm", text: `Sources (${sources.length})` }),
        el("ol", { class: "research-sources" }, sources)) : null,
      canStart ? el("div", { class: "tool-actions" }, el("button", { type: "button", class: "btn sm", onclick: () => start(m, r.depth, r.plan) },
        icon("refresh"), el("span", { text: "Start again" }))) : null);
  };
  const start = (m, depth, plan) => send(`${base}/research`, { message_id: m.id, depth, plan, model: box.model() });
  const planCard = (r, m, canStart) => {
    if (!canStart) {
      return el("div", { class: "research-card plan" },
        el("div", { class: "research-head" }, icon("compass"), el("strong", { text: "Research plan" }), el("span", { class: "muted sm", text: ` ${depthName(r.depth || "")}` })),
        el("ol", { class: "research-plan-list" }, (r.plan || []).map((s) => el("li", {}, el("span", { text: s.question }),
          el("span", { class: "muted sm", text: ` — searches: ${s.queries.join("; ")}` })))),
        r.note ? el("p", { class: "muted sm", text: `Read as: ${r.note}` }) : null);
    }
    let ed = planEdits.get(m.id);
    if (!ed) { ed = { depth: r.depth || research.default, plan: (r.plan || []).map((s) => ({ question: s.question, queries: [...s.queries] })) }; planEdits.set(m.id, ed); }
    const maxSteps = research.max_steps || 6;
    const list = el("ol", { class: "research-plan-edit" });
    const redraw = () => list.replaceChildren(...ed.plan.map((s, i) => {
      const q = el("input", { type: "text", class: "plan-question", value: s.question, maxlength: 500, "aria-label": `Question ${i + 1}` });
      q.addEventListener("input", () => { s.question = q.value; });
      const queries = s.queries.map((x, j) => {
        const inp = el("input", { type: "text", class: "plan-query", value: x, maxlength: 300, "aria-label": `Search ${j + 1} for question ${i + 1}` });
        inp.addEventListener("input", () => { s.queries[j] = inp.value; });
        return el("span", { class: "plan-query-row" }, icon("search"), inp,
          el("button", { type: "button", class: "icon-btn sm", title: "Remove this search", "aria-label": "Remove this search", onclick: () => { s.queries.splice(j, 1); redraw(); } }, icon("x")));
      });
      return el("li", { class: "research-plan-step" },
        el("div", { class: "plan-step-head" }, q,
          el("button", { type: "button", class: "icon-btn sm", title: "Remove this question", "aria-label": `Remove question ${i + 1}`, disabled: ed.plan.length < 2,
            onclick: () => { ed.plan.splice(i, 1); redraw(); } }, icon("trash"))),
        el("div", { class: "plan-queries" }, queries,
          s.queries.length < 4 ? el("button", { type: "button", class: "link sm", onclick: () => { s.queries.push(""); redraw(); } }, icon("plus"), el("span", { text: "Add a search" })) : null));
    }));
    redraw();
    const depthSel = el("select", { class: "chip-select", "aria-label": "Research depth" },
      research.depths.map((d) => el("option", { value: d.name, text: `${depthName(d.name)}: ${depthHint(d)}` })));
    depthSel.value = ed.depth;
    depthSel.addEventListener("change", () => { ed.depth = depthSel.value; });
    const addBtn = el("button", { type: "button", class: "btn sm", onclick: () => {
      if (ed.plan.length >= maxSteps) { toast(`A plan has at most ${maxSteps} questions`); return; }
      ed.plan.push({ question: "", queries: [""] });
      redraw();
    } }, icon("plus"), el("span", { text: "Add a question" }));
    const startBtn = el("button", { type: "button", class: "btn sm primary", onclick: () => {
      const plan = ed.plan.map((s) => ({ question: s.question.trim(), queries: s.queries.map((x) => x.trim()).filter(Boolean) })).filter((s) => s.question);
      if (!plan.length) { toast("Add a question to research", "error"); return; }
      start(m, ed.depth, plan).then((ok) => { if (ok) planEdits.delete(m.id); });
    } }, icon("compass"), el("span", { text: "Start research" }));
    return el("div", { class: "research-card plan" },
      el("div", { class: "research-head" }, icon("compass"), el("strong", { text: "Research plan" })),
      el("p", { class: "muted sm", text: "Check the questions and searches, then start. Searches are sent to the web search service as written; the pages found and this chat's files are read, and the model writes a report with numbered sources." }),
      r.note ? el("p", { class: "muted sm", text: `Read as: ${r.note}` }) : null,
      list,
      el("div", { class: "tool-actions" }, addBtn, depthSel, startBtn));
  };

  const renderMessage = (m, sibs, isLast) => {
    if (m.role === "user") {
      const text = messageText(m);
      const bubble = el("div", { class: "bubble" }, attachmentsOf(m), text ? el("div", { class: "text", text }) : null);
      const edit = () => {
        const ta = el("textarea", { class: "edit-input", value: text, rows: Math.min(12, text.split("\n").length + 1), "aria-label": "Edit message" });
        const save = form({ class: "edit-form" }, async () => {
          if (!ta.value.trim()) return;
          await send(`${base}/messages`, { text: ta.value, parent_id: m.parent_id, model: box.model(), ...modes() });
        }, ta, m.attachments.length ? el("p", { class: "hint", text: "Attached files aren't sent again with the edited message." }) : null,
        el("div", { class: "actions" },
          el("button", { type: "button", class: "btn ghost sm", text: "Cancel", onclick: () => draw() }),
          el("button", { type: "submit", class: "btn primary sm", text: "Send" })));
        node.replaceChildren(save);
        ta.focus();
      };
      const busy = streaming || chat.running;
      const node = el("div", { class: "msg user", "data-id": m.id }, bubble,
        el("div", { class: "msg-actions" }, versionNav(m, sibs),
          el("button", { type: "button", class: "icon-btn sm", title: "Copy", "aria-label": "Copy message", onclick: () => copyText(text) }, icon("copy")),
          canRemember() && text ? el("button", { type: "button", class: "icon-btn sm", title: "Remember…", "aria-label": "Save to memory", onclick: () => remember(text) }, icon("brain")) : null,
          canWrite() && !busy ? el("button", { type: "button", class: "icon-btn sm", title: "Edit", "aria-label": "Edit message", onclick: edit }, icon("edit")) : null));
      return node;
    }
    const body = el("div", { class: "answer" });
    for (const p of m.parts) {
      if (p.type === "text" && m.status === "streaming" && p.text.includes("artifact")) {
        // An artifact block still being written shows as a placeholder.
        for (const x of splitFences(p.text)) {
          body.append(x.text !== undefined ? markdown(x.text) : el("div", { class: "tool-line running" }, icon("file"),
            el("span", { text: `Writing an artifact${x.artifact ? ` “${x.artifact}”` : ""}…` })));
        }
      } else if (p.type === "text") body.append(markdown(p.text));
      else if (p.type === "artifact") body.append(artifactCard(p, openArtifact));
      else if (p.type === "thinking") {
        body.append(el("details", { class: "thinking" }, el("summary", { text: m.status === "streaming" && p === m.parts[m.parts.length - 1] ? "Thinking…" : "Thought process" }),
          el("div", { class: "thinking-text", text: p.text })));
      } else if (p.type === "tool") body.append(toolNode(p, m, isLast));
      else if (p.type === "research" && p.research) body.append(researchNode(p.research, m, isLast));
      else if (p.type === "image" && p.text) body.append(el("p", { class: "muted sm", text: `The image model rewrote the prompt: “${p.text}”` }));
    }
    const pics = generatedOf(m);
    if (pics) body.append(pics);
    const imageAnswer = m.parts.some((p) => p.type === "image");
    if (m.status === "streaming" && !m.parts.some((p) => p.type === "text" || p.type === "research") && !pics) body.append(el("div", { class: "typing", "aria-label": "Writing" }, el("span"), el("span"), el("span")));
    if (m.status === "stopped") body.append(el("p", { class: "muted sm", text: "Stopped." }));
    if (m.status === "error") body.append(el("p", { class: "error", text: m.error || "The answer failed." }));
    const busy = streaming || chat.running;
    const text = messageText(m);
    return el("div", { class: "msg assistant", "data-id": m.id }, body,
      m.status === "streaming" ? null : el("div", { class: "msg-actions" }, versionNav(m, sibs),
        text ? el("button", { type: "button", class: "icon-btn sm", title: "Copy", "aria-label": "Copy answer", onclick: () => copyText(text) }, icon("copy")) : null,
        text ? speakButton(() => text, { model: () => m.model || box.model(), local: () => modelLocal(m.model) }) : null,
        canWrite() && !busy ? el("button", { type: "button", class: "icon-btn sm", title: "Regenerate", "aria-label": "Regenerate answer", onclick: () => {
          // An answer the Image button made is made again by the image model.
          send(`${base}/regenerate`, imageAnswer ? { message_id: m.parent_id, model: box.model(), image: true, ...box.imageOpts() } : { message_id: m.parent_id, model: box.model(), ...modes(researchOf(m)) });
        } }, icon("refresh")) : null,
        el("span", { class: "msg-meta", text: [m.model, m.output_tokens ? `${m.input_tokens + m.output_tokens} tokens` : ""].filter(Boolean).join(" · ") })));
  };

  const draw = () => {
    const stick = atBottom();
    const { path, siblings } = thread(messages, chat.current_leaf);
    nodes.clear();
    const items = path.map((m, i) => {
      const n = renderMessage(m, siblings(m), i === path.length - 1);
      nodes.set(m.id, n);
      return n;
    });
    const last = path[path.length - 1];
    if (last && last.role === "user" && !streaming && !chat.running && canWrite()) {
      items.push(el("div", { class: "msg assistant" }, el("p", { class: "muted", text: "This message has no answer yet." }),
        el("button", { type: "button", class: "btn sm", onclick: () => send(`${base}/regenerate`, { message_id: last.id, model: box.model(), ...modes() }) }, icon("refresh"), el("span", { text: "Answer it" }))));
    }
    if (!path.length) items.push(emptyState("chat", "Start the conversation", "Send a message below."));
    list.replaceChildren(...items);
    box.setBusy(streaming || chat.running);
    showArtsBtn();
    if (stick) scroller.scrollTop = scroller.scrollHeight;
  };

  // redraw just the live answer, at most once a frame.
  let frame = 0;
  const drawLive = () => {
    if (frame) return;
    frame = requestAnimationFrame(() => {
      frame = 0;
      const m = messages.find((x) => x.id === liveId);
      const old = m && nodes.get(m.id);
      if (!old) { draw(); return; }
      const stick = atBottom();
      const { siblings } = thread(messages, chat.current_leaf);
      const n = renderMessage(m, siblings(m), true);
      old.replaceWith(n);
      nodes.set(m.id, n);
      if (stick) scroller.scrollTop = scroller.scrollHeight;
    });
  };

  // ---------- sending ----------

  async function send(path, body) {
    if (streaming) return false;
    streaming = true;
    box.setBusy(true);
    let ok = true;
    try {
      // Content the server's sensitive-data guard warns about is sent only
      // if the user confirms; blocked content is refused with the reason.
      const sent = await sendChecked((extra) => streamPost(path, { ...body, ...extra }, (ev, data) => {
        if (!alive) return;
        if (ev === "guard") {
          maskedNotice(data.masked);
        } else if (ev === "fallback") {
          // The chosen model's provider is down: another model answers.
          toast(`${data.from} is unavailable right now, so ${data.to} is answering.`);
          const m = messages.find((x) => x.id === liveId);
          if (m) { m.model = data.to; drawLive(); }
        } else if (ev === "user") {
          messages.push(data);
          chat.current_leaf = data.id;
          draw();
        } else if (ev === "chat") {
          const titled = data.title !== chat.title;
          chat = { ...chat, ...data, running: true };
          setTitle();
          if (titled) refreshRecents();
        } else if (ev === "start") {
          // A started research plan is written into its own answer.
          const i = messages.findIndex((x) => x.id === data.id);
          if (i >= 0) messages[i] = data; else messages.push(data);
          liveId = data.id;
          chat.current_leaf = data.id;
          draw();
        } else if (ev === "delta") {
          const m = messages.find((x) => x.id === liveId);
          if (!m) return;
          if (data.reset) {
            while (m.parts.length && m.parts[m.parts.length - 1].type !== "tool") m.parts.pop();
          } else {
            const type = data.thinking !== undefined ? "thinking" : "text";
            const last = m.parts[m.parts.length - 1];
            if (last && last.type === type) last.text += data.thinking ?? data.text;
            else m.parts.push({ type, text: data.thinking ?? data.text });
          }
          drawLive();
        } else if (ev === "tool") {
          const m = messages.find((x) => x.id === liveId);
          if (!m) return;
          const i = m.parts.findIndex((p) => p.type === "tool" && p.tool_id === data.tool_id);
          if (i >= 0) m.parts[i] = data; else m.parts.push(data);
          drawLive();
        } else if (ev === "research") {
          // A research answer's plan and progress.
          const m = messages.find((x) => x.id === liveId);
          if (!m) return;
          const i = m.parts.findIndex((p) => p.type === "research");
          if (i >= 0) m.parts[i] = { type: "research", research: data }; else m.parts.unshift({ type: "research", research: data });
          drawLive();
        } else if (ev === "attachments") {
          // Pictures the image model made, shown while the answer goes on.
          const m = messages.find((x) => x.id === data.message_id);
          if (m) { m.attachments = data.attachments; drawLive(); }
        } else if (ev === "done") {
          const i = messages.findIndex((x) => x.id === data.id);
          if (i >= 0) messages[i] = { ...data, attachments: messages[i].attachments }; else messages.push(data);
          liveId = null;
        } else if (ev === "compacted") {
          // Older messages on this branch were summarized to make room.
          toast(`Older messages were summarized to make room (${data.messages} messages). They still show here.`);
        } else if (ev === "error") {
          ok = false;
          toast(data.error || "The answer failed", "error");
        }
      }));
      if (sent === DECLINED) ok = false;
    } catch (e) {
      ok = false;
      toast(errorText(e), "error");
    } finally {
      streaming = false;
      chat.running = false;
      if (alive) {
        try { apply(await api("GET", base)); } catch (_) { /* keep local */ }
        draw();
        refreshRecents();
        if (ctxBtn) ctxBtn.refresh();
      }
    }
    return ok;
  }

  // Another tab or device may be writing an answer: follow it until done.
  const follow = async () => {
    while (alive && chat.running && !streaming) {
      await new Promise((r) => setTimeout(r, 1500));
      if (!alive || streaming) return;
      try { apply(await api("GET", base)); draw(); } catch (_) { return; }
    }
    if (alive && ctxBtn) ctxBtn.refresh();
  };

  setMain(fill(pageNode,
    el("div", { class: "session-main" },
      el("header", { class: "session-head" }, leftToggle(), el("div", { class: "session-heading" }, projectEl, titleEl),
        el("div", { class: "page-actions" }, shared ? el("span", { class: "badge info", title: "Someone shared this chat with you. You can read it but not change it." },
          `Shared by ${(detail.owner && (detail.owner.name || detail.owner.email)) || "another user"} · read-only`) : null,
        canWrite() ? el("button", { type: "button", class: "btn sm", title: "Share read-only with other users", onclick: share }, icon("share"), el("span", { text: "Share" })) : null,
        artsBtn, helpLink("chat"), moreBtn)),
      scroller,
      el("div", { class: "composer-wrap" }, canWrite() ? box.node : el("p", { class: "muted center", text: shared ? "Shared with you: you can read this chat but not write in it." : "Your role can read chats but not write in them." }))),
    pane.node));
  // setMain ran the previous view's cleanup; register this one's now.
  state.cleanup.push(() => { alive = false; document.title = "Open Harness"; box.stopVoice(); if (hf) hf.stop(); else stopSpeaking(); });
  document.getElementById("app").dataset.view = "chat";
  draw();
  scroller.scrollTop = scroller.scrollHeight;
  const focused = focusId && nodes.get(focusId);
  if (focused) {
    focused.scrollIntoView({ block: "center" });
    focused.classList.add("flash");
  }
  // ?a= (from the artifacts page) opens that artifact.
  const openId = q.get("a");
  if (openId && artifacts.some((a) => a.id === openId)) openArtifact(openId);
  if (pending && pending.chatId === id) {
    const p = pending;
    pending = null;
    // If the message wasn't taken (refused, or not confirmed), give the
    // text back rather than lose it.
    const handsFree = hf && hf.carried();
    send(`${base}/messages`, p.body).then((ok) => {
      if (!ok && alive && !messages.length && canWrite()) box.setText(p.body.text);
      if (ok && alive && handsFree) hf.resume(); // read the answer, then listen
    });
  } else if (chat.running) {
    follow();
  }
  if (canWrite()) box.focus();
});

// ---------- all chats ----------

route(/^#\/chat\/all$/, async () => {
  const [chats, projects] = await Promise.all([api("GET", "/v1/chats"), api("GET", "/v1/chat/projects").catch(() => [])]);
  const pname = new Map(projects.map((p) => [p.id, p.name]));
  const q = el("input", { type: "search", placeholder: "Search your chats", "aria-label": "Search chats", class: "search-input", maxlength: 200 });
  const body = el("div", { class: "list" });
  // Message text is searched on the server (two characters or more).
  const found = el("div", { class: "search-results" });
  let seq = 0;
  const searchText = debounce(async () => {
    const needle = q.value.trim();
    const mine = ++seq;
    if (needle.length < 2) { found.replaceChildren(); return; }
    let data;
    try { data = await api("GET", `/v1/search?${new URLSearchParams({ q: needle, scope: "chats" })}`); } catch (e) { found.replaceChildren(el("p", { class: "error", text: errorText(e) })); return; }
    if (mine !== seq) return;
    const hits = data.hits.filter((h) => h.kind === "chat_message");
    found.replaceChildren(...(hits.length ? [el("section", { class: "result-group" },
      el("h2", { class: "group-title" }, icon("search"), el("span", { text: `In messages (${hits.length})` })),
      el("div", { class: "result-list" }, hits.map((h) => el("a", { class: "result", href: `#/chat/c/${seg(h.chat_id)}?m=${seg(h.id)}` },
        el("div", { class: "result-title" }, el("strong", { text: h.title || "New chat" }), el("span", { class: "muted sm", text: relTime(h.updated_at) })),
        el("p", { class: "snippet", text: h.snippet })))))] : []));
  }, 250);
  const show = () => {
    const needle = q.value.trim().toLowerCase();
    const rows = chats.filter((c) => !needle || (c.title || "").toLowerCase().includes(needle));
    body.replaceChildren(...rows.map((c) => el("a", { href: `#/chat/c/${seg(c.id)}`, class: "row-link" },
      el("div", { class: "row-main" }, el("div", { class: "row-title", text: c.title || "New chat" }),
        el("div", { class: "row-sub", text: [c.project_id ? pname.get(c.project_id) : "", `Last message ${relTime(c.updated_at)}`].filter(Boolean).join(" · ") })),
      c.running ? el("span", { class: "dot running", title: "Writing an answer" }) : null)));
    if (!rows.length) body.append(emptyState("chat", needle ? "No chat titles match" : "No chats yet", needle ? "" : "Start one from New chat.",
      needle || !canCreate() ? null : el("a", { href: "#/chat", class: "btn primary", text: "New chat" })));
    searchText();
  };
  q.addEventListener("input", show);
  show();
  setMain(page("Chats", [helpLink("chat-history"), canCreate() ? el("a", { href: "#/chat", class: "btn primary" }, icon("plus"), el("span", { text: "New chat" })) : null],
    el("p", { class: "muted", text: `${chats.length} chat${chats.length === 1 ? "" : "s"}. Search matches titles and the text of every message, in every version.` }), q, body, found));
  q.focus();
});
