// hardlinkerr — small behaviour layer on top of htmx (CSP: no inline scripts).
(function () {
  "use strict";

  // ---- toasts (server sends HX-Trigger: {"toast": {...}}) ----
  function toast(kind, text) {
    const box = document.getElementById("toasts");
    if (!box || !text) return;
    const el = document.createElement("div");
    el.className = "toast toast-" + (kind || "info");
    el.setAttribute("role", kind === "error" ? "alert" : "status");
    el.textContent = text;
    box.appendChild(el);
    setTimeout(() => el.remove(), kind === "error" ? 9000 : 4500);
  }
  document.body.addEventListener("toast", (e) => toast(e.detail.kind, e.detail.text));
  document.body.addEventListener("htmx:responseError", (e) => {
    const t = e.detail.xhr.responseText || "Erreur " + e.detail.xhr.status;
    if (!e.detail.xhr.getResponseHeader("HX-Trigger")) toast("error", t.slice(0, 300));
  });
  document.body.addEventListener("htmx:sendError", () => toast("error", "Serveur injoignable."));

  // ---- custom confirm dialog for hx-confirm ----
  const confirmDlg = document.getElementById("confirm");
  document.body.addEventListener("htmx:confirm", (e) => {
    if (!e.detail.question) return;
    e.preventDefault();
    document.getElementById("confirm-text").textContent = e.detail.question;
    confirmDlg.returnValue = "";
    confirmDlg.showModal();
    confirmDlg.addEventListener("close", function once() {
      confirmDlg.removeEventListener("close", once);
      if (confirmDlg.returnValue === "ok") e.detail.issueRequest(true);
    });
  });

  // ---- movie drawer ----
  const drawer = document.getElementById("drawer");
  document.body.addEventListener("htmx:afterSwap", (e) => {
    const t = (e.detail && e.detail.target) || e.target;
    if (t && t.id === "drawer-body" && !drawer.open) drawer.showModal();
    if (t && t.querySelectorAll) bindSelections(t);
  });
  drawer.addEventListener("click", (e) => {
    if (e.target === drawer || e.target.closest("[data-close]")) drawer.close();
  });
  document.body.addEventListener("submit", (e) => {
    if (e.target.matches("[data-close-on-submit]")) drawer.close();
  });
  // keyboard access to clickable table rows
  document.body.addEventListener("keydown", (e) => {
    if ((e.key === "Enter" || e.key === " ") && e.target.matches("tr.clickable")) {
      e.preventDefault();
      htmx.trigger(e.target, "click");
    }
  });

  // ---- broken images: hide them so the fallback (title card) shows ----
  document.addEventListener("error", (e) => {
    if (e.target.tagName === "IMG") e.target.style.visibility = "hidden";
  }, true);

  // ---- bulk selection ----
  function bindSelections(root) {
    (root || document).querySelectorAll("form").forEach((form) => {
      const all = form.querySelector("[data-check-all]");
      if (!all || form.dataset.bound) return;
      form.dataset.bound = "1";
      const name = all.dataset.checkAll;
      const boxes = () => form.querySelectorAll('input[type=checkbox][name="' + name + '"]');
      const update = () => {
        form.querySelectorAll("[data-group-check]").forEach((g) => {
          const items = g.closest("article").querySelectorAll('input[type=checkbox][name="' + name + '"]');
          const k = Array.from(items).filter((b) => b.checked).length;
          g.checked = k > 0 && k === items.length;
          g.indeterminate = k > 0 && k < items.length;
          g.closest("article").classList.toggle("is-selected", k > 0);
        });
        const n = Array.from(boxes()).filter((b) => b.checked).length;
        form.querySelectorAll("[data-selected-count]").forEach((el) => (el.textContent = n + (n > 1 ? " sélectionnés" : " sélectionné")));
        form.querySelectorAll("[data-needs-selection]").forEach((b) => (b.disabled = n === 0));
        all.checked = n > 0 && n === boxes().length;
        all.indeterminate = n > 0 && n < boxes().length;
      };
      all.addEventListener("change", () => { boxes().forEach((b) => (b.checked = all.checked)); update(); });
      form.addEventListener("change", (e) => {
        if (e.target.matches("[data-group-check]")) {
          e.target.closest("article").querySelectorAll('input[type=checkbox][name="' + name + '"]').forEach((c) => (c.checked = e.target.checked));
        }
        if (e.target.name === name || e.target.matches("[data-group-check]")) update();
      });
      update();
    });
  }
  bindSelections(document);

  // ---- mapping page helpers ----
  document.body.addEventListener("input", (e) => {
    const sel = e.target.dataset.filterRows;
    if (!sel) return;
    const q = e.target.value.trim().toLowerCase();
    document.querySelectorAll(sel + " tr").forEach((tr) => {
      tr.hidden = q !== "" && !tr.dataset.name.toLowerCase().includes(q);
    });
  });
  document.body.addEventListener("click", (e) => {
    const b = e.target.closest("[data-toggle-all]");
    if (!b) return;
    const form = b.closest("form");
    form.querySelectorAll('input[name="' + b.dataset.toggleAll + '"]').forEach((c) => {
      if (!c.closest("tr").hidden) c.checked = b.dataset.value === "1";
    });
  });

  // ---- live refresh when a background job finishes ----
  document.body.addEventListener("htmx:sseBeforeMessage", (e) => {
    if (e.target.id !== "sse-done") return;
    e.preventDefault();
    let info = {};
    try { info = JSON.parse(e.detail.data); } catch (_) {}
    if (info.err) toast("error", info.err);
    else if (info.summary) toast("ok", info.summary);
    const main = document.getElementById("main");
    if (main && main.hasAttribute("data-live") && !drawer.open && !confirmDlg.open) {
      htmx.ajax("GET", location.pathname + location.search, { target: "#main", select: "#main", swap: "outerHTML" });
    }
  });
})();
