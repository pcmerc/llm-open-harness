// Chat memory: what the model remembers about you across chats. Route:
// #/chat/memory. Models propose memories in chats (shown inline); here
// you see, edit, add and delete them, or turn memory off.
"use strict";

import { el, icon, api, seg, toast, errorText, modal, form, field, confirmDialog, relTime, emptyState } from "../lib.js";
import { route, page, setMain, helpLink, canCreate } from "../shell.js";

function editMemory(m, max) {
  return modal(m ? "Edit memory" : "Add memory", (close) => form({}, async (f) => {
    const content = f.elements.content.value.trim();
    if (!content) return;
    try { close(m ? await api("PATCH", `/v1/chat/memories/${seg(m.id)}`, { content }) : await api("POST", "/v1/chat/memories", { content })); } catch (e) { toast(errorText(e), "error"); }
  },
  field("Memory", el("textarea", { name: "content", value: m ? m.content : "", rows: 4, maxlength: max, required: true, autofocus: true,
    placeholder: "A fact or preference, e.g. I prefer metric units." }), `Up to ${max} characters. Don't store passwords or keys.`),
  el("div", { class: "actions" }, el("button", { type: "submit", class: "btn primary", text: "Save" }))));
}

route(/^#\/chat\/memory$/, async () => {
  let [settings, memories] = await Promise.all([api("GET", "/v1/chat/settings"), api("GET", "/v1/chat/memories")]);
  const list = el("div", { class: "list" });
  const count = el("span", { class: "muted sm" });
  const show = () => {
    count.textContent = `${memories.length} saved`;
    list.replaceChildren(...memories.map((m) => el("div", { class: "row-link" }, icon("brain"),
      el("div", { class: "row-main" }, el("div", { class: "row-title wrap", text: m.content }),
        el("div", { class: "row-sub" }, `Saved ${relTime(m.created_at)}`, m.chat_id ? [" · ", el("a", { href: `#/chat/c/${seg(m.chat_id)}`, text: "from a chat" })] : null)),
      canCreate() ? el("div", { class: "row-actions" },
        el("button", { type: "button", class: "icon-btn sm", title: "Edit", "aria-label": "Edit memory", onclick: async () => {
          const u = await editMemory(m, settings.memory_max_chars);
          if (u) { memories = memories.map((x) => (x.id === u.id ? u : x)); show(); }
        } }, icon("edit")),
        el("button", { type: "button", class: "icon-btn sm", title: "Delete", "aria-label": "Delete memory", onclick: async () => {
          try { await api("DELETE", `/v1/chat/memories/${seg(m.id)}`); memories = memories.filter((x) => x.id !== m.id); show(); } catch (e) { toast(errorText(e), "error"); }
        } }, icon("trash"))) : null)));
    if (!memories.length) list.append(emptyState("brain", "Nothing remembered yet", "When you tell the model something worth keeping, it can save it here. You can also add memories yourself."));
  };
  show();

  if (!settings.memory_available) {
    setMain(page("Memory", [helpLink("chat-memory")], el("p", { class: "muted", text: "An administrator has turned memory off for chats." })));
    return;
  }
  const toggle = el("input", { type: "checkbox", checked: settings.memory_enabled, disabled: !canCreate(), "aria-label": "Use memory in chats" });
  toggle.addEventListener("change", async () => {
    try { settings = await api("PUT", "/v1/chat/settings", { memory_enabled: toggle.checked }); toast(settings.memory_enabled ? "Memory on" : "Memory off"); } catch (e) { toggle.checked = !toggle.checked; toast(errorText(e), "error"); }
  });
  const actions = [helpLink("chat-memory")];
  if (canCreate()) {
    actions.push(
      el("button", { type: "button", class: "btn danger", onclick: async () => {
        if (!memories.length) return;
        if (!await confirmDialog("Delete all memories", "Delete everything the model remembers about you? This can't be undone.", "Delete all", true)) return;
        try { await api("DELETE", "/v1/chat/memories"); memories = []; show(); } catch (e) { toast(errorText(e), "error"); }
      } }, icon("trash"), el("span", { text: "Delete all" })),
      el("button", { type: "button", class: "btn primary", onclick: async () => {
        const m = await editMemory(null, settings.memory_max_chars);
        if (m) { memories.unshift(m); show(); }
      } }, icon("plus"), el("span", { text: "Add" })));
  }
  setMain(page("Memory", actions,
    el("label", { class: "switch-row card" }, toggle,
      el("div", {}, el("div", { class: "row-title", text: "Use memory in chats" }),
        el("div", { class: "muted sm", text: "Saved memories are given to every model in every chat. Save one from a chat with the brain button under your message; models that can use tools may also propose new ones, which show in the chat as they're saved. Turning this off keeps what's saved but stops using it." }))),
    el("div", { class: "section-head" }, el("h3", { text: "Saved memories" }), count),
    list));
});
