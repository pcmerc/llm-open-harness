// Multi-factor authentication: the second step of a sign-in (#/mfa), the
// Security page (#/security) and the "confirm it's you" dialog that
// actions needing a recent check open.
"use strict";

import { el, fill, icon, api, seg, APIError, fmtTime, relTime, form, field, toast, errorText, confirmDialog, modal, copyText, setRecheckHandler } from "../lib.js";
import { state, route, setMain, page, go, helpLink } from "../shell.js";

const KIND_NAMES = { totp: "Authenticator app", passkey: "Passkey" };
const passkeysWork = () => typeof window.PublicKeyCredential === "function" && !!(navigator.credentials && navigator.credentials.create);

// ---------- passkeys: WebAuthn JSON <-> browser objects ----------

function fromB64u(s) {
  let b = String(s).replace(/-/g, "+").replace(/_/g, "/");
  while (b.length % 4) b += "=";
  return Uint8Array.from(atob(b), (c) => c.charCodeAt(0)).buffer;
}

function toB64u(buf) {
  let s = "";
  for (const b of new Uint8Array(buf)) s += String.fromCharCode(b);
  return btoa(s).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

// clean drops null members, which the browser's WebAuthn dictionaries refuse.
function clean(o) {
  const out = {};
  for (const [k, v] of Object.entries(o || {})) if (v !== null && v !== undefined) out[k] = v;
  return out;
}

const credList = (xs) => (xs || []).map((c) => ({ ...clean(c), id: fromB64u(c.id) }));

async function createPasskey(options) {
  const p = clean(options.publicKey);
  p.challenge = fromB64u(p.challenge);
  p.user = { ...p.user, id: fromB64u(p.user.id) };
  if (p.excludeCredentials) p.excludeCredentials = credList(p.excludeCredentials);
  const c = await navigator.credentials.create({ publicKey: p });
  const r = c.response;
  return {
    id: c.id, rawId: toB64u(c.rawId), type: c.type,
    authenticatorAttachment: c.authenticatorAttachment || undefined,
    clientExtensionResults: c.getClientExtensionResults ? c.getClientExtensionResults() : {},
    response: {
      clientDataJSON: toB64u(r.clientDataJSON), attestationObject: toB64u(r.attestationObject),
      transports: r.getTransports ? r.getTransports() : undefined,
    },
  };
}

async function getPasskey(options) {
  const p = clean(options.publicKey);
  p.challenge = fromB64u(p.challenge);
  if (p.allowCredentials) p.allowCredentials = credList(p.allowCredentials);
  const c = await navigator.credentials.get({ publicKey: p });
  const r = c.response;
  return {
    id: c.id, rawId: toB64u(c.rawId), type: c.type,
    authenticatorAttachment: c.authenticatorAttachment || undefined,
    clientExtensionResults: c.getClientExtensionResults ? c.getClientExtensionResults() : {},
    response: {
      clientDataJSON: toB64u(r.clientDataJSON), authenticatorData: toB64u(r.authenticatorData),
      signature: toB64u(r.signature), userHandle: r.userHandle ? toB64u(r.userHandle) : undefined,
    },
  };
}

// passkeyError turns the browser's refusals into something readable.
function passkeyError(e) {
  if (e && e.name === "NotAllowedError") return "The passkey request was cancelled or timed out.";
  if (e && e.name === "InvalidStateError") return "This passkey is already set up for your account.";
  if (e && e.name === "SecurityError") return "Passkeys need this site's address (server.public_url) to match the browser's.";
  return errorText(e);
}

const codeOf = (e) => (e instanceof APIError && e.data && e.data.code) || "";

// ---------- shared pieces ----------

const codeInput = (name, label) => el("input", { name, required: true, autocomplete: "one-time-code", inputmode: "numeric",
  pattern: "[0-9 ]{6,7}", maxlength: 7, placeholder: "123456", "aria-label": label, class: "otp" });

// answerBox asks for one of the person's factors: a passkey, an
// authenticator code or a recovery code. verify(body) sends the answer.
function answerBox({ have, passkeyOptions, verify, onDone, onExpired }) {
  const err = el("div", { class: "form-error", role: "alert" });
  const show = (e) => {
    if (codeOf(e) === "mfa_expired" && onExpired) { onExpired(); return; }
    err.replaceChildren(el("p", { class: "error", text: e instanceof APIError ? errorText(e) : passkeyError(e) }));
  };
  const send = async (body) => { err.replaceChildren(); onDone(await verify(body)); };
  const parts = [];
  if (have.passkey && passkeysWork()) {
    const btn = el("button", { type: "button", class: "btn primary block" }, icon("lock"), el("span", { text: "Use a passkey" }));
    btn.onclick = async () => {
      btn.disabled = true;
      try { await send({ method: "passkey", credential: await getPasskey(await passkeyOptions()) }); } catch (e) { show(e); } finally { btn.disabled = false; }
    };
    parts.push(btn);
  }
  if (have.totp) {
    if (parts.length) parts.push(el("div", { class: "or", text: "or" }));
    parts.push(form({}, async (f) => {
      try { await send({ method: "totp", code: f.elements.code.value }); } catch (e) { f.elements.code.value = ""; show(e); }
    }, field("Code from your authenticator app", codeInput("code", "Authenticator code")),
    el("button", { type: "submit", class: "btn primary block", text: "Verify" })));
  }
  const recovery = form({ hidden: true }, async (f) => {
    try { await send({ method: "recovery", code: f.elements.rcode.value }); } catch (e) { f.elements.rcode.value = ""; show(e); }
  }, field("Recovery code", el("input", { name: "rcode", required: true, autocomplete: "off", spellcheck: "false", placeholder: "xxxxx-xxxxx", maxlength: 40 }),
    "Each recovery code works once."),
  el("button", { type: "submit", class: "btn block", text: "Use recovery code" }));
  const toggle = el("button", { type: "button", class: "link sm", text: "Use a recovery code instead", onclick: () => {
    recovery.hidden = !recovery.hidden;
    toggle.textContent = recovery.hidden ? "Use a recovery code instead" : "Hide recovery code";
    if (!recovery.hidden) recovery.querySelector("input").focus();
  } });
  if (have.passkey && !passkeysWork()) parts.push(el("p", { class: "muted sm", text: "This browser can't use passkeys." }));
  return el("div", { class: "mfa-answer" }, ...parts, el("div", { class: "mfa-alt" }, toggle), recovery, err);
}

// setupBox sets up a passkey or an authenticator app. begin(kind) and
// finish(body) talk to the server; onDone gets finish's answer.
function setupBox({ allowed, begin, finish, onDone, onExpired, first }) {
  const box = el("div", { class: "mfa-setup" });
  const err = el("div", { class: "form-error", role: "alert" });
  const show = (e) => {
    if (codeOf(e) === "mfa_expired" && onExpired) { onExpired(); return; }
    err.replaceChildren(el("p", { class: "error", text: e instanceof APIError ? errorText(e) : passkeyError(e) }));
  };
  const name = (ph) => el("input", { name: "fname", maxlength: 60, autocomplete: "off", placeholder: ph });
  const choose = () => {
    err.replaceChildren();
    const opts = [];
    if (allowed.passkey && passkeysWork()) {
      opts.push(el("button", { type: "button", class: "mfa-choice", onclick: passkey },
        icon("lock"), el("span", { class: "mfa-choice-text" }, el("strong", { text: "Passkey" }),
          el("span", { class: "muted sm", text: "Your device's fingerprint, face or PIN, or a security key. Can't be phished." }))));
    }
    if (allowed.totp) {
      opts.push(el("button", { type: "button", class: "mfa-choice", onclick: totp },
        icon("key"), el("span", { class: "mfa-choice-text" }, el("strong", { text: "Authenticator app" }),
          el("span", { class: "muted sm", text: "A 6-digit code from an app such as 1Password, Bitwarden, Google or Microsoft Authenticator." }))));
    }
    if (!opts.length) opts.push(el("p", { class: "error", text: allowed.passkey ? "This browser can't use passkeys, and the server allows nothing else. Try another browser." : "The server allows no factor you can set up here." }));
    box.replaceChildren(el("p", { class: "muted", text: first ? "Choose your second factor. You can add more later under Security." : "Choose what to add." }), ...opts, err);
  };
  async function passkey() {
    const n = name("e.g. Laptop");
    const submit = el("button", { type: "submit", class: "btn primary", text: "Create passkey" });
    box.replaceChildren(form({}, async (f) => {
      try {
        const b = await begin("passkey");
        const credential = await createPasskey(b.options);
        onDone(await finish({ kind: "passkey", name: f.elements.fname.value, credential }));
      } catch (e) { show(e); }
    }, field("Name (optional)", n, "Helps you tell your passkeys apart."),
    el("div", { class: "actions" }, el("button", { type: "button", class: "btn ghost", text: "Back", onclick: choose }), submit)), err);
    n.focus();
  }
  async function totp() {
    let b;
    try { b = await begin("totp"); } catch (e) { show(e); return; }
    const secret = String(b.secret).replace(/(.{4})/g, "$1 ").trim();
    fill(box,
      el("ol", { class: "mfa-steps" },
        el("li", { text: "Open your authenticator app and add an account." }),
        el("li", {}, el("span", { text: "Scan this QR code, or type the key below." })),
        el("li", { text: "Enter the 6-digit code the app shows." })),
      b.qr ? el("img", { class: "mfa-qr", src: b.qr, alt: "QR code for your authenticator app", width: 200, height: 200 }) : null,
      el("div", { class: "mfa-secret" }, el("code", { text: secret }),
        el("button", { type: "button", class: "btn sm", onclick: () => copyText(b.secret) }, icon("copy"), el("span", { text: "Copy key" }))),
      form({}, async (f) => {
        try { onDone(await finish({ kind: "totp", name: f.elements.fname.value, code: f.elements.code.value })); } catch (e) { f.elements.code.value = ""; show(e); }
      }, field("Code", codeInput("code", "Code from the app")), field("Name (optional)", name("e.g. Phone")),
      el("div", { class: "actions" }, el("button", { type: "button", class: "btn ghost", text: "Back", onclick: choose }),
        el("button", { type: "submit", class: "btn primary", text: "Verify and turn on" }))),
      err);
    box.querySelector("input[name=code]").focus();
  }
  choose();
  return box;
}

// codesBox shows new recovery codes once.
function codesBox(codes, onContinue, label = "I've saved them") {
  const text = codes.join("\n") + "\n";
  const save = el("a", { class: "btn sm", download: "open-harness-recovery-codes.txt" }, icon("download"), el("span", { text: "Download" }));
  const url = URL.createObjectURL(new Blob([text], { type: "text/plain" }));
  save.href = url;
  return el("div", { class: "mfa-codes" },
    el("p", { class: "lead", text: "Save your recovery codes" }),
    el("p", { class: "muted sm", text: "Each one signs you in once if you lose your passkey or phone. They won't be shown again; keep them somewhere safe, such as a password manager." }),
    el("ul", { class: "codes" }, ...codes.map((c) => el("li", {}, el("code", { text: c })))),
    el("div", { class: "row-actions" },
      el("button", { type: "button", class: "btn sm", onclick: () => copyText(text) }, icon("copy"), el("span", { text: "Copy" })), save),
    el("button", { type: "button", class: "btn primary block", text: label, onclick: () => { URL.revokeObjectURL(url); onContinue(); } }));
}

function lowCodes(r) {
  if (r && typeof r.recovery_left === "number" && r.recovery_left <= 3) {
    toast(r.recovery_left ? `${r.recovery_left} recovery codes left. Make new ones under Security.` : "That was your last recovery code. Make new ones under Security.", "error");
  }
}

const minutes = (n) => (n === 1 ? "minute" : `${n} minutes`);

const counts = (factors) => {
  const have = { totp: 0, passkey: 0 };
  for (const f of factors || []) have[f.kind] = (have[f.kind] || 0) + 1;
  return have;
};

// ---------- #/mfa: the second step of a sign-in ----------

route(/^#\/mfa$/, async () => {
  const box = el("div", { class: "mfa-body" });
  const head = el("p", { class: "muted" });
  setMain(el("div", { class: "login-wrap" }, el("div", { class: "login card mfa-card" },
    el("div", { class: "login-brand" }, el("span", { class: "logo lg" }, icon("lock")), el("h1", { text: "Two-step sign-in" })),
    head, box)));
  const expired = () => {
    head.textContent = "";
    box.replaceChildren(el("p", { text: "This sign-in step has ended: it lasts 10 minutes, and too many wrong answers end it." }),
      el("a", { class: "btn primary block", href: "#/login", text: "Sign in again" }));
  };
  let st;
  try { st = await api("GET", "/auth/mfa", undefined, { quiet401: true }); } catch (_) { expired(); return; }
  const cancel = el("button", { type: "button", class: "link sm", text: "Cancel sign-in", onclick: async () => {
    try { await api("POST", "/auth/mfa/cancel", undefined, { quiet401: true }); } catch (_) { /* already gone */ }
    go("#/login");
  } });

  const done = (r) => {
    lowCodes(r);
    const next = () => {
      if (r.code) {
        head.textContent = `Signed in as ${st.email}.`;
        const cmd = `harness login --code ${r.code}`;
        box.replaceChildren(el("p", { text: "Paste this one-time command into your terminal within 2 minutes:" }),
          el("div", { class: "mfa-secret" }, el("code", { text: cmd }),
            el("button", { type: "button", class: "btn sm", onclick: () => copyText(cmd) }, icon("copy"), el("span", { text: "Copy" }))));
        return;
      }
      if (r.redirect === "/ui/") { state.me = null; go("#/new"); return; }
      // The CLI's loopback listener; nothing else is followed.
      if (/^http:\/\/127\.0\.0\.1:\d{1,5}\/callback\?/.test(r.redirect || "")) {
        head.textContent = "Signed in. You can go back to your terminal.";
        box.replaceChildren();
        location.assign(r.redirect);
        return;
      }
      toast("Signed in", "info");
      go("#/new");
    };
    if (r.recovery_codes) { head.textContent = "Your second factor is on."; box.replaceChildren(codesBox(r.recovery_codes, next)); return; }
    next();
  };

  if (st.setup) {
    head.textContent = `${st.email}: this server asks for a second factor at sign-in. Set one up now.`;
    box.replaceChildren(setupBox({ allowed: st.allowed, first: true, onExpired: expired, onDone: done,
      begin: (kind) => api("POST", "/auth/mfa/setup", { kind }, { quiet401: true }),
      finish: (b) => api("POST", "/auth/mfa/setup/finish", b, { quiet401: true }) }), el("div", { class: "mfa-alt" }, cancel));
    return;
  }
  head.textContent = `Confirm it's you, ${st.email}.`;
  box.replaceChildren(answerBox({ have: st.have, onExpired: expired, onDone: done,
    passkeyOptions: () => api("POST", "/auth/mfa/passkey", undefined, { quiet401: true }),
    verify: (b) => api("POST", "/auth/mfa/verify", b, { quiet401: true }) }),
  el("p", { class: "muted sm", text: "Lost your factors and recovery codes? Ask an administrator to reset your two-step sign-in." }),
  el("div", { class: "mfa-alt" }, cancel));
});

