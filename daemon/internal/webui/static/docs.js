// LOCUS Embedded Docs Portal Controller (strict CSP, zero innerHTML).
(function () {
  const VALID = new Set(["readme", "protocol", "security", "architecture", "deployment"]);

  const TITLES = {
    readme: "Overview & Quick Start",
    protocol: "Protocol (locus.v1)",
    security: "Security Model",
    architecture: "Architecture",
    deployment: "Deployment",
  };
  const liveStatus = document.getElementById("docs-live-status");

  function activeFromHash() {
    const raw = (window.location.hash || "").replace(/^#/, "").toLowerCase();
    return VALID.has(raw) ? raw : "readme";
  }

  function activate(sectionId, scrollTop = true, moveFocus = false) {
    const id = VALID.has(sectionId) ? sectionId : "readme";
    let activeArticle = null;
    for (const art of document.querySelectorAll(".docs-article")) {
      const isMatch = art.id === id;
      art.dataset.active = String(isMatch);
      if (isMatch) activeArticle = art;
    }
    for (const link of document.querySelectorAll(".docs-side-link")) {
      if (link.dataset.docSection === id) {
        link.setAttribute("aria-current", "page");
      } else {
        link.removeAttribute("aria-current");
      }
    }
    document.title = `Locus Docs — ${TITLES[id] || "Documentation"}`;
    if (scrollTop) window.scrollTo({ top: 0, behavior: "auto" });
    if (moveFocus && activeArticle) {
      const h1 = activeArticle.querySelector("h1");
      if (h1) {
        h1.setAttribute("tabindex", "-1");
        h1.focus({ preventScroll: true });
      }
    }
  }

  for (const link of document.querySelectorAll(".docs-side-link")) {
    link.addEventListener("click", (e) => {
      const id = link.dataset.docSection;
      if (!id || !VALID.has(id)) return;
      e.preventDefault();
      if (window.location.hash !== `#${id}`) {
        history.pushState(null, "", `#${id}`);
      }
      activate(id, true, true);
    });
  }

  for (const btn of document.querySelectorAll("[data-docs-copy]")) {
    btn.addEventListener("click", async () => {
      const target = document.getElementById(btn.dataset.docsCopy);
      if (!target) return;
      const text = (target.textContent || "").trim();
      if (!text) return;
      try {
        await navigator.clipboard.writeText(text);
        const orig = btn.textContent;
        btn.textContent = "Copied";
        if (liveStatus) liveStatus.textContent = "Copied command to clipboard";
        setTimeout(() => { btn.textContent = orig; }, 1400);
      } catch {
        if (liveStatus) liveStatus.textContent = "Select and copy the command manually";
      }
    });
  }

  window.addEventListener("hashchange", () => activate(activeFromHash(), true, false));
  window.addEventListener("popstate", () => activate(activeFromHash(), true, false));
  activate(activeFromHash(), false, false);
})();
