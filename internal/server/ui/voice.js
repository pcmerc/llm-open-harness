// Voice: speech input (the microphone button), reading answers aloud and
// hands-free conversation in Chat.
//
// Speech becomes text on the server when it has a transcription model.
// Otherwise users may opt in to the browser's own speech recognition, which
// can send their voice to the browser's maker. Recordings live in memory
// only: they are sent once, to be transcribed, and then dropped; the text
// lands in the message box for the user to check before sending.
//
// Answers are read by the server's speech model when it has one, or else
// by voices installed on this device (never the browser's online voices).

import { el, icon, csrfToken, toast, errorText, confirmDialog, APIError } from "./lib.js";
import { state, setPref } from "./shell.js";

const settings = () => (state.me && state.me.voice) || null;
const Recognition = () => window.SpeechRecognition || window.webkitSpeechRecognition || null;

// voiceOn reports whether the server offers any voice feature.
export const voiceOn = () => !!settings();

// inputMode says how speech can become text while talking to a model
// (local: it runs on the organization's own servers): "server", "browser"
// or null, with the reason when it can't.
export function inputMode(local) {
  const v = settings();
  if (!v) return { mode: null, why: "" };
  if (!navigator.mediaDevices && !Recognition()) return { mode: null, why: "This browser can't record audio (the page must be opened over https)." };
  if (v.transcription && !(local && v.transcription_not_for_local) && navigator.mediaDevices && window.MediaRecorder) return { mode: "server" };
  if (v.browser_recognition && Recognition()) {
    if (local) return { mode: null, why: "Voice input would send your voice outside your organization's servers, and this model runs on them." };
    return { mode: "browser" };
  }
  if (v.transcription && local) return { mode: null, why: "The speech model is a cloud service, and this model runs on your organization's servers." };
  if (v.transcription || v.browser_recognition) return { mode: null, why: "This browser can't record audio here." };
  return { mode: null, why: "" };
}

// outputMode says how an answer can be read aloud: "server", "device" or null.
export function outputMode(local) {
  const v = settings();
  if (!v) return null;
  if (v.speech && !(local && v.speech_not_for_local)) return "server";
  return "speechSynthesis" in window ? "device" : null;
}

// ---------- recording ----------

const RECORDING_TYPES = ["audio/webm;codecs=opus", "audio/ogg;codecs=opus", "audio/mp4", "audio/webm"];

// record captures one utterance from the microphone. It stops when stop()
// is called, after max seconds, or (with silenceMs) once the speaker has
// been quiet that long; with noSpeechMs it gives up when nobody speaks.
function record({ maxSeconds, silenceMs, noSpeechMs }) {
  let stopNow = () => {};
  let cancelled = false;
  const done = (async () => {
    const stream = await navigator.mediaDevices.getUserMedia({ audio: { echoCancellation: true, noiseSuppression: true, autoGainControl: true } });
    const type = RECORDING_TYPES.find((t) => window.MediaRecorder.isTypeSupported && MediaRecorder.isTypeSupported(t));
    const rec = new MediaRecorder(stream, type ? { mimeType: type } : undefined);
    const chunks = [];
    rec.addEventListener("dataavailable", (e) => { if (e.data && e.data.size) chunks.push(e.data); });
    // Silence detection: the loudness of the last 100 ms.
    const ctx = new AudioContext();
    const analyser = ctx.createAnalyser();
    analyser.fftSize = 2048;
    ctx.createMediaStreamSource(stream).connect(analyser);
    const buf = new Float32Array(analyser.fftSize);
    const started = performance.now();
    let heard = false;
    let lastLoud = started;
    let timer = 0;
    const finished = new Promise((resolve) => rec.addEventListener("stop", resolve, { once: true }));
    stopNow = () => { if (rec.state !== "inactive") rec.stop(); };
    timer = setInterval(() => {
      analyser.getFloatTimeDomainData(buf);
      let sum = 0;
      for (const x of buf) sum += x * x;
      const now = performance.now();
      if (Math.sqrt(sum / buf.length) > 0.02) { heard = true; lastLoud = now; }
      if (now - started > maxSeconds * 1000) stopNow();
      else if (silenceMs && heard && now - lastLoud > silenceMs) stopNow();
      else if (noSpeechMs && !heard && now - started > noSpeechMs) stopNow();
    }, 100);
    rec.start(250);
    await finished;
    clearInterval(timer);
    stream.getTracks().forEach((t) => t.stop()); // release the microphone
    ctx.close().catch(() => {});
    const seconds = (performance.now() - started) / 1000;
    if (cancelled || !heard) { chunks.length = 0; return null; }
    const blob = new Blob(chunks, { type: rec.mimeType || type || "audio/webm" });
    chunks.length = 0;
    return { blob, seconds: Math.min(seconds, maxSeconds) };
  })();
  return { done, stop: () => stopNow(), cancel: () => { cancelled = true; stopNow(); } };
}