// ---------- "confirm it's you" ----------

let rechecking = null;
setRecheckHandler(() => {
  if (!rechecking) rechecking = recheck().finally(() => { rechecking = null; });
  return rechecking;
});

async function recheck() {
  let m;
  try { m = await api("GET", "/v1/me/mfa"); } catch (_) { return false; }
  const have = counts(m.factors);
  const v = await modal("Confirm it's you", (close) => {
    const parts = [el("p", { class: "muted", text: `This action needs a check from the last ${minutes(m.recent_minutes)}.` })];
    if (have.totp || have.passkey) {
      parts.push(answerBox({ have,
        passkeyOptions: () => api("POST", "/v1/me/mfa/passkey"),
        verify: (b) => api("POST", "/v1/me/mfa/verify", b, { noRecheck: true }),
        onDone: (r) => { lowCodes(r); close(true); } }));
    }
    if (m.sso) {
      parts.push(el("p", { class: "muted sm", text: (have.totp || have.passkey ? "Or sign in again" : "Sign in again") + ` with ${m.sso}. You'll come back to the start page, and the action isn't done: try it again then.` }),
        el("a", { class: "btn block", href: `/auth/oidc/${seg(m.sso)}/login?web=1&fresh=1`, text: `Sign in again with ${m.sso}` }));
    } else if (!have.totp && !have.passkey) {
      parts.push(el("p", { text: "Set up a passkey or authenticator app under Security first." }),
        el("a", { class: "btn block", href: "#/security", text: "Open Security", onclick: () => close(false) }));
    }
    return el("div", { class: "mfa-recheck" }, ...parts);
  });
  return v === true;
}

