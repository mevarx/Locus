// LOCUS Live Domain-Authentic ASCII Engine (zero WebGL, zero external deps, strict CSP).
// Security invariants: zero innerHTML usage, zero inline style writes.
// Respects prefers-reduced-motion and pauses cleanly when hidden or user-paused.

import cubePiece from "./ascii-cube.js";

const reducedMotionMql = window.matchMedia("(prefers-reduced-motion: reduce)");

function isPaperTheme() {
  return document.documentElement.dataset.theme === "light";
}

/**
 * CSP-safe player for Sign-In screen's existing ascii-cube.js (kept unchanged).
 */
export function mountAsciiPiece(preEl, pieceFactory, { fps = 6, opts = {} } = {}) {
  if (!preEl || typeof pieceFactory !== "function") {
    return { syncTheme() {}, setPaused() {}, dispose() {} };
  }
  const render = pieceFactory(opts);
  const frameInterval = 1000 / Math.max(1, fps);
  let rafId = 0;
  let disposed = false;
  let paused = false;
  let lastDraw = 0;
  const startTime = performance.now();

  const drawFrame = (now) => {
    if (disposed) return;
    const t = reducedMotionMql.matches ? 0 : (now - startTime) / 1000;
    try {
      preEl.textContent = render(t, { paper: isPaperTheme() });
    } catch {
      /* ignore piece render error */
    }
  };

  const stopLoop = () => {
    if (rafId) {
      cancelAnimationFrame(rafId);
      rafId = 0;
    }
  };

  const tick = (now) => {
    if (disposed || paused || reducedMotionMql.matches || document.hidden) {
      rafId = 0;
      return;
    }
    if (now - lastDraw >= frameInterval) {
      lastDraw = now;
      drawFrame(now);
    }
    rafId = requestAnimationFrame(tick);
  };

  const startLoop = () => {
    if (disposed || paused || reducedMotionMql.matches || document.hidden || rafId) return;
    lastDraw = performance.now();
    rafId = requestAnimationFrame(tick);
  };

  const onVisibility = () => {
    if (document.hidden) stopLoop();
    else {
      drawFrame(performance.now());
      startLoop();
    }
  };

  document.addEventListener("visibilitychange", onVisibility);
  drawFrame(startTime);
  startLoop();

  return {
    syncTheme() {
      drawFrame(performance.now());
    },
    setPaused(next) {
      paused = Boolean(next);
      if (paused) stopLoop();
      else startLoop();
    },
    dispose() {
      disposed = true;
      stopLoop();
      document.removeEventListener("visibilitychange", onVisibility);
    },
  };
}

export function mountSignInAscii(preEl) {
  return mountAsciiPiece(preEl, cubePiece, { fps: 14 });
}

export const SCENE_STAGES = {
  sandbox: { index: 0, tag: "sandbox" },
  taint: { index: 1, tag: "taint" },
  browser: { index: 2, tag: "browser" },
  mcp: { index: 3, tag: "mcp" },
  vault: { index: 4, tag: "vault" },
};

// 1. Sandbox (bwrap) — host secrets blocked outside the isolated container boundary
function sandboxAsciiFactory() {
  const spinners = ["⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧"];
  const bars = ["█░░░░░", "██░░░░", "███░░░", "████░░", "█████░", "██████"];
  return (t) => {
    const i = Math.floor(t * 6);
    const sp = spinners[i % spinners.length];
    const bar = bars[Math.floor(t * 1.4) % bars.length];
    const net = i % 16 < 12 ? "net: OFF" : "net: ASK";
    return [
      " HOST ENV           ┌─ bwrap --unshare-all ────────┐",
      " LLM_API_KEY  ──╳   │  " + sp + " exec: go test ./...        │",
      " vault.enc    ──╳   │  [" + bar + "]  pid 1 · isolated │",
      " OAUTH_TOKEN  ──╳   │  " + net + " · 0 secrets inside │",
      "                    └──────────────────────────────┘",
      "   stripped env · read-only root · tmpfs /tmp       ",
    ].join("\n");
  };
}

