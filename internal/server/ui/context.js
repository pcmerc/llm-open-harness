// Context popover: how full the model's context window is, what fills it,
// when older messages are summarized, and a button to summarize them now.
// Used by Code sessions and Chat (same JSON from …/context).
import { el, icon, fmtNum, toast, errorText } from "./lib.js";

// Category names map to a colour slot (CSS .ctx-c0 … .ctx-c7).
const SLOTS = {
  "System prompt": 0, "Instructions": 1, "Project files": 1, "Memory": 2, "Skills": 3, "Tool definitions": 4,
  "Summary of earlier turns": 5, "Summary of earlier messages": 5, "Your messages": 6, "Attachments": 6, "Artifacts": 3,
  "Agent replies": 7, "Answers": 7, "Tool calls": 4, "Tool results": 4,
};
const ITEM_LISTS = [["tools", "Tools"], ["mcp_tools", "MCP tools"], ["skills", "Skills"], ["memory", "Memory"], ["files", "Project files"]];
const pctText = (v) => `${Math.round(v * 100)}%`;

function closePops() { document.querySelectorAll(".ctx-pop").forEach((p) => p.remove()); }

// contextButton returns {node, refresh()}. opts:
//   load() -> usage; setCompactAt(v) -> Promise (null: can't change);
//   compact() -> Promise<usage> (null: can't compact); busy() -> bool;
//   onCompacted(usage); what: "session" | "chat".
export function contextButton(opts) {
  let last = null;
  const label = el("span", { text: "Context" });
  const node = el("button", { type: "button", class: "chip-toggle ctx-btn", "aria-haspopup": "dialog", title: "Context window: how full it is and what fills it" },
    icon("layers"), label);
  async function refresh() {
    try { last = await opts.load(); } catch (_) { return; }
    refreshLabel(last);
  }
  node.addEventListener("click", (ev) => {
    ev.stopPropagation();
    if (document.querySelector(".ctx-pop")) { closePops(); return; }
    open();
  });

  async function open() {
    closePops();
    const pop = el("div", { class: "ctx-pop", role: "dialog", "aria-label": "Context window" }, el("p", { class: "muted sm", text: "Loading…" }));
    document.body.append(pop);
    place(pop);
    const onDoc = (e) => { if (!pop.contains(e.target) && e.target !== node && !node.contains(e.target)) close(); };
    const onKey = (e) => { if (e.key === "Escape") { close(); node.focus(); } };
    function close() { pop.remove(); document.removeEventListener("click", onDoc); document.removeEventListener("keydown", onKey); }
    setTimeout(() => document.addEventListener("click", onDoc), 0);
    document.addEventListener("keydown", onKey);
    await draw(pop);
    place(pop);
  }

  function place(pop) {
    const r = node.getBoundingClientRect();
    const w = pop.offsetWidth, h = pop.offsetHeight;
    const left = Math.max(8, Math.min(r.right - w, window.innerWidth - w - 8));
    const above = r.top - h - 6 >= 8;
    pop.style.left = `${left}px`;
    pop.style.top = `${above ? r.top - h - 6 : Math.min(r.bottom + 6, window.innerHeight - h - 8)}px`;
  }

  async function draw(pop) {
    let u;
    try { u = await opts.load(); } catch (e) { pop.replaceChildren(el("p", { class: "error", text: errorText(e) })); return; }
    last = u;
    refreshLabel(u);
    const win = Math.max(1, u.window);
    const pct = Math.min(100, u.percent || 0);
    const cats = u.categories.filter((c) => c.tokens > 0);

    // One bar: each category's share of the window, then the free space.
    const stack = el("div", { class: "ctx-stack", role: "img", "aria-label": `${pct.toFixed(0)}% of the context window used` });
    for (const c of cats) {
      const s = el("div", { class: `ctx-seg ctx-c${SLOTS[c.name] ?? 0}`, title: `${c.name}: ${fmtNum(c.tokens)}` });
      s.style.width = `${(c.tokens / win) * 100}%`;
      stack.append(s);
    }
    const mark = el("div", { class: "ctx-mark", title: `Older messages are summarized at ${pctText(u.compact_at)}` });
    mark.style.left = `${u.compact_at * 100}%`;
    stack.append(mark);

    const rows = el("div", { class: "ctx-rows" }, cats.map((c) => el("div", { class: "ctx-row" },
      el("span", { class: `ctx-dot ctx-c${SLOTS[c.name] ?? 0}` }), el("span", { class: "ctx-name", text: c.name }),
      el("span", { class: "ctx-num", text: fmtNum(c.tokens) }), el("span", { class: "ctx-pct", text: `${((c.tokens / win) * 100).toFixed(1)}%` }))),
    el("div", { class: "ctx-row sub" }, el("span", { class: "ctx-dot reserve" }), el("span", { class: "ctx-name", text: "Reserved for the answer" }),
      el("span", { class: "ctx-num", text: fmtNum(u.reserve) }), el("span", { class: "ctx-pct", text: `${((u.reserve / win) * 100).toFixed(1)}%` })),
    el("div", { class: "ctx-row sub" }, el("span", { class: "ctx-dot free" }), el("span", { class: "ctx-name", text: "Free space" }),
      el("span", { class: "ctx-num", text: fmtNum(u.free) }), el("span", { class: "ctx-pct", text: `${((u.free / win) * 100).toFixed(1)}%` })));

    // Names and sizes only: never the text of prompts, memories or files.
    const lists = ITEM_LISTS.filter(([k]) => u.items && u.items[k] && u.items[k].length).map(([k, title]) => {
      const items = [...u.items[k]].sort((a, b) => b.tokens - a.tokens);
      const sum = items.reduce((n, x) => n + x.tokens, 0);
      return el("details", { class: "ctx-list" }, el("summary", {}, el("span", { text: `${title} (${items.length})` }), el("span", { class: "ctx-num", text: fmtNum(sum) })),
        el("div", {}, items.map((x) => el("div", { class: "ctx-item" }, el("span", { class: "ctx-name", text: x.name }), el("span", { class: "ctx-num", text: fmtNum(x.tokens) })))));
    });

    // Auto-compact point: the server's, or lower for this session or chat.
    const steps = [0.7, 0.6, 0.5, 0.4, 0.3].filter((v) => v < u.server_compact_at - 1e-9 && v >= u.min_compact_at - 1e-9);
    const own = Math.abs(u.compact_at - u.server_compact_at) > 1e-9 ? u.compact_at : 0;
    const sel = el("select", { class: "chip-select", "aria-label": "Auto-compact at", disabled: !opts.setCompactAt },
      el("option", { value: "0", text: `${pctText(u.server_compact_at)} (server default)` }),
      [...new Set([...steps, ...(own ? [own] : [])])].sort((a, b) => b - a).map((v) => el("option", { value: String(v), text: pctText(v) })));
    sel.value = String(own);
    sel.addEventListener("change", async () => {
      try { await opts.setCompactAt(Number(sel.value)); toast(`Auto-compact at ${sel.selectedOptions[0].textContent}`); await draw(pop); }
      catch (e) { toast(errorText(e), "error"); sel.value = String(own); }
    });

    const busy = opts.busy && opts.busy();
    const compactBtn = opts.compact ? el("button", { type: "button", class: "btn sm", disabled: !u.can_compact || busy,
      title: busy ? "Wait until the current turn has finished" : u.can_compact ? "Summarize older messages now with the same model" : "Nothing old enough to summarize yet: the most recent messages are always kept" },
    icon("layers"), el("span", { text: "Compact now" })) : null;
    if (compactBtn) {
      compactBtn.addEventListener("click", async () => {
        compactBtn.disabled = true;
        compactBtn.lastChild.textContent = "Summarizing…";
        try {
          const after = await opts.compact();
          toast(`Summarized: ${fmtNum(u.tokens)} → ${fmtNum(after.tokens)} tokens`);
          if (opts.onCompacted) opts.onCompacted(after);
          await draw(pop);
        } catch (e) { toast(errorText(e), "error"); compactBtn.disabled = false; compactBtn.lastChild.textContent = "Compact now"; }
      });
    }
    const until = u.window > 0 ? (u.until_compact > 0 ? `${fmtNum(u.until_compact)} tokens until auto-compact`
      : "Past the auto-compact point: older messages are summarized before the next model call") : "This model's context window isn't known.";
    // replaceChildren would print a null as text: drop the empty slots.
    pop.replaceChildren(...[
      el("div", { class: "ctx-head" }, el("strong", { text: "Context" }), el("span", { class: "muted sm", text: `${pct.toFixed(1)}% used` })),
      el("p", { class: "muted sm", text: `${fmtNum(u.tokens)} of ${fmtNum(u.window)} tokens` }),
      stack,
      el("div", { class: "ctx-setting" }, el("span", { text: "Auto-compact at" }), sel),
      rows,
      ...lists,
      el("p", { class: "ctx-until", text: until }),
      u.compacted_before ? el("p", { class: "muted sm", text: u.summarized_messages
        ? `${fmtNum(u.summarized_messages)} earlier messages are sent as a summary. They still show here; editing one of them starts a branch without it.`
        : "Earlier messages have been summarized." }) : null,
      el("div", { class: "ctx-foot" }, el("span", { class: "muted xs", text: `Estimated · updated ${new Date().toLocaleTimeString()}` }), compactBtn),
    ].filter(Boolean));
  }

  function refreshLabel(u) {
    const pct = Math.min(100, u.percent || 0);
    label.textContent = `${pct.toFixed(0)}%`;
    node.classList.toggle("warn", u.window > 0 && pct >= u.compact_at * 100);
    node.title = `Context: ${pct.toFixed(1)}% of ${fmtNum(u.window)} tokens used (estimate). Click for details.`;
  }

  refresh();
  return { node, refresh };
}