// ---------- #/security ----------

route(/^#\/security$/, async () => {
  const status = el("div", { class: "card mfa-sec" });
  const list = el("div", { class: "card flush" });
  const codes = el("div", { class: "card mfa-sec" });
  const extra = el("div");
  setMain(page(el("div", { class: "title-row" }, el("h1", { text: "Security" }), helpLink("security")), null,
    el("p", { class: "lead", text: "Your second factors: what you use, after your password or SSO, to prove it's you." }),
    extra, status, list, codes));
  async function load() {
    let m;
    try { m = await api("GET", "/v1/me/mfa"); } catch (e) {
      if (!(e instanceof APIError && e.data && e.data.code === "mfa_off")) throw e;
      fill(status, el("h2", { text: "Two-step sign-in" }), el("p", { text: "Two-step sign-in is turned off on this server." }));
      list.hidden = codes.hidden = true;
      return;
    }
    const have = counts(m.factors);
    const session = m.auth === "session";
    const method = m.method ? (m.method.startsWith("sso:") ? `through ${m.method.slice(4)}` : `with ${KIND_NAMES[m.method] || (m.method === "recovery" ? "a recovery code" : m.method)}`) : "";
    fill(status, el("h2", { text: "Two-step sign-in" }),
      el("p", { text: m.required ? "This server asks everyone for a second factor at every sign-in."
        : m.factors.length ? "It's on for your account: your sign-ins ask for one of your factors. Remove them all to turn it off."
          : "It's off for your account. Add a passkey or authenticator app to turn it on: your sign-ins then ask for it." }),
      session && method ? el("p", { class: "muted sm", text: `This browser session passed it ${method}${m.at ? `, ${relTime(m.at)}` : ""}.` }) : null,
      session && m.fresh_until ? el("p", { class: "muted sm", text: `Actions such as creating API keys or changing these settings need a check from the last ${minutes(m.recent_minutes)}; ${new Date(m.fresh_until) > new Date() ? `yours is good until ${fmtTime(m.fresh_until)}` : "you'll be asked to confirm it's you"}.` }) : null,
      !session ? el("p", { class: "muted sm", text: "You're using an API key: sign in in the browser to change your factors." }) : null,
      m.locked_until ? el("p", { class: "error", text: `Too many wrong answers: checks are paused until ${fmtTime(m.locked_until)}.` }) : null);

    const add = session && m.factors.length < m.max_factors && (m.allowed.totp || m.allowed.passkey)
      ? el("button", { type: "button", class: "btn primary sm", onclick: addFactor }, icon("plus"), el("span", { text: "Add" })) : null;
    const rows = m.factors.map((f) => el("div", { class: "mfa-factor" },
      icon(f.kind === "passkey" ? "lock" : "key"),
      el("span", { class: "row-main" }, el("span", { class: "row-title", text: f.name || KIND_NAMES[f.kind] }),
        el("span", { class: "row-sub", text: `${KIND_NAMES[f.kind]} · added ${fmtTime(f.created_at)} · last used ${relTime(f.last_used_at)}` })),
      session ? el("button", { type: "button", class: "btn sm danger-ghost", text: "Remove", "aria-label": `Remove ${f.name}`, onclick: async () => {
        const last = m.factors.length === 1;
        if (!await confirmDialog("Remove factor", `Remove "${f.name}"? You can't use it to sign in after this.${last && !m.required ? " It's your last one, so two-step sign-in turns off for your account and your recovery codes stop working." : ""}`, "Remove", true)) return;
        try { await api("DELETE", `/v1/me/mfa/factors/${seg(f.id)}`); toast("Factor removed"); } catch (e) { toast(errorText(e), "error"); }
        await load();
      } }) : null));
    fill(list, el("div", { class: "card-head mfa-head" }, el("h2", { text: "Factors" }), add),
      rows.length ? el("div", { class: "list" }, ...rows) : el("p", { class: "muted mfa-none", text: "None yet." }));

    fill(codes, el("h2", { text: "Recovery codes" }),
      el("p", { text: have.totp + have.passkey ? `${m.recovery_left} of 10 left. Each one signs you in once if you lose your factors.` : "You get recovery codes with your first factor." }),
      session && have.totp + have.passkey ? el("button", { type: "button", class: "btn sm", text: "Make new codes", onclick: async () => {
        if (!await confirmDialog("Make new recovery codes?", "Your old codes stop working.", "Make new codes")) return;
        try {
          const r = await api("POST", "/v1/me/mfa/recovery");
          extra.replaceChildren(el("div", { class: "card callout" }, codesBox(r.recovery_codes, () => extra.replaceChildren(), "Done")));
          await load();
        } catch (e) { toast(errorText(e), "error"); }
      } }) : null);

    async function addFactor() {
      const r = await modal("Add a factor", (close) => setupBox({ allowed: m.allowed, first: !m.factors.length, onDone: close,
        begin: (kind) => api("POST", "/v1/me/mfa/factors", { kind }),
        finish: (b) => api("POST", "/v1/me/mfa/factors/finish", b) }));
      if (!r) return;
      toast(`${KIND_NAMES[r.factor.kind]} added`);
      if (r.recovery_codes) extra.replaceChildren(el("div", { class: "card callout" }, codesBox(r.recovery_codes, () => extra.replaceChildren(), "Done")));
      await load();
    }
  }
  await load();
});
