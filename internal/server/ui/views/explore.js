// Explore: models and a gallery of starter templates.
"use strict";

import { el, icon, api, fmtNum, badge } from "../lib.js";
import { state, route, setMain, page, go, canCreate, helpLink } from "../shell.js";

route(/^#\/explore$/, async (_, q) => {
  const data = await api("GET", "/v1/explore");
  const cats = ["All", ...new Set(data.templates.map((t) => t.category || "General"))];
  let cat = q.get("c") && cats.includes(q.get("c")) ? q.get("c") : "All";
  const chips = el("div", { class: "chips", role: "tablist" });
  const grid = el("div", { class: "card-grid" });
  const use = (t) => { state.draft = { prompt: t.prompt, system_prompt: t.system_prompt, verify: t.verify_commands, title: t.name }; go("#/new"); };
  const paint = () => {
    chips.replaceChildren(...cats.map((c) => el("button", { type: "button", role: "tab", class: "chip", "aria-selected": String(c === cat), text: c, onclick: () => { cat = c; paint(); } })));
    grid.replaceChildren(...data.templates.filter((t) => cat === "All" || (t.category || "General") === cat).map((t) => el("div", { class: "card template" },
      el("div", { class: "card-head" }, el("div", { class: "card-icon" }, icon("sparkle")), el("h3", { text: t.name })),
      el("p", { class: "muted", text: t.description }),
      el("div", { class: "card-foot" }, badge(t.category || "General"), t.verify_commands && t.verify_commands.length ? badge("verifies") : null, el("div", { class: "grow" }),
        canCreate() ? el("button", { type: "button", class: "btn sm primary", onclick: () => use(t) }, icon("play"), el("span", { text: "Use template" })) : null))));
  };
  paint();
  setMain(page("Explore", [helpLink("explore")],
    el("section", {}, el("h2", { text: "Templates" }), el("p", { class: "muted", text: "Starting points for common tasks. Using one fills in the New page so you can adjust it before starting." }), chips, grid),
    el("section", {}, el("h2", { text: "Models" }),
      el("div", { class: "card-grid" }, data.models.map((m) => el("div", { class: "card" },
        el("div", { class: "card-head" }, el("div", { class: "card-icon" }, icon("cpu")), el("h3", { text: m.alias })),
        el("p", { class: "muted sm", text: `${m.provider} · ${m.model}` }),
        el("div", { class: "card-foot" }, badge(`${fmtNum(m.context_window)} tokens`), m.prompt_cache ? badge("prompt caching", "ok") : null))))),
    el("p", { class: "muted sm", text: data.streaming ? "Replies stream as they are written." : "Streaming is turned off on this server." })));
});