// 2. Browser (browserd) — Camoucat + Playwright viewport scanning & taint tagging
function browserAsciiFactory() {
  const urls = [
    "https://docs.example.com/api ",
    "https://news.example.com/feed",
    "https://app.example.com/login",
  ];
  return (t) => {
    const step = Math.floor(t * 2);
    const scanRow = step % 3;
    const url = urls[Math.floor(t * 0.45) % urls.length];
    const r0 = scanRow === 0 ? "████████████████░░░░░░░  ◄" : "████████████████░░░░░░░   ";
    const r1 = scanRow === 1 ? "███████████░░░░░░░░░░░░  ◄" : "███████████░░░░░░░░░░░░   ";
    const r2 = scanRow === 2 ? "██████████████████░░░░░  ◄" : "██████████████████░░░░░   ";
    const badge = step % 2 === 0 ? "[!] untrusted: true" : "[*] untrusted: true";
    return [
      "┌─ browserd (single slot) ───────────── 0 FPS idle ─┐",
      "│ ● ●  " + url + "             │",
      "├───────────────────────────────────────────────────┤",
      "│  " + r0 + "                       │",
      "│  " + r1 + "                       │",
      "│  " + r2 + "                       │",
      "└────────────────────── " + badge + " ────────┘",
    ].join("\n");
  };
}

// 3. MCP Gateway — Open Connector + BM25 tools.search + ASK write gate
function mcpAsciiFactory() {
  const active = ["github ", "gmail  ", "slack  ", "linear "];
  const dots = ["●─────►", "──●───►", "────●─►", "──────►"];
  return (t) => {
    const idx = Math.floor(t * 1.8) % active.length;
    const pkt = dots[Math.floor(t * 4) % dots.length];
    const row = (n, name, mode) => {
      const mark = n === idx ? "▸" : " ";
      const arrow = n === idx ? pkt : "───────";
      return "│  " + mark + " " + name + " " + arrow + " " + mode;
    };
    return [
      "┌─ openconnector · BM25 tools.search ───────────────┐",
      row(0, active[0], "create_pr   [ASK]                │"),
      row(1, active[1], "send_mail   [ASK]                │"),
      row(2, active[2], "list_chans  [OK ]                │"),
      row(3, active[3], "search_iss  [OK ]                │",),
      "└──── schema arg-repair · server-side key only ─────┘",
    ].join("\n");
  };
}

// 4. Companion PWA — live WebSocket sync & sequence counter
function pwaAsciiFactory() {
  const out = ["●─────►", "──●───►", "────●─►", "──────►"];
  const inc = ["◄─────●", "◄───●──", "◄─●────", "◄──────"];
  return (t) => {
    const i = Math.floor(t * 2.8) % 4;
    const seq = 42 + (Math.floor(t * 2.8) % 58);
    return [
      "┌──────────────┐            ┌──────────┐",
      "│  locusd      │   " + out[i] + "   │   PWA    │",
      "│  127.0.0.1   │   " + inc[(i + 2) % 4] + "   │  :8787   │",
      "│  SQLite WAL  │  ════════  │ HttpOnly │",
      "│  vault.enc   │  Noise_IK  │  0 CDNs  │",
      "└──────────────┘            └──────────┘",
      "      /v1/web/ws · seq #0" + String(seq).padStart(2, "0") + " · live       ",
    ].join("\n");
  };
}

export function createLandingScene() {
  let paused = false;
  let traceTimer = 0;

  const asciiPlayers = [
    mountAsciiPiece(document.getElementById("lp-ascii-sandbox"), sandboxAsciiFactory, { fps: 6 }),
    mountAsciiPiece(document.getElementById("lp-ascii-browser"), browserAsciiFactory, { fps: 4 }),
    mountAsciiPiece(document.getElementById("lp-ascii-mcp"), mcpAsciiFactory, { fps: 5 }),
    mountAsciiPiece(document.getElementById("lp-ascii-pwa"), pwaAsciiFactory, { fps: 5 }),
  ];

  // Sequential active-row pulse down the taint trace pipeline
  const traceRows = Array.from(document.querySelectorAll(".lp-trace-row"));
  let activeTrace = 0;
  const stepTrace = () => {
    if (!traceRows.length || paused) return;
    traceRows.forEach((row, i) => {
      row.dataset.active = String(i === activeTrace);
    });
    activeTrace = (activeTrace + 1) % traceRows.length;
  };
  if (traceRows.length) {
    stepTrace();
    if (!reducedMotionMql.matches) {
      traceTimer = setInterval(stepTrace, 1400);
    }
  }

  return {
    setStage() {},
    setDecision() {},
    setScrollProgress() {},
    setPaused(nextPaused) {
      paused = Boolean(nextPaused);
      for (const p of asciiPlayers) p.setPaused(paused);
    },
    isPaused() {
      return paused;
    },
    syncTheme() {
      for (const p of asciiPlayers) p.syncTheme();
    },
    dispose() {
      clearInterval(traceTimer);
      for (const p of asciiPlayers) p.dispose();
    },
  };
}
