// Draws Mermaid diagrams for the page that embeds this frame. The frame is
// sandboxed (opaque origin, no network); it answers only its parent, and
// the page shows the SVG it returns as an image, never as markup.
"use strict";

(() => {
  const mermaid = globalThis.mermaid;
  let theme = "";
  const setup = (t) => {
    if (t === theme) return;
    theme = t;
    mermaid.initialize({
      startOnLoad: false,
      securityLevel: "strict",
      theme: t === "dark" ? "dark" : "default",
      htmlLabels: false,
      flowchart: { htmlLabels: false },
      maxTextSize: 100000,
      maxEdges: 2000,
    });
  };
  let n = 0;
  window.addEventListener("message", async (ev) => {
    if (ev.source !== window.parent) return;
    const msg = ev.data || {};
    if (typeof msg.id !== "string" || typeof msg.code !== "string" || msg.code.length > 200000) return;
    const reply = (data) => window.parent.postMessage({ id: msg.id, ...data }, "*");
    try {
      setup(msg.theme === "dark" ? "dark" : "light");
      const { svg } = await mermaid.render(`d${++n}`, msg.code);
      reply({ svg: String(svg) });
    } catch (e) {
      reply({ error: String((e && e.message) || e).slice(0, 500) });
    }
  });
  window.parent.postMessage({ ready: true }, "*");
})();