// transcribe sends a recording to the server and returns its text. The
// browser drops the recording once the request is done.
async function transcribe(blob, model, seconds) {
  const res = await fetch(`/v1/voice/transcriptions?model=${encodeURIComponent(model || "")}&seconds=${seconds.toFixed(1)}`, {
    method: "POST", credentials: "same-origin", body: blob,
    headers: { "Content-Type": blob.type || "audio/webm", "Accept": "application/json", "X-CSRF-Token": csrfToken() } });
  let data = null;
  try { data = await res.json(); } catch (_) { /* non-JSON */ }
  if (!res.ok) throw new APIError(res.status, (data && data.error) || res.statusText, data);
  return (data && data.text) || "";
}

// browserConsent asks once before the browser's recognition is used.
async function browserConsent() {
  const prefs = state.prefs.voice || {};
  if (prefs.browser_ok) return true;
  const ok = await confirmDialog("Use your browser's speech recognition?",
    "This server has no speech model of its own, so your browser would turn your speech into text. Most browsers do that on their maker's servers (Google for Chrome, Apple for Safari, Microsoft for Edge), outside your organization's controls. Use it only for what you would be comfortable sending there.",
    "Use browser recognition");
  if (ok) setPref("voice", { ...prefs, browser_ok: true });
  return ok;
}

// recognize turns speech into text with the browser's own recognition.
function recognize({ handsFree }) {
  const SR = Recognition();
  const r = new SR();
  r.lang = navigator.language || "en-US";
  r.interimResults = false;
  r.continuous = !handsFree;
  r.maxAlternatives = 1;
  let text = "";
  let cancelled = false;
  const done = new Promise((resolve, reject) => {
    r.addEventListener("result", (e) => {
      for (let i = e.resultIndex; i < e.results.length; i++) if (e.results[i].isFinal) text += `${text ? " " : ""}${e.results[i][0].transcript.trim()}`;
    });
    r.addEventListener("error", (e) => {
      if (e.error === "no-speech" || e.error === "aborted") return;
      reject(new Error(e.error === "not-allowed" ? "The microphone is blocked for this site" : `Speech recognition failed (${e.error})`));
    });
    r.addEventListener("end", () => resolve(cancelled ? "" : text));
  });
  r.start();
  return { done, stop: () => r.stop(), cancel: () => { cancelled = true; r.abort(); } };
}

// listen turns one utterance into text: "" when nothing was said or it
// was cancelled. Hands-free listening ends by itself after a pause.
export function listen({ model, local, handsFree, onPhase }) {
  const { mode, why } = inputMode(local);
  if (!mode) return { done: Promise.reject(new Error(why || "Voice input isn't available")), stop() {}, cancel() {} };
  const phase = onPhase || (() => {});
  if (mode === "browser") {
    let inner = null;
    let cancelled = false;
    const done = (async () => {
      if (!await browserConsent()) return "";
      if (cancelled) return "";
      inner = recognize({ handsFree });
      phase("listening");
      return inner.done;
    })();
    return { done, stop: () => inner && inner.stop(), cancel: () => { cancelled = true; if (inner) inner.cancel(); } };
  }
  const v = settings();
  const rec = record({ maxSeconds: v.max_seconds || 120, silenceMs: handsFree ? 1400 : 0, noSpeechMs: handsFree ? 8000 : 0 });
  phase("listening");
  const done = rec.done.then(async (r) => {
    if (!r) return "";
    phase("transcribing");
    return transcribe(r.blob, model, r.seconds);
  }, (e) => {
    throw new Error(e && e.name === "NotAllowedError" ? "The microphone is blocked for this site: allow it in the browser's site settings" :
      e && e.name === "NotFoundError" ? "No microphone was found" : errorText(e));
  });
  return { done, stop: rec.stop, cancel: rec.cancel };
}

