// Plugins: the tools and MCP servers the agent can use.
"use strict";

import { el, icon, api, badge, emptyState } from "../lib.js";
import { route, setMain, page, isAdmin, helpLink } from "../shell.js";

const DECISION = { allow: ["Runs automatically", "allow"], ask: ["Asks for approval", "ask"], deny: ["Blocked", "deny"] };

route(/^#\/plugins$/, async () => {
  const data = await api("GET", "/v1/plugins");
  const builtin = data.tools.filter((t) => t.source !== "mcp");
  const toolRow = (t) => el("div", { class: "tool-row" },
    el("div", { class: "tool-main" }, el("code", { text: t.name }), t.read_only ? badge("read-only") : null, el("p", { class: "muted sm", text: t.description })),
    el("div", { class: "tool-policy", title: t.reason }, badge(DECISION[t.decision] ? DECISION[t.decision][0] : t.decision, t.decision)));
  const servers = data.servers.length ? el("div", { class: "card-grid" }, data.servers.map((s) => el("div", { class: "card" },
    el("div", { class: "card-head" }, el("div", { class: "card-icon" }, icon("plug")), el("h3", { text: s.name }), badge(s.status, s.status === "connected" ? "ok" : "failed")),
    el("p", { class: "muted sm", text: `${s.transport} · ${s.tools} tool${s.tools === 1 ? "" : "s"}${s.network ? ` · network: ${s.network}` : ""}` }),
    s.allowed_roles ? el("p", { class: "muted sm", text: `Roles: ${s.allowed_roles.length ? s.allowed_roles.join(", ") : "all"}` }) : null,
    el("div", { class: "tool-list" }, data.tools.filter((t) => t.server === s.name).map(toolRow)))))
    : emptyState("plug", "No MCP servers", isAdmin() ? "Add servers under mcp.servers in the server config. See Admin help." : "Your administrator hasn't connected any MCP servers.");
  const net = data.sandbox_network || { mode: "none" };
  const netText = { none: "Commands in the sandbox have no network access.", bridge: "Commands in the sandbox have full network access.",
    proxy: `Commands in the sandbox can reach only these hosts (ports ${(net.allowed_ports || []).join(", ")}). Projects can narrow this list.` };
  const network = el("div", { class: "card" },
    el("div", { class: "card-head" }, el("div", { class: "card-icon" }, icon("shield")), el("h3", { text: "Sandbox network" }), badge(net.mode)),
    el("p", { class: "muted sm", text: netText[net.mode] || net.mode }),
    net.mode === "proxy" ? el("div", { class: "host-list" }, (net.allowed_hosts || []).map((h) => el("code", { text: h }))) : null);
  const subs = data.subagents || [];
  const subagents = subs.length ? el("div", { class: "tool-list card" }, subs.map((a) => el("div", { class: "tool-row" },
    el("div", { class: "tool-main" }, el("code", { text: a.name }), a.built_in ? badge("built-in") : badge("server"),
      el("p", { class: "muted sm", text: [a.description, a.model ? `model ${a.model}` : "", a.tools && a.tools.length ? `tools: ${a.tools.join(", ")}` : ""].filter(Boolean).join(" · ") })))))
    : el("p", { class: "muted", text: "Subagents are turned off on this server." });
  setMain(page("Plugins", [helpLink("plugins")],
    el("p", { class: "lead", text: `Tools the agent can call. The policy decides whether each call runs, asks you first or is blocked (default for unlisted tools: ${data.policy_default}). MCP tools always go through the same policy.` }),
    el("section", {}, el("h2", { text: "Built-in tools" }), el("div", { class: "tool-list card" }, builtin.map(toolRow))),
    el("section", {}, el("div", { class: "title-row" }, el("h2", { text: "Subagents" }), helpLink("subagents")),
      el("p", { class: "muted sm", text: "The agent can hand a task to a subagent with run_subagent. Projects can add their own under Projects → Subagents." }), subagents),
    el("section", {}, el("h2", { text: "Sandbox network" }), network),
    el("section", {}, el("h2", { text: "MCP servers" }), servers)));
});
