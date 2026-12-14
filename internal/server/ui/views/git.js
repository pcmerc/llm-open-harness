// Git accounts, and the repository picker used by New session and projects.
"use strict";

import { el, icon, api, seg, relTime, form, field, toast, errorText, modal, confirmDialog, emptyState, badge, debounce } from "../lib.js";
import { state, route, setMain, page, helpLink } from "../shell.js";

export const gitOn = () => !!(state.me && state.me.git);

const RESULTS = {
  connected: ["Connected.", "info"],
  browser: ["The sign-in was started in another browser or tab. Start it again here.", "error"],
  expired: ["The sign-in took too long. Try again.", "error"],
  denied: ["The sign-in was cancelled.", "error"],
  failed: ["The sign-in didn't work. Try again, or ask your admin to check the app settings.", "error"],
};

route(/^#\/git$/, async (_, q) => {
  const r = RESULTS[q.get("result")];
  if (r) { toast(r[0], r[1]); history.replaceState(null, "", "#/git"); }
  const list = el("div", { class: "list" });
  setMain(page(el("div", { class: "title-row" }, el("h1", { text: "Git accounts" }), helpLink("git")), null,
    el("p", { class: "lead", text: "Connect a Git host so Code sessions can clone your repositories, push a new branch and open a pull request. Your token stays on the server: the agent's sandbox never sees it." }),
    list));
  if (!gitOn()) { list.append(emptyState("git", "Git is turned off", "An admin can turn on Git repositories in the server configuration.")); return; }

  async function load() {
    const hosts = await api("GET", "/v1/git/hosts");
    if (!hosts.length) { list.replaceChildren(emptyState("git", "No Git hosts", "An admin adds Git hosts in the server configuration.")); return; }
    list.replaceChildren(...hosts.map(hostCard));
  }

  function hostCard(h) {
    const status = h.connected
      ? el("p", {}, badge("Connected", "ok"), " ", el("span", { text: `as ${h.login}` }), el("span", { class: "muted sm", text: ` · ${h.kind === "oauth" ? "signed in" : "access token"} · ${relTime(h.since)}` }))
      : el("p", { class: "muted", text: "Not connected." });
    const actions = el("div", { class: "row-actions" });
    if (h.oauth) {
      actions.append(el("button", { type: "button", class: `btn ${h.connected ? "" : "primary"}`, onclick: async () => {
        try {
          const r = await api("POST", `/v1/git/hosts/${seg(h.name)}/connect`);
          const u = new URL(r.url);
          if (u.protocol !== "https:" && u.protocol !== "http:") throw new Error("unexpected sign-in address");
          location.assign(u.href);
        } catch (e) { toast(errorText(e), "error"); }
      } }, icon("git"), el("span", { text: h.connected ? "Sign in again" : `Sign in to ${h.name}` })));
    }
    if (h.tokens) {
      actions.append(el("button", { type: "button", class: "btn", onclick: () => tokenDialog(h) }, icon("key"), el("span", { text: "Use an access token" })));
    }
    if (h.connected) {
      actions.append(el("button", { type: "button", class: "btn danger", onclick: async () => {
        if (!await confirmDialog("Disconnect", `Disconnect ${h.name}? Sessions that use it can't push or open pull requests until you connect again.`, "Disconnect", true)) return;
        try { await api("DELETE", `/v1/git/hosts/${seg(h.name)}`); toast("Disconnected"); await load(); } catch (e) { toast(errorText(e), "error"); }
      } }, el("span", { text: "Disconnect" })));
    }
    return el("div", { class: "card" },
      el("div", { class: "git-host-head" }, el("h2", { text: h.name }), badge(h.type === "gitlab" ? "GitLab" : "GitHub")),
      el("p", { class: "muted sm", text: h.url }), status, actions);
  }

  async function tokenDialog(h) {
    const tok = el("input", { name: "token", type: "password", autocomplete: "off", required: true, maxlength: 1024, autofocus: true });
    const hint = h.type === "gitlab"
      ? "A personal, group or project access token with the api scope."
      : "A fine-grained token with Contents (read and write) and Pull requests (read and write) on the repositories you'll use.";
    const ok = await modal(`Access token for ${h.name}`, (close) => form({}, async (f) => {
      const r = await api("PUT", `/v1/git/hosts/${seg(h.name)}/token`, { token: f.elements.token.value });
      f.reset();
      close(r);
    }, field("Token", tok, `${hint} It's checked with ${h.name}, then stored encrypted.`),
    el("div", { class: "actions" }, el("button", { type: "submit", class: "btn primary", text: "Connect" }))));
    if (ok) { toast(`Connected as ${ok.login}`); await load(); }
  }

  await load();
});

// pickRepo asks for a host, a repository and an optional branch. It
// resolves with {host, repo, branch}, null for "no repository", or
// undefined when cancelled.
export async function pickRepo(current) {
  const hosts = await api("GET", "/v1/git/hosts");
  const usable = hosts.filter((h) => h.connected);
  return modal("Repository", (close) => {
    if (!usable.length) {
      return el("div", {}, el("p", { class: "muted", text: "Connect a Git account first." }),
        el("div", { class: "actions" }, el("a", { class: "btn primary", href: "#/git", onclick: () => close(undefined), text: "Git accounts" })));
    }
    const hostSel = el("select", { name: "host", "aria-label": "Git host" }, usable.map((h) => el("option", { value: h.name, text: `${h.name} (${h.login})` })));
    if (current && usable.some((h) => h.name === current.host)) hostSel.value = current.host;
    const repo = el("input", { name: "repo", required: true, maxlength: 300, placeholder: "owner/name", value: (current && current.repo) || "", autocomplete: "off", spellcheck: "false" });
    const branch = el("input", { name: "branch", maxlength: 250, placeholder: "Default branch", value: (current && current.branch) || "", autocomplete: "off", spellcheck: "false" });
    const results = el("div", { class: "pick-list" });
    const search = debounce(async () => {
      let rs;
      try { rs = await api("GET", `/v1/git/hosts/${seg(hostSel.value)}/repos?q=${seg(repo.value.trim())}`); } catch (e) { results.replaceChildren(el("p", { class: "error sm", text: errorText(e) })); return; }
      results.replaceChildren(...rs.slice(0, 30).map((r) => el("button", { type: "button", class: "pick", onclick: () => { repo.value = r.name; branch.placeholder = r.default_branch || "Default branch"; results.replaceChildren(); } },
        el("strong", { text: r.name }), el("span", { class: "muted sm", text: [r.private ? "private" : "public", r.default_branch, r.can_push === false ? "read-only" : "", r.description].filter(Boolean).join(" · ") }))));
      if (!rs.length) results.replaceChildren(el("p", { class: "muted sm", text: "No repositories match." }));
    }, 300);
    repo.addEventListener("input", search);
    hostSel.addEventListener("change", search);
    search();
    return form({}, async (f) => close({ host: hostSel.value, repo: f.elements.repo.value.trim(), branch: f.elements.branch.value.trim() }),
      field("Host", hostSel), field("Repository", repo, "Type to search, or enter owner/name."), results,
      field("Branch", branch, "The branch to start from. The agent pushes to a new branch of its own."),
      el("div", { class: "actions" },
        current ? el("button", { type: "button", class: "btn", text: "No repository", onclick: () => close(null) }) : null,
        el("button", { type: "submit", class: "btn primary", text: "Use repository" })));
  });
}

export const repoLabel = (r) => (r && r.host ? `${r.repo}${r.branch ? `@${r.branch}` : ""}` : "No repository");