// micButton is the composer's microphone: click to talk, click again (or
// pause, in hands-free mode) to stop. The text is added to the message box.
// opts: {model(), local(), insert(text), disabled()}
export function micButton(opts) {
  const btn = el("button", { type: "button", class: "icon-btn mic-btn", "aria-pressed": "false" }, icon("mic"));
  let ctl = null;
  const setPhase = (p) => {
    btn.classList.toggle("listening", p === "listening");
    btn.classList.toggle("working", p === "transcribing");
    btn.setAttribute("aria-pressed", String(p === "listening"));
    btn.setAttribute("aria-label", p === "listening" ? "Stop and transcribe" : p === "transcribing" ? "Transcribing…" : "Voice input");
    if (p) btn.title = p === "listening" ? "Listening: click to stop (Esc cancels)" : "Turning your speech into text…";
    else refresh();
  };
  const refresh = () => {
    const { mode, why } = inputMode(opts.local());
    btn.hidden = !mode && !why;
    btn.disabled = !mode || (opts.disabled && opts.disabled());
    btn.title = !mode ? why : mode === "server" ? "Voice input: speak, then click again. The text goes into the message box for you to check; the recording isn't kept."
      : "Voice input with your browser's speech recognition (it may send your voice to the browser's maker)";
  };
  const onKey = (e) => { if (e.key === "Escape" && ctl) { e.preventDefault(); ctl.cancel(); } };
  btn.addEventListener("click", async () => {
    if (ctl) { ctl.stop(); return; }
    ctl = listen({ model: opts.model(), local: opts.local(), handsFree: false, onPhase: setPhase });
    document.addEventListener("keydown", onKey);
    try {
      const text = (await ctl.done).trim();
      if (text) opts.insert(text);
    } catch (e) { toast(errorText(e), "error"); }
    finally {
      ctl = null;
      document.removeEventListener("keydown", onKey);
      setPhase("");
    }
  });
  refresh();
  return { node: btn, refresh, stop: () => ctl && ctl.cancel() };
}

// insertInto adds dictated text to a textarea, after what is there.
export function insertInto(input, text) {
  const v = input.value;
  input.value = v && !/\s$/.test(v) ? `${v} ${text}` : `${v}${text}`;
  input.dispatchEvent(new Event("input"));
  input.focus();
}

// ---------- reading aloud ----------

