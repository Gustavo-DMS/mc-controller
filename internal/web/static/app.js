// Small bits of behaviour htmx doesn't cover. No inline scripts: the CSP forbids them.
(() => {
  "use strict";

  // ---- New server form: show version or modpack field by type, preview the address.
  const type = document.getElementById("type");
  if (type) {
    const memory = document.getElementById("memory");
    let memoryTouched = false;
    memory?.addEventListener("change", () => { memoryTouched = true; });

    const sync = () => {
      const opt = type.selectedOptions[0]?.dataset ?? {};
      const modpack = opt.modpack === "true";
      const show = { server: !modpack, modpack, mods: opt.mods === "true" };
      document.querySelectorAll("[data-show]").forEach((el) => {
        el.hidden = !show[el.dataset.show];
        el.querySelectorAll("input").forEach((i) => { i.required = !el.hidden && el.dataset.show === "modpack"; });
      });
      if (memory && !memoryTouched) {
        const want = modpack ? 6 : 3;
        const opts = [...memory.options].map((o) => +o.value);
        memory.value = String(opts.includes(want) ? want : opts[opts.length - 1]);
      }
    };
    type.addEventListener("change", sync);
    sync();

    const name = document.querySelector("input[name=name]");
    const preview = document.getElementById("name-preview");
    name?.addEventListener("input", () => { preview.textContent = name.value.toLowerCase() || "name"; });
  }

  // ---- Copy buttons.
  document.addEventListener("click", (e) => {
    const btn = e.target.closest("[data-copy]");
    if (!btn) return;
    const text = document.querySelector(btn.dataset.copy)?.textContent ?? "";
    navigator.clipboard.writeText(text).then(() => {
      const old = btn.textContent;
      btn.textContent = "Copied";
      setTimeout(() => { btn.textContent = old; }, 1500);
    });
  });

  // ---- Live log over Server-Sent Events.
  const logs = document.getElementById("logs");
  if (logs) {
    const MAX_LINES = 2000;
    const es = new EventSource(logs.dataset.src);
    const nearBottom = () => logs.scrollHeight - logs.scrollTop - logs.clientHeight < 40;
    es.onopen = () => { logs.textContent = ""; };
    es.onmessage = (e) => {
      const stick = nearBottom();
      logs.append(document.createTextNode(e.data + "\n"));
      while (logs.childNodes.length > MAX_LINES) logs.firstChild.remove();
      if (stick) logs.scrollTop = logs.scrollHeight;
    };
    es.addEventListener("asleep", () => {
      logs.textContent = "The server is asleep. Its log shows up here when it starts.";
    });
  }

  // ---- Clear the last message when the user does something new.
  document.body.addEventListener("htmx:beforeRequest", (e) => {
    if (e.detail.requestConfig?.verb !== "get") document.getElementById("flash").textContent = "";
  });

  // ---- Console: clear the input after each command and keep the output scrolled.
  document.body.addEventListener("htmx:afterRequest", (e) => {
    const form = e.detail.elt;
    if (form?.id === "console-form" && e.detail.successful) {
      form.reset();
      const out = document.getElementById("console-out");
      out.scrollTop = out.scrollHeight;
    }
  });
})();
