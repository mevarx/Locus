// Locus Theme Bootstrap (CSP-safe external script, runs before first paint).
// Dark by default (terminal control room), while supporting explicit Light and System modes.
// Stored values:
//   - null (unset): default dark
//   - "dark": pinned dark
//   - "light": pinned light
//   - "system": follow OS prefers-color-scheme
(function () {
  const STORAGE_KEY = "locus-color-scheme";
  const mql = window.matchMedia("(prefers-color-scheme: dark)");

  function getStored() {
    try {
      const v = localStorage.getItem(STORAGE_KEY);
      return v === "light" || v === "dark" || v === "system" ? v : null;
    } catch {
      return null;
    }
  }

  function getSystemScheme() {
    return mql.matches ? "dark" : "light";
  }

  function getResolvedScheme() {
    const stored = getStored();
    if (stored === "light") return "light";
    if (stored === "system") return getSystemScheme();
    return "dark";
  }

  function applyMeta(stored) {
    const resolved =
      stored === "light" ? "light"
      : stored === "system" ? getSystemScheme()
      : "dark";

    const meta = document.querySelector('meta[name="color-scheme"]');
    if (meta) {
      meta.content = stored === "system" ? "light dark" : resolved;
    }
    const themeColor = document.querySelector('meta[name="theme-color"]');
    if (themeColor) {
      themeColor.content = resolved === "dark" ? "#000000" : "#EAE6DC";
    }
    const statusBar = document.querySelector('meta[name="apple-mobile-web-app-status-bar-style"]');
    if (statusBar) {
      statusBar.content = resolved === "dark" ? "black-translucent" : "default";
    }
    document.documentElement.dataset.theme = resolved;
  }

  function setStored(next) {
    const valid = next === "light" || next === "dark" || next === "system" ? next : null;
    try {
      if (valid) {
        localStorage.setItem(STORAGE_KEY, valid);
      } else {
        localStorage.removeItem(STORAGE_KEY);
      }
    } catch {
      // Storage blocked; apply in memory for this session.
    }
    applyMeta(valid);
    return valid;
  }

  function toggle() {
    const target = getResolvedScheme() === "dark" ? "light" : "dark";
    return setStored(target);
  }

  applyMeta(getStored());

  window.LocusTheme = {
    STORAGE_KEY,
    mql,
    getStored,
    getSystemScheme,
    getResolvedScheme,
    setStored,
    applyMeta,
    toggle,
  };
})();