// speechText turns Markdown into text worth hearing: code blocks, link
// targets and formatting marks are left out.
export function speechText(md) {
  return String(md || "")
    .replace(/<think>[\s\S]*?<\/think>/gi, " ")
    .replace(/```[\s\S]*?(```|$)/g, " (code omitted) ")
    .replace(/!\[([^\]]*)\]\([^)]*\)/g, "$1")
    .replace(/\[([^\]]+)\]\([^)]*\)/g, "$1")
    .replace(/https?:\/\/\S+/g, "(link)")
    .replace(/`([^`]*)`/g, "$1")
    .replace(/<[^>]+>/g, " ")
    .replace(/^\s{0,3}(#{1,6}|>|[-*+]|\d+[.)])\s+/gm, "")
    .replace(/^\s*\|?[-: |]+\|?\s*$/gm, "")
    .replace(/\|/g, ", ")
    .replace(/(\*\*|__|~~|\*|_)(?=\S)([^*_~\n]+?)\1/g, "$2")
    .replace(/[ \t]+/g, " ")
    .replace(/\n{2,}/g, "\n")
    .trim();
}

// chunks splits text at sentence ends into pieces of at most max characters.
function chunks(text, max) {
  const out = [];
  let cur = "";
  for (const s of text.match(/[^.!?。\n]+[.!?。]*\s*|\n/g) || [text]) {
    for (let piece = s; piece; piece = piece.slice(max)) {
      const p = piece.slice(0, max);
      if ((cur + p).length > max && cur) { out.push(cur.trim()); cur = ""; }
      cur += p;
    }
  }
  if (cur.trim()) out.push(cur.trim());
  return out;
}

let current = null; // what is being read now: one at a time

export function stopSpeaking() {
  if (current) current.cancel();
  current = null;
}

// localVoice is a voice installed on this device: the browser's online
// voices would send the text to their provider.
function localVoice() {
  const voices = speechSynthesis.getVoices().filter((v) => v.localService);
  const lang = (navigator.language || "en").toLowerCase();
  return voices.find((v) => v.default && v.lang.toLowerCase().startsWith(lang.slice(0, 2))) ||
    voices.find((v) => v.lang.toLowerCase() === lang) || voices.find((v) => v.lang.toLowerCase().startsWith(lang.slice(0, 2))) || voices[0] || null;
}

async function voicesReady() {
  if (speechSynthesis.getVoices().length) return;
  await new Promise((r) => { speechSynthesis.addEventListener("voiceschanged", r, { once: true }); setTimeout(r, 1500); });
}

// speak reads text aloud; done resolves when it has finished or stopped.
export function speak(markdown, { model, local, onEnd } = {}) {
  stopSpeaking();
  const text = speechText(markdown);
  let cancelled = false;
  let audio = null;
  let url = "";
  const mode = outputMode(local);
  const ctl = { cancel: () => {
    cancelled = true;
    if (audio) audio.pause();
    if (url) URL.revokeObjectURL(url);
    if (mode === "device") speechSynthesis.cancel();
  } };
  ctl.done = (async () => {
    if (!text) return;
    if (mode === "server") {
      const v = settings();
      const parts = chunks(text, v.speech_max_chars || 4000);
      const fetchPart = async (t) => {
        const res = await fetch("/v1/voice/speech", { method: "POST", credentials: "same-origin",
          headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() }, body: JSON.stringify({ text: t, model: model || "" }) });
        if (!res.ok) {
          let data = null;
          try { data = await res.json(); } catch (_) { /* audio or nothing */ }
          throw new APIError(res.status, (data && data.error) || res.statusText, data);
        }
        const blob = await res.blob();
        if (!blob.type.startsWith("audio/")) throw new Error("The speech model didn't return audio");
        return blob;
      };
      let next = fetchPart(parts[0]);
      for (let i = 0; i < parts.length && !cancelled; i++) {
        const blob = await next;
        if (i + 1 < parts.length) next = fetchPart(parts[i + 1]);
        if (cancelled) break;
        url = URL.createObjectURL(blob);
        audio = new Audio(url);
        await new Promise((resolve, reject) => {
          audio.addEventListener("ended", resolve, { once: true });
          audio.addEventListener("pause", resolve, { once: true });
          audio.addEventListener("error", () => reject(new Error("The audio couldn't be played")), { once: true });
          audio.play().catch(reject);
        });
        URL.revokeObjectURL(url);
        url = "";
      }
      if (cancelled) next.catch(() => {});
      return;
    }
    if (mode !== "device") throw new Error("Reading aloud isn't available in this browser");
    await voicesReady();
    const voice = localVoice();
    if (!voice) throw new Error("No voice is installed on this device for reading aloud (online browser voices aren't used)");
    for (const part of chunks(text, 220)) {
      if (cancelled) break;
      await new Promise((resolve) => {
        const u = new SpeechSynthesisUtterance(part);
        u.voice = voice;
        u.lang = voice.lang;
        u.addEventListener("end", resolve, { once: true });
        u.addEventListener("error", resolve, { once: true });
        speechSynthesis.speak(u);
      });
    }
  })().finally(() => {
    if (current === ctl) current = null;
    if (onEnd) onEnd();
  });
  current = ctl;
  return ctl;
}

// speakButton reads one answer aloud; click again to stop.
// opts: {model(), local()}
export function speakButton(getText, opts) {
  if (!voiceOn() || !outputMode(opts.local())) return null;
  const btn = el("button", { type: "button", class: "icon-btn sm", title: "Read aloud", "aria-label": "Read aloud", "aria-pressed": "false" }, icon("speaker"));
  let ctl = null;
  const idle = () => {
    ctl = null;
    btn.setAttribute("aria-pressed", "false");
    btn.replaceChildren(icon("speaker"));
    btn.title = "Read aloud";
  };
  btn.addEventListener("click", () => {
    if (ctl) { ctl.cancel(); idle(); return; }
    ctl = speak(getText(), { model: opts.model(), local: opts.local() });
    const mine = ctl;
    btn.setAttribute("aria-pressed", "true");
    btn.replaceChildren(icon("stop"));
    btn.title = "Stop reading";
    mine.done.catch((e) => toast(errorText(e), "error")).finally(() => { if (ctl === mine) idle(); });
  });
  return btn;
}

// ---------- hands-free conversation (Chat) ----------

// handsFree carries the mode from the new-chat page to the chat it opens.
const handsFree = { on: false, carry: false };

// conversation is the Hands-free toggle: listen, send what was said, read
// the answer aloud, listen again. Esc interrupts reading; turning it off
// (or leaving the page) stops everything.
// opts: {model(), local(), submit(text) → Promise<bool>, answer() → text, canRun()}
export function conversation(opts) {
  const status = el("span", { class: "hf-status muted sm", role: "status" });
  const btn = el("button", { type: "button", class: "chip-toggle", "aria-pressed": "false",
    title: "Hands-free: talk with the model. It listens, sends what you say, reads the answer aloud and listens again." }, icon("waves"), el("span", { text: "Hands-free" }));
  let on = false;
  let gen = 0;
  let ctl = null;
  const show = (t) => { status.textContent = t; };
  const onKey = (e) => {
    if (e.key !== "Escape" || !on) return;
    e.preventDefault();
    if (current) stopSpeaking(); // interrupt the answer and listen again
    else set(false);
  };
  async function speakNow(text, my) {
    if (!text || !on || my !== gen) return;
    show("Reading the answer… (Esc to interrupt)");
    try { await speak(text, { model: opts.model(), local: opts.local() }).done; } catch (e) { toast(errorText(e), "error"); }
  }
  async function loop(answerFirst) {
    const my = ++gen;
    let misses = 0;
    if (answerFirst) await speakNow(opts.answer(), my);
    while (on && my === gen) {
      ctl = listen({ model: opts.model(), local: opts.local(), handsFree: true,
        onPhase: (p) => show(p === "listening" ? "Listening…" : "Turning speech into text…") });
      let text = "";
      try { text = (await ctl.done).trim(); } catch (e) { toast(errorText(e), "error"); set(false); return; }
      ctl = null;
      if (!on || my !== gen) return;
      if (!text) {
        if (++misses >= 3) { toast("Hands-free stopped: nothing was heard"); set(false); return; }
        continue;
      }
      misses = 0;
      show("Waiting for the answer…");
      const ok = await opts.submit(text);
      if (!on || my !== gen) return;
      if (!ok) { set(false); return; }
      await speakNow(opts.answer(), my);
    }
  }
  function set(v, answerFirst = false) {
    if (v && !inputMode(opts.local()).mode) { toast(inputMode(opts.local()).why || "Voice input isn't available", "error"); v = false; }
    on = v;
    handsFree.on = v;
    btn.setAttribute("aria-pressed", String(v));
    if (v) {
      document.addEventListener("keydown", onKey);
      loop(answerFirst);
    } else {
      gen++;
      if (ctl) ctl.cancel();
      ctl = null;
      stopSpeaking();
      document.removeEventListener("keydown", onKey);
      show("");
    }
  }
  btn.addEventListener("click", () => set(!on));
  const refresh = () => {
    btn.hidden = !inputMode(opts.local()).mode || !(opts.canRun ? opts.canRun() : true);
    if (btn.hidden && on) set(false);
  };
  refresh();
  return {
    node: el("span", { class: "hf" }, btn, status),
    refresh,
    // carried: the new-chat page turned hands-free on and opened this chat.
    carried: () => { const c = handsFree.carry && handsFree.on; handsFree.carry = false; return c; },
    // resume continues after a message sent outside the loop (the first
    // one, from the new-chat page): read its answer, then listen.
    resume: () => set(true, true),
    // carry keeps the mode on across the navigation to a new chat.
    carry: () => { handsFree.carry = on; },
    stop: () => {
      const keep = handsFree.carry;
      set(false);
      handsFree.on = keep;
    },
  };
}
