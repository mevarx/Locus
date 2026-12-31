// LOCUS Self-Hosted Terminal Control Room (locus.v1)
// Security invariants:
//   - Zero innerHTML usage; all untrusted agent/tool/web content rendered via textContent.
//   - Zero secrets stored in localStorage, IndexedDB, URLs, or message history.
//   - Zero external requests, CDNs, or frameworks.

import { createSessionTransport } from "./transport-session.js";
import { createLandingScene, mountSignInAscii, SCENE_STAGES } from "./landing-scene.js";

const transport = window.LocusTransport || createSessionTransport();

function initialPublicRoute() {
  const p = (window.location.pathname || "/").toLowerCase();
  if (p === "/signin" || p === "/pair" || p === "/login") return "signin";
  return "landing";
}

const state = {
  authenticated: false,
  publicRoute: initialPublicRoute(),
  justPaired: false,
  passkeyBannerDismissed: false,
  landingStage: "isolation",
  connected: false,
  reconnecting: false,
  reconnectAttempts: 0,
  deviceId: "",
  deviceName: "",
  threadId: "default",
  activeBotId: "bot-default",
  lastSeenSeq: 0,
  activeTab: "threads",
  inspectorOpen: true,
  showOverviewOverride: false,
  bootDone: false,

  // Data from real daemon frames
  bots: [],
  threads: [],
  llmConfig: null,
  tasks: new Map(), // task_id -> task object
  taskSteps: new Map(), // task_id -> array of step events
  messages: [],
  streamingMessages: new Map(), // task_id -> message id
  approvals: [],
  takeover: null,
  secretForm: null,
  browserFrame: null,
  streamingEnabled: false,
  recordingSkill: false,
  recordingSkillName: "",

  activities: [],
  activityFilter: "all",
  activitySearch: "",

  memories: [],
  memoryCategory: "fact",
  routines: [],
  degradedRoutines: new Set(),
  mcpServers: [],
  skills: [],
  devices: [],
  passkeys: [],
  approvalMode: "restricted",
  voiceMode: (localStorage.getItem("locus_voice_mode") || "browser"),
  voiceListening: false,
  voiceApiConfigured: false,
  desktopStatus: null,
  desktopStreaming: false,
  desktopTakeover: false,
  desktopFrame: null,

  // Health telemetry (/healthz & /readyz)
  health: null,
  readyStatus: "unknown",
  heapHistory: [],

  // UI transient state
  error: "",
  pendingRevokeDevice: null,
  cmdSelectedIndex: 0,
};

let conn = null;
let reconnectTimer = null;
let healthTimer = null;
let bootSkipHandler = null;
let cmdItemsFiltered = [];
let landingScene = null;
let signInAscii = null;
let manualStageLockUntil = 0;
let landingScrollBound = false;
const externalCommands = [];

const SPARK_BLOCKS = ["▁", "▂", "▃", "▄", "▅", "▆", "▇", "█"];
const SPINNER_FRAMES = ["⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"];
const reducedMotionMql = window.matchMedia("(prefers-reduced-motion: reduce)");
const pluralRules = new Intl.PluralRules("en-US");
let spinnerTick = 0;

const $ = (id) => document.getElementById(id);

function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined && text !== null) node.textContent = String(text);
  return node;
}

function plural(n, singular, pluralForm) {
  return `${n} ${pluralRules.select(n) === "one" ? singular : pluralForm}`;
}

function showToast(message, tone = "accent") {
  const region = $("toast-region");
  if (!region || !message) return;
  region.replaceChildren();
  const item = el("div", "toast-item");
  item.dataset.tone = tone;
  const tag = el("span", "topo-dim", tone === "ok" ? "[OK]" : "[>]");
  tag.setAttribute("aria-hidden", "true");
  item.append(tag, el("span", "", message));
  region.append(item);
  setTimeout(() => {
    if (!item.isConnected) return;
    item.dataset.leaving = "true";
    setTimeout(() => {
      if (item.isConnected) item.remove();
    }, 200);
  }, 2400);
}

function currentSpinnerGlyph() {
  return reducedMotionMql.matches ? "◈" : SPINNER_FRAMES[spinnerTick % SPINNER_FRAMES.length];
}

function setError(msg) {
  state.error = msg || "";
  const banner = $("error-banner");
  if (!banner) return;
  if (state.error) {
    banner.textContent = state.error;
    banner.hidden = false;
  } else {
    banner.hidden = true;
    banner.textContent = "";
  }
}

function formatDuration(sec) {
  const s = Math.max(0, Math.floor(Number(sec) || 0));
  const d = Math.floor(s / 86400);
  const h = Math.floor((s % 86400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  if (d > 0) return `${d}d ${h}h`;
  if (h > 0) return `${h}h ${m}m`;
  if (m > 0) return `${m}m ${s % 60}s`;
  return `${s}s`;
}

function asciiBarParts(current, total, width = 12) {
  const safeTotal = Math.max(1, Number(total) || 1);
  const safeCur = Math.min(safeTotal, Math.max(0, Number(current) || 0));
  const exact = (safeCur / safeTotal) * width;
  const filled = Math.floor(exact);
  const partial = safeCur > 0 && filled === 0 ? "▏" : "";
  const rest = Math.max(0, width - filled - (partial ? 1 : 0));
  return {
    fill: `${"█".repeat(filled)}${partial}`,
    empty: "·".repeat(rest),
  };
}

function heapLevel(heapMiB, capMiB) {
  const ratio = (Number(heapMiB) || 0) / Math.max(1, Number(capMiB) || 1536);
  if (ratio >= 0.85) return "danger";
  if (ratio >= 0.65) return "warn";
  return "ok";
}

function buildSparkline(values, maxVal) {
  if (!values.length) return "HISTORY  awaiting /healthz samples…";
  const cap = Math.max(1, maxVal || 1536);
  const bars = values.map((v) => {
    const ratio = Math.min(1, Math.max(0, v / cap));
    const idx = Math.min(SPARK_BLOCKS.length - 1, Math.floor(ratio * SPARK_BLOCKS.length));
    return SPARK_BLOCKS[idx];
  });
  const latest = values[values.length - 1];
  const pad = "·".repeat(Math.max(0, 28 - bars.length));
  return `TREND ${pad}${bars.join("")}  ${latest.toFixed(1)} MiB`;
}

function sendFrame(kind, payload = {}) {
  if (!conn || !conn.isOpen()) return false;
  return conn.send(kind, payload);
}

function safeParseJSON(raw) {
  if (raw === null || raw === undefined) return {};
  if (typeof raw === "object") return raw;
  try {
    return JSON.parse(String(raw));
  } catch {
    return { raw: String(raw) };
  }
}

function findTaintSourceHint(taskId) {
  const steps = state.taskSteps.get(taskId) || [];
  for (const s of steps) {
    if (s.kind === "tool_result" || s.kind === "tool_call") {
      const p = s.payload || {};
      const tool = p.tool_name || p.tool || p.name;
      if (tool) return `Last observed tool step during taint: ${tool}`;
    }
  }
  return "Untrusted external input marked this task tainted; side effects require approval.";
}

// ---------------------------------------------------------------------------
// Dialog closedby fallback (Safari)
// ---------------------------------------------------------------------------
function installDialogClosedByFallback() {
  if ("closedBy" in HTMLDialogElement.prototype) return;
  const outside = (e, dialog) => {
    const r = dialog.getBoundingClientRect();
    return e.clientX < r.left || e.clientX > r.right || e.clientY < r.top || e.clientY > r.bottom;
  };
  for (const dialog of document.querySelectorAll('dialog[closedby="any"]')) {
    let pressedOutside = false;
    dialog.addEventListener("pointerdown", (e) => { pressedOutside = outside(e, dialog); });
    dialog.addEventListener("pointerup", (e) => {
      if (pressedOutside && outside(e, dialog)) dialog.close();
    });
  }
}

// ---------------------------------------------------------------------------
// Health & Readiness probes (real backend data only)
// ---------------------------------------------------------------------------
function applyHealthSnapshot(data, readyStatus) {
  if (data) {
    state.health = data;
    const heap = Number(data.heap_alloc_mib);
    if (!Number.isNaN(heap)) {
      state.heapHistory.push(heap);
      if (state.heapHistory.length > 28) state.heapHistory.shift();
    }
    if (data.readyz) state.readyStatus = data.readyz;
  }
  if (readyStatus) state.readyStatus = readyStatus;
}

async function probeHealth() {
  if (transport.mode === "noise") {
    if (state.connected) {
      sendFrame("daemon.status", {});
    }
    return;
  }
  try {
    const res = await transport.probeHealth();
    if (res) applyHealthSnapshot(res.health, res.readyStatus);
  } catch {
    state.readyStatus = "unreachable";
  }
  renderTelemetryAndTopology();
  renderStartScreen();
  renderPairHealthStrip();
}

function startHealthPolling() {
  if (healthTimer) clearInterval(healthTimer);
  healthTimer = setInterval(probeHealth, 8000);
}

function renderPairHealthStrip() {
  const elStrip = $("ps-health-text");
  if (elStrip) {
    if (state.health) {
      elStrip.textContent =
        `daemon: ${state.health.status} | readyz: ${state.readyStatus} | ` +
        `sandbox: ${state.health.sandbox_mode || "unknown"} | ` +
        `heap: ${Number(state.health.heap_alloc_mib || 0).toFixed(1)}/${state.health.memory_cap_mib || 1536} MiB`;
    } else {
      elStrip.textContent = `daemon: ${state.readyStatus} — verify locus serve --listen is running`;
    }
  }

  // Landing nav pill + hero telemetry (real /healthz + /readyz only)
  const pill = $("landing-health-pill");
  const pillLabel = $("landing-health-label");
  if (pill && pillLabel) {
    const ok = state.health && state.readyStatus === "ready";
    const reachable = Boolean(state.health);
    pill.dataset.state = ok ? "online" : reachable ? "warn" : "offline";
    const glyph = pill.querySelector(".conn-glyph");
    if (glyph) glyph.textContent = ok ? "●" : reachable ? "◐" : "○";
    pillLabel.textContent = ok ? "DAEMON OK" : reachable ? "DEGRADED" : "OFFLINE";
  }

  const protoEl = $("hero-tel-proto");
  const statusEl = $("hero-tel-status");
  const heapEl = $("hero-tel-heap");
  const sbEl = $("hero-tel-sandbox");
  if (protoEl) protoEl.textContent = state.health?.protocol || "locus.v1";
  if (statusEl) {
    statusEl.textContent = state.health ? `${state.health.status} / ${state.readyStatus}` : "unreachable";
    statusEl.dataset.state = state.readyStatus === "ready" ? "ok" : "warn";
  }
  if (heapEl) {
    heapEl.textContent = state.health
      ? `${Number(state.health.heap_alloc_mib || 0).toFixed(1)} / ${state.health.memory_cap_mib || 1536} MiB`
      : "-- / 1536 MiB";
  }
  if (sbEl) {
    const mode = state.health?.sandbox_mode || "--";
    sbEl.textContent = mode;
    sbEl.dataset.state = mode === "bwrap" ? "ok" : mode === "restricted" ? "warn" : "";
  }
}

// ---------------------------------------------------------------------------
// Boot Sequence (real connection probes, skippable)
// ---------------------------------------------------------------------------
function addBootStep(label, status, detail) {
  const container = $("boot-steps");
  if (!container) return;
  const row = el("div", "boot-step");
  row.dataset.status = status;
  const left = el("span", "boot-step-label");
  const mark = status === "ok" ? "[OK]" : status === "warn" ? "[!!]" : status === "err" ? "[XX]" : `[${currentSpinnerGlyph()}]`;
  const markSpan = el("span", "boot-mark", mark);
  markSpan.setAttribute("aria-hidden", "true");
  left.append(markSpan, el("span", "", label));
  row.append(left, el("span", "muted", detail || ""));
  container.append(row);
}

function dismissBoot() {
  if (state.bootDone) return;
  state.bootDone = true;
  if (bootSkipHandler) {
    document.removeEventListener("keydown", bootSkipHandler);
    bootSkipHandler = null;
  }
  $("boot-screen").hidden = true;
  applyScreenVisibility();
}

function showBootAndProbe(forceReplay = false) {
  state.bootDone = false;
  $("boot-steps").replaceChildren();
  $("boot-screen").hidden = false;
  $("pair-screen").hidden = true;
  $("app-shell").hidden = true;

  bootSkipHandler = (e) => {
    if (e.key === "Escape" || e.key === "Enter" || e.key === " " || forceReplay) {
      dismissBoot();
    }
  };
  document.addEventListener("keydown", bootSkipHandler);
  runBootSequence();
}

async function runBootSequence() {
  if (transport.mode === "noise") {
    addBootStep("E2EE Noise_IK", "ok", "Locus Hub direct mode");
    await checkSession();
    setTimeout(dismissBoot, reducedMotionMql.matches ? 150 : 300);
    return;
  }

  addBootStep("GET /healthz", "pending", "probing…");
  await probeHealth();
  const steps = $("boot-steps");
  if (steps.lastChild) steps.removeChild(steps.lastChild);
  if (state.health) {
    addBootStep(
      "GET /healthz",
      "ok",
      `${state.health.protocol || "locus.v1"} | ${Number(state.health.heap_alloc_mib || 0).toFixed(1)} MiB`
    );
  } else {
    addBootStep("GET /healthz", "err", "unreachable");
  }

  addBootStep("GET /readyz", state.readyStatus === "ready" ? "ok" : "warn", state.readyStatus);

  addBootStep("GET /api/web/session", "pending", "checking…");
  await checkSession();
  if (steps.lastChild) steps.removeChild(steps.lastChild);
  if (state.authenticated) {
    addBootStep("GET /api/web/session", "ok", `device: ${state.deviceName || state.deviceId}`);
    addBootStep("WS /v1/web/ws", "ok", "opening stream + sync.request");
  } else {
    addBootStep("GET /api/web/session", "warn", "unpaired (pair_token required)");
  }

  setTimeout(dismissBoot, reducedMotionMql.matches ? 250 : 500);
}

// ---------------------------------------------------------------------------
// Session & WebSocket Transport (pluggable: embedded session | Hub Noise_IK)
// ---------------------------------------------------------------------------
async function checkSession() {
  try {
    const data = await transport.checkSession();
    state.authenticated = Boolean(data.authenticated);
    state.deviceId = data.device_id || "";
    state.deviceName = data.device_name || "";
    if (state.authenticated) {
      connectWS();
    } else {
      disconnectWS();
    }
  } catch (err) {
    setError(err.message || "Unable to reach locusd");
  }
  applyScreenVisibility();
  renderAll();
}

function setLandingStage(stageName, fromUser = false) {
  if (!SCENE_STAGES[stageName]) return;
  state.landingStage = stageName;
  if (fromUser) {
    manualStageLockUntil = Date.now() + 8000;
  }
  for (const btn of document.querySelectorAll("#scene-stage-controls .stage-btn")) {
    btn.setAttribute("aria-pressed", String(btn.dataset.stage === stageName));
  }
  const info = SCENE_STAGES[stageName];
  const tag = $("scene-stage-tag");
  const cap = $("scene-stage-caption");
  if (tag) tag.textContent = info.tag;
  if (cap) cap.textContent = info.caption;
  if (landingScene) landingScene.setStage(stageName);
}

function setActiveStepperIndex(idx) {
  const dots = document.querySelectorAll("#vault-stepper .vault-stepper-dot");
  for (const dot of dots) {
    if (Number(dot.dataset.stepIdx) === idx) {
      dot.setAttribute("aria-current", "step");
    } else {
      dot.removeAttribute("aria-current");
    }
  }
  const counter = $("vault-step-counter");
  if (counter) {
    counter.textContent = `${String(idx + 1).padStart(2, "0")} / 05`;
  }
}

function syncActiveLandingStageFromScroll() {
  if (state.authenticated || state.publicRoute !== "landing") return;
  const sections = Array.from(document.querySelectorAll("[data-scene-stage]"));
  if (!sections.length) return;
  const focusY = window.innerWidth <= 920 ? window.innerHeight * 0.56 : window.innerHeight * 0.45;
  let best = sections[0];
  let bestDist = Infinity;
  for (const sec of sections) {
    const r = sec.getBoundingClientRect();
    if (r.top <= focusY && r.bottom >= focusY) {
      best = sec;
      break;
    }
    const dist = Math.min(Math.abs(r.top - focusY), Math.abs(r.bottom - focusY));
    if (dist < bestDist) {
      bestDist = dist;
      best = sec;
    }
  }
  const next = best.dataset.sceneStage;
  const idx = Number(best.dataset.stepIdx);
  if (next) landingScene?.setStage(next);
  if (!Number.isNaN(idx)) setActiveStepperIndex(idx);
}

function handleLandingScroll() {
  if (state.authenticated || state.publicRoute !== "landing") return;
  const header = $("lp-header");
  if (header) header.dataset.scrolled = String(window.scrollY > 36);
}

function mountLandingExperience() {
  if (!landingScene) {
    landingScene = createLandingScene();
  }
  if (!landingScrollBound) {
    window.addEventListener("scroll", handleLandingScroll, { passive: true });
    landingScrollBound = true;
  }
  handleLandingScroll();
}

function unmountLandingExperience() {
  if (landingScrollBound) {
    window.removeEventListener("scroll", handleLandingScroll);
    landingScrollBound = false;
  }
  if (landingScene) {
    landingScene.dispose();
    landingScene = null;
  }
}

function mountSignInVisual() {
  const pre = $("signin-ascii-cube");
  if (pre && !signInAscii) {
    signInAscii = mountSignInAscii(pre);
  }
}

function unmountSignInVisual() {
  if (signInAscii) {
    signInAscii.dispose();
    signInAscii = null;
  }
}

function navigatePublic(route, push = true) {
  const target = route === "signin" ? "signin" : "landing";
  state.publicRoute = target;
  if (push && transport.mode !== "noise") {
    const nextPath = target === "signin" ? "/signin" : "/";
    if (window.location.pathname !== nextPath) {
      history.pushState({ publicRoute: target }, "", nextPath);
    }
  }
  applyScreenVisibility();
  window.scrollTo({ top: 0, behavior: "auto" });
  if (target === "signin") {
    const focusEl = $("ps-passkey-login") && !$("ps-passkey-login").hidden ? $("ps-passkey-login") : $("ps-token-input");
    if (focusEl) focusEl.focus({ preventScroll: true });
  }
}

function applyScreenVisibility() {
  const landing = $("landing-screen");
  const pair = $("pair-screen");
  const app = $("app-shell");
  if (!state.bootDone) return;

  if (state.authenticated) {
    document.body.dataset.surface = "app";
    if (landing) landing.hidden = true;
    if (pair) pair.hidden = true;
    if (app) app.hidden = false;
    unmountLandingExperience();
    unmountSignInVisual();
    const docTitles = {
      threads: "Locus — Threads",
      queue: "Locus — Action Queue",
      activity: "Locus — Activity Stream",
      system: "Locus — System",
      desktop: "Locus — Desktop",
    };
    document.title = docTitles[state.activeTab] || "Locus — Control Room";
    return;
  }

  if (app) app.hidden = true;
  if (transport.mode === "noise" || state.publicRoute === "signin") {
    document.body.dataset.surface = "signin";
    if (landing) landing.hidden = true;
    if (pair) pair.hidden = false;
    unmountLandingExperience();
    mountSignInVisual();
    document.title = "Locus — Sign in";
  } else {
    document.body.dataset.surface = "landing";
    if (pair) pair.hidden = true;
    if (landing) landing.hidden = false;
    unmountSignInVisual();
    mountLandingExperience();
    document.title = "Locus — Self-Hosted Zero-Trust AI Agent Daemon";
  }
}

function disconnectWS() {
  if (reconnectTimer) {
    clearTimeout(reconnectTimer);
    reconnectTimer = null;
  }
  if (conn) {
    conn.close();
    conn = null;
  }
  state.connected = false;
  state.reconnecting = false;
  state.streamingEnabled = false;
}

function scheduleReconnect() {
  if (!state.authenticated) return;
  state.reconnecting = true;
  state.reconnectAttempts += 1;
  const delay = Math.min(15000, Math.round(1000 * Math.pow(1.6, Math.min(6, state.reconnectAttempts - 1))));
  if (reconnectTimer) clearTimeout(reconnectTimer);
  reconnectTimer = setTimeout(connectWS, delay);
  renderHeaderAndConn();
}

function connectWS() {
  if (reconnectTimer) {
    clearTimeout(reconnectTimer);
    reconnectTimer = null;
  }
  if (conn) {
    conn.close();
    conn = null;
  }
  if (!state.authenticated) return;

  conn = transport.connect({
    onOpen: (info) => {
      if (info && info.device_id) state.deviceId = info.device_id;
      if (info && info.device_name) state.deviceName = info.device_name;
      state.connected = true;
      state.reconnecting = false;
      state.reconnectAttempts = 0;
      setError("");
      requestFullSync();
      fetchPasskeys();
      renderAll();
    },
    onEnvelope: (env) => handleEnvelope(env),
    onClose: (ev) => {
      state.connected = false;
      state.streamingEnabled = false;
      if (ev && ev.code === 1008) {
        state.authenticated = false;
        state.reconnecting = false;
        setError("Session revoked or unauthorized (close 1008). Pair again with locus pair.");
        applyScreenVisibility();
        renderAll();
        return;
      }
      if (state.authenticated) {
        scheduleReconnect();
      } else {
        renderHeaderAndConn();
      }
    },
    onError: (err) => {
      state.connected = false;
      if (err && err.message) setError(err.message);
      renderHeaderAndConn();
    },
  });
}

function requestFullSync() {
  sendFrame("sync.request", { last_seen_seq: state.lastSeenSeq, thread_id: state.threadId });
  sendFrame("bot.list", {});
  sendFrame("memory.list", { scope: "global" });
  sendFrame("routine.list", {});
  sendFrame("skill.list", {});
  sendFrame("mcp.status", {});
  sendFrame("device.list", {});
  sendFrame("policy.mode.get", {});
  sendFrame("desktop.status", {});
  sendFrame("thread.list", {});
  sendFrame("llm.config.get", {});
  fetchPasskeys();
  fetchVoiceStatus();
  if (transport.mode === "noise") {
    sendFrame("daemon.status", {});
  }
}

// ---------------------------------------------------------------------------
// Wire Protocol Frame Handler
// ---------------------------------------------------------------------------
function handleEnvelope(env) {
  if (typeof env.seq === "number" && env.seq > state.lastSeenSeq) {
    state.lastSeenSeq = env.seq;
  }
  const kind = env.kind || "";
  const p = env.payload || {};

  switch (kind) {
    case "sync.catchup": {
      if (typeof p.last_seen_seq === "number" && p.last_seen_seq > state.lastSeenSeq) {
        state.lastSeenSeq = p.last_seen_seq;
      }
      if (Array.isArray(p.bots)) {
        state.bots = p.bots;
        if (state.bots.length > 0 && !state.bots.some((b) => b.id === state.activeBotId)) {
          state.activeBotId = state.bots[0].id;
        }
      }
      if (Array.isArray(p.tasks)) {
        for (const tk of p.tasks) {
          state.tasks.set(tk.id, tk);
        }
      }
      if (Array.isArray(p.messages)) {
        state.messages = p.messages.map((m) => ({
          id: m.id,
          role: m.role,
          taskId: m.task_id || "",
          content: m.content || "",
          streaming: false,
        }));
      }
      if (Array.isArray(p.pending_approvals)) {
        state.approvals = p.pending_approvals.map(normalizeApproval);
      }
      if (Array.isArray(p.events)) {
        for (const ev of p.events) {
          ingestEvent(ev.seq, ev.kind, ev.payload);
        }
      }
      break;
    }

    case "chat.accepted": {
      if (p.task_id && !state.tasks.has(p.task_id)) {
        state.tasks.set(p.task_id, {
          id: p.task_id,
          bot_id: p.bot_id || state.activeBotId,
          thread_id: p.thread_id || state.threadId,
          status: "queued",
          tainted: false,
          step_count: 0,
          max_steps: 25,
          tokens_used: 0,
          cost_usd: 0,
        });
      }
      break;
    }

    case "chat.chunk": {
      const taskId = p.task_id || "unknown";
      const text = p.text || "";
      const done = Boolean(p.done);
      let msgId = state.streamingMessages.get(taskId);
      let existing = msgId ? state.messages.find((m) => m.id === msgId) : null;
      if (!existing) {
        msgId = `stream-${taskId}-${env.seq || Date.now()}`;
        existing = { id: msgId, role: "assistant", taskId, content: "", streaming: !done };
        state.messages.push(existing);
        state.streamingMessages.set(taskId, msgId);
      }
      if (text) existing.content += text;
      existing.streaming = !done;
      if (done) state.streamingMessages.delete(taskId);
      break;
    }

    case "task.state": {
      const id = p.task_id || p.id;
      if (id) {
        const prev = state.tasks.get(id) || { id };
        state.tasks.set(id, {
          ...prev,
          id,
          status: p.status || prev.status || "running",
          tainted: p.tainted !== undefined ? Boolean(p.tainted) : Boolean(prev.tainted),
          step_count: p.step_count !== undefined ? p.step_count : prev.step_count,
          max_steps: p.max_steps !== undefined ? p.max_steps : prev.max_steps,
          tokens_used: p.tokens_used !== undefined ? p.tokens_used : prev.tokens_used,
          cost_usd: p.cost_usd !== undefined ? p.cost_usd : prev.cost_usd,
        });
        if (["completed", "failed", "cancelled"].includes(p.status)) {
          const msgId = state.streamingMessages.get(id);
          if (msgId) {
            const msg = state.messages.find((m) => m.id === msgId);
            if (msg) msg.streaming = false;
            state.streamingMessages.delete(id);
          }
        }
      }
      pushActivity(env.seq, kind, p);
      break;
    }

    case "task.cancelled": {
      if (p.task_id && state.tasks.has(p.task_id)) {
        state.tasks.get(p.task_id).status = "cancelled";
      }
      pushActivity(env.seq, kind, p);
      break;
    }

    case "step.event": {
      recordStepEvent(env.seq, p);
      pushActivity(env.seq, kind, p);
      break;
    }

    case "approval.request": {
      const ap = normalizeApproval(p);
      state.approvals = state.approvals.filter((a) => a.id !== ap.id);
      state.approvals.push(ap);
      pushActivity(env.seq, kind, p);
      break;
    }

    case "approval.decided": {
      state.approvals = state.approvals.filter((a) => a.id !== p.approval_id);
      pushActivity(env.seq, kind, p);
      break;
    }

    case "takeover.request": {
      state.takeover = {
        taskId: p.task_id || "",
        reason: p.reason || "manual_review",
        url: p.url || "",
      };
      pushActivity(env.seq, kind, p);
      break;
    }

    case "takeover.resumed": {
      state.takeover = null;
      state.browserFrame = null;
      state.streamingEnabled = false;
      pushActivity(env.seq, kind, p);
      break;
    }

    case "secret.form": {
      state.secretForm = {
        formId: p.form_id || "",
        taskId: p.task_id || "",
        label: p.label || "Secret value",
      };
      pushActivity(env.seq, kind, { form_id: p.form_id, task_id: p.task_id, label: p.label });
      break;
    }

    case "secret.accepted": {
      state.secretForm = null;
      pushActivity(env.seq, kind, { form_id: p.form_id, ok: true });
      break;
    }

    case "browser.frame": {
      state.browserFrame = {
        url: p.url || "",
        jpegBase64: p.jpeg_base64 || "",
      };
      break;
    }

    case "browser.stream.ok": {
      state.streamingEnabled = Boolean(p.enabled);
      if (!state.streamingEnabled) state.browserFrame = null;
      break;
    }

    case "browser.record.ok": {
      state.recordingSkill = Boolean(p.recording);
      state.recordingSkillName = p.skill_name || p.name || "";
      if (!state.recordingSkill && p.skill_id) {
        sendFrame("skill.list", {});
      }
      pushActivity(env.seq, kind, p);
      break;
    }

    case "bot.list": {
      state.bots = Array.isArray(p.bots) ? p.bots : [];
      if (state.bots.length > 0 && !state.bots.some((b) => b.id === state.activeBotId)) {
        state.activeBotId = state.bots[0].id;
      }
      break;
    }

    case "memory.list": {
      state.memories = Array.isArray(p.memories) ? p.memories : [];
      break;
    }

    case "memory.upserted": {
      if (p.memory) {
        state.memories = state.memories.filter((m) => m.id !== p.memory.id);
        state.memories.unshift(p.memory);
      }
      break;
    }

    case "memory.deleted": {
      state.memories = state.memories.filter((m) => m.id !== p.id);
      break;
    }

    case "routine.list": {
      state.routines = Array.isArray(p.routines) ? p.routines : [];
      break;
    }

    case "routine.degraded": {
      if (p.routine_id) state.degradedRoutines.add(p.routine_id);
      pushActivity(env.seq, kind, p);
      break;
    }

    case "routine.run.ok": {
      sendFrame("routine.list", {});
      pushActivity(env.seq, kind, p);
      break;
    }

    case "skill.list": {
      state.skills = Array.isArray(p.skills) ? p.skills : [];
      break;
    }

    case "mcp.status":
    case "mcp.refreshed": {
      state.mcpServers = Array.isArray(p.servers) ? p.servers : [];
      if (p.error) setError(p.error);
      break;
    }

    case "openconnector.configured": {
      state.mcpServers = Array.isArray(p.servers) ? p.servers : [];
      if (p.error) {
        setError(p.error);
        showToast("Open Connector saved (refresh warning)", "accent");
      } else {
        setError("");
        showToast("Open Connector connected & refreshed", "ok");
      }
      break;
    }

    case "policy.mode": {
      if (p.mode === "restricted" || p.mode === "safe_turbo" || p.mode === "turbo") {
        state.approvalMode = p.mode;
      }
      break;
    }

    case "desktop.status": {
      state.desktopStatus = p;
      state.desktopTakeover = Boolean(p.human_takeover);
      renderDesktop();
      break;
    }

    case "desktop.frame": {
      state.desktopFrame = {
        display: p.display || "",
        jpegBase64: p.jpeg_base64 || "",
        width: p.width || 0,
        height: p.height || 0,
      };
      renderDesktop();
      break;
    }

    case "desktop.stream.ok": {
      state.desktopStreaming = Boolean(p.enabled);
      if (!state.desktopStreaming) state.desktopFrame = null;
      renderDesktop();
      break;
    }

    case "desktop.takeover.ok": {
      state.desktopTakeover = Boolean(p.active);
      renderDesktop();
      break;
    }

    case "desktop.secret.accepted": {
      showToast("Secret typed directly into desktop", "ok");
      break;
    }

    case "task.steered": {
      if (p.accepted) {
        showToast("Steered running task", "ok");
      }
      pushActivity(env.seq, kind, p);
      break;
    }

    case "thread.list": {
      state.threads = Array.isArray(p.threads) ? p.threads : [];
      renderThreadSelect();
      break;
    }

    case "thread.messages": {
      if (p.thread_id && p.thread_id === state.threadId) {
        state.messages = Array.isArray(p.messages) ? p.messages : [];
        state.streamingMessages.clear();
        renderThreads();
      }
      break;
    }

    case "llm.config": {
      state.llmConfig = p;
      renderLLMConfig();
      break;
    }

    case "device.list": {
      state.devices = Array.isArray(p.devices) ? p.devices : [];
      break;
    }

    case "device.revoked": {
      sendFrame("device.list", {});
      pushActivity(env.seq, kind, p);
      break;
    }

    case "daemon.status": {
      applyHealthSnapshot(p, p.readyz || "ready");
      break;
    }

    case "error": {
      if (p.error) setError(p.error);
      pushActivity(env.seq, kind, p);
      break;
    }

    case "pong":
      break;

    default: {
      if (env.seq > 0) pushActivity(env.seq, kind, p);
      break;
    }
  }

  renderAll();
}

function ingestEvent(seq, kind, payload) {
  pushActivity(seq, kind, payload);
  if (kind === "step.event") {
    recordStepEvent(seq, payload);
  } else if (kind === "routine.degraded" && payload && payload.routine_id) {
    state.degradedRoutines.add(payload.routine_id);
  } else if (kind === "takeover.request" && payload) {
    state.takeover = {
      taskId: payload.task_id || "",
      reason: payload.reason || "manual_review",
      url: payload.url || "",
    };
  }
}

function recordStepEvent(seq, payload) {
  const p = safeParseJSON(payload);
  const taskId = p.task_id || "unknown";
  if (!state.taskSteps.has(taskId)) state.taskSteps.set(taskId, []);
  const list = state.taskSteps.get(taskId);
  const key = `${seq}-${p.step_index ?? list.length}-${p.kind || "step"}`;
  if (list.some((s) => s.key === key)) return;
  list.push({
    key,
    seq: seq || 0,
    stepIndex: p.step_index ?? list.length,
    kind: p.kind || "step",
    payload: p.payload !== undefined ? p.payload : p,
  });
  if (list.length > 100) list.shift();
}

function normalizeApproval(raw) {
  const argsObj = raw.args !== undefined ? raw.args : raw.args_json;
  const argsText = typeof argsObj === "string"
    ? tryPrettyJSON(argsObj)
    : JSON.stringify(argsObj ?? {}, null, 2);
  return {
    id: raw.approval_id || raw.id || "",
    taskId: raw.task_id || "",
    toolName: raw.tool_name || "tool",
    argsText,
    tainted: Boolean(raw.tainted),
    reviewVerdict: raw.review_verdict || "",
    reviewNote: raw.review_note || "",
    diffStat: raw.diff_stat || "",
    expiresAt: raw.expires_at || "",
  };
}

function tryPrettyJSON(str) {
  try {
    return JSON.stringify(JSON.parse(str), null, 2);
  } catch {
    return str;
  }
}

function pushActivity(seq, kind, payload) {
  if (!kind) return;
  const key = `${seq}-${kind}`;
  if (state.activities.some((a) => a.key === key)) return;
  const full = typeof payload === "string" ? tryPrettyJSON(payload) : JSON.stringify(payload || {}, null, 2);
  state.activities.push({
    key,
    seq: seq || 0,
    kind,
    full,
    severity:
      kind === "error" || kind === "task.failed" ? "danger"
      : kind === "routine.degraded" || kind === "approval.request" || kind === "takeover.request" ? "alert"
      : "normal",
  });
  if (state.activities.length > 250) {
    state.activities = state.activities.slice(-250);
  }
}

// ---------------------------------------------------------------------------
// Live ASCII System Map (uses ONLY real backend status data)
// ---------------------------------------------------------------------------
function buildSystemMapData() {
  const taskArr = Array.from(state.tasks.values());
  const activeTasks = taskArr.filter((t) =>
    ["running", "queued", "waiting_approval", "waiting_takeover"].includes(t.status)
  );
  const daemonBadge = state.connected ? "[ONLINE]" : state.reconnecting ? "[RETRY]" : "[OFFLINE]";
  const daemonGap = " ".repeat(Math.max(1, 17 - daemonBadge.length));
  const daemonCls = state.connected ? "topo-ok" : state.reconnecting ? "topo-warn" : "topo-danger";

  const sbModeRaw = state.health?.sandbox_mode || "unknown";
  const sbLabel = (sbModeRaw === "bwrap" ? "bwrap [OK]" : sbModeRaw === "restricted" ? "restricted[!]" : sbModeRaw)
    .slice(0, 13)
    .padEnd(13, " ");
  const sbCls = sbModeRaw === "bwrap" ? "topo-ok" : sbModeRaw === "restricted" ? "topo-warn" : "topo-dim";

  const bd = state.health?.browserd;
  const browserText = (
    state.streamingEnabled || bd?.state === "streaming" ? "STREAMING"
    : state.takeover ? "TAKEOVER"
    : bd?.state === "active" ? `ACTIVE (${bd.active_workers})`
    : "IDLE 0-FPS"
  ).slice(0, 13).padEnd(13, " ");
  const browserCls =
    state.streamingEnabled || bd?.state === "streaming" || bd?.state === "active" ? "topo-ok"
    : state.takeover ? "topo-warn"
    : "topo-dim";

  const mcpConnected = state.mcpServers.length > 0
    ? state.mcpServers.filter((s) => s.connected).length
    : (state.health?.mcp?.connected ?? 0);
  const mcpTotal = state.mcpServers.length > 0
    ? state.mcpServers.length
    : (state.health?.mcp?.configured ?? 0);
  const mcpTools = state.mcpServers.length > 0
    ? state.mcpServers.reduce((acc, s) => acc + (s.tool_count || 0), 0)
    : (state.health?.mcp?.tool_count ?? 0);
  const mcpText = (mcpTotal === 0 ? "0 CONFIGURED" : `${mcpConnected}/${mcpTotal} UP (${mcpTools}t)`)
    .slice(0, 13)
    .padEnd(13, " ");
  const mcpCls = mcpTotal === 0 ? "topo-dim" : mcpConnected > 0 ? "topo-ok" : "topo-warn";

  const taskPad = `${activeTasks.length} ACTIVE`.padEnd(13, " ");
  const taskCls = activeTasks.length > 0 ? "topo-accent" : "topo-dim";
  const readyUpper = (state.readyStatus || "unknown").toUpperCase();
  const readyPad = readyUpper.slice(0, 13).padEnd(13, " ");
  const readyCls = state.readyStatus === "ready" ? "topo-ok" : state.readyStatus === "unreachable" ? "topo-danger" : "topo-warn";

  // Exact 51-column geometry: arrows align dead-center at columns 8, 25, and 42.
  const lines = [
    [["           ┌───────────────────────────┐", "topo-box"]],
    [
      ["           │", "topo-box"],
      [`  locusd${daemonGap}`, "topo-node"],
      [daemonBadge, daemonCls],
      ["  ", ""],
      ["│", "topo-box"],
    ],
    [
      ["           │", "topo-box"],
      ["  readyz: ", "topo-dim"],
      [readyPad, readyCls],
      ["    ", ""],
      ["│", "topo-box"],
    ],
    [
      ["           │", "topo-box"],
      ["  tasks:  ", "topo-dim"],
      [taskPad, taskCls],
      ["    ", ""],
      ["│", "topo-box"],
    ],
    [["           └─────────────┬─────────────┘", "topo-box"]],
    [["        ┌────────────────┼────────────────┐", "topo-box"]],
    [["        ▼                ▼                ▼", "topo-box"]],
    [["┌───────────────┐┌───────────────┐┌───────────────┐", "topo-box"]],
    [
      ["│", "topo-box"], [" SANDBOX       ", "topo-node"], ["│", "topo-box"],
      ["│", "topo-box"], [" browserd      ", "topo-node"], ["│", "topo-box"],
      ["│", "topo-box"], [" TOOL GATEWAYS ", "topo-node"], ["│", "topo-box"],
    ],
    [
      ["│ ", "topo-box"], [sbLabel, sbCls], [" │", "topo-box"],
      ["│ ", "topo-box"], [browserText, browserCls], [" │", "topo-box"],
      ["│ ", "topo-box"], [mcpText, mcpCls], [" │", "topo-box"],
    ],
    [["└───────────────┘└───────────────┘└───────────────┘", "topo-box"]],
  ];

  const srSummary =
    `locusd is ${state.connected ? "online" : "offline"} (readyz: ${state.readyStatus}), ` +
    `${plural(activeTasks.length, "active task", "active tasks")}, sandbox mode ${sbModeRaw}, ` +
    `browserd ${browserText.trim().toLowerCase()}, MCP gateways ${mcpConnected} of ${mcpTotal} connected (${plural(mcpTools, "tool", "tools")}).`;

  return { lines, srSummary };
}

function renderTopologyInto(container, lines) {
  if (!container) return;
  container.replaceChildren();
  for (const tokens of lines) {
    const lineDiv = el("div", "topo-line");
    for (const [text, cls] of tokens) {
      if (cls) {
        lineDiv.append(el("span", cls, text));
      } else {
        lineDiv.append(document.createTextNode(text));
      }
    }
    container.append(lineDiv);
  }
}

// ---------------------------------------------------------------------------
// Renderers
// ---------------------------------------------------------------------------
function renderAll() {
  renderHeaderAndConn();
  renderTelemetryAndTopology();
  renderStartScreen();
  renderThreads();
  renderTaskRail();
  renderQueue();
  renderActivity();
  renderSystemPanels();
  renderDesktop();
}

function stripInternalToolEcho(text) {
  const lines = String(text || "").split("\n");
  const kept = lines.filter((line) => !/^\s*(Proposed tool call|Tool result)\s*\(step\s+\d+\):/i.test(line));
  return kept.join("\n").trim();
}

function appendInlineMarkdown(parent, text) {
  const re = /(`[^`]+`|\*\*[^*]+\*\*|\[[^\]]+\]\(https?:\/\/[^\s)]+\))/g;
  let last = 0;
  let m;
  while ((m = re.exec(text)) !== null) {
    if (m.index > last) {
      parent.append(document.createTextNode(text.slice(last, m.index)));
    }
    const tok = m[0];
    if (tok.startsWith("`") && tok.endsWith("`")) {
      parent.append(el("code", "md-code", tok.slice(1, -1)));
    } else if (tok.startsWith("**") && tok.endsWith("**")) {
      parent.append(el("strong", "md-strong", tok.slice(2, -2)));
    } else {
      const lm = tok.match(/^\[([^\]]+)\]\((https?:\/\/[^\s)]+)\)$/);
      if (lm) {
        const a = el("a", "md-link", lm[1]);
        a.href = lm[2];
        a.target = "_blank";
        a.rel = "noopener noreferrer";
        parent.append(a);
      } else {
        parent.append(document.createTextNode(tok));
      }
    }
    last = re.lastIndex;
  }
  if (last < text.length) {
    parent.append(document.createTextNode(text.slice(last)));
  }
}

function renderMessageBody(content, role) {
  const body = el("div", "msg-body");
  const raw = role === "user" ? String(content || "") : stripInternalToolEcho(content);
  if (!raw) {
    body.textContent = String(content || "").trim() ? "Completed (see step trace on the right)." : "";
    return body;
  }
  if (role === "user") {
    body.textContent = raw;
    return body;
  }

  const lines = raw.replace(/\r\n/g, "\n").split("\n");
  let inCode = false;
  let codeLines = [];
  let listEl = null;

  const flushList = () => {
    if (listEl) {
      body.append(listEl);
      listEl = null;
    }
  };

  for (const line of lines) {
    if (line.trim().startsWith("```")) {
      flushList();
      if (inCode) {
        const pre = el("pre", "md-pre");
        pre.append(el("code", "", codeLines.join("\n")));
        body.append(pre);
        codeLines = [];
        inCode = false;
      } else {
        inCode = true;
      }
      continue;
    }
    if (inCode) {
      codeLines.push(line);
      continue;
    }
    const bullet = line.match(/^\s*[-*]\s+(.*)$/);
    if (bullet) {
      if (!listEl) listEl = el("ul", "md-list");
      const li = el("li");
      appendInlineMarkdown(li, bullet[1]);
      listEl.append(li);
      continue;
    }
    flushList();
    if (!line.trim()) continue;
    const heading = line.match(/^#{1,3}\s+(.*)$/);
    if (heading) {
      const h = el("div", "md-heading");
      appendInlineMarkdown(h, heading[1]);
      body.append(h);
      continue;
    }
    const p = el("p", "md-p");
    appendInlineMarkdown(p, line);
    body.append(p);
  }
  flushList();
  if (inCode && codeLines.length) {
    const pre = el("pre", "md-pre");
    pre.append(el("code", "", codeLines.join("\n")));
    body.append(pre);
  }
  return body;
}

function renderHeaderAndConn() {
  const connState = state.connected ? "online" : state.reconnecting ? "reconnecting" : "offline";
  const label = state.connected ? "ONLINE" : state.reconnecting ? `RETRY #${state.reconnectAttempts}` : "OFFLINE";
  const glyph = state.connected ? "●" : state.reconnecting ? currentSpinnerGlyph() : "○";

  for (const [pillId, gId, lId] of [
    ["conn-pill", "conn-glyph", "conn-label"],
    ["mobile-conn-pill", "mobile-conn-glyph", "mobile-conn-label"],
  ]) {
    const pill = $(pillId);
    if (!pill) continue;
    pill.dataset.state = connState;
    $(gId).textContent = glyph;
    $(lId).textContent = label;
  }

  // Real pending count ONLY (1-4 remain keyboard hints, never counts)
  const pendingCount = state.approvals.length + (state.takeover ? 1 : 0) + (state.secretForm ? 1 : 0);
  const badge = $("queue-badge");
  badge.hidden = pendingCount === 0;
  badge.textContent = `!${pendingCount}`;
  badge.setAttribute("aria-label", plural(pendingCount, "pending action", "pending actions"));

  const chatInput = $("chat-input");
  const chatSend = $("chat-send");
  const chatMic = $("chat-mic");
  if (chatInput && chatSend) {
    chatInput.disabled = !state.connected;
    chatSend.disabled = !state.connected || !chatInput.value.trim();
  }
  if (chatMic) {
    chatMic.hidden = state.voiceMode === "off";
    chatMic.disabled = !state.connected;
    chatMic.setAttribute("aria-pressed", String(state.voiceListening));
    chatMic.textContent = state.voiceListening ? "Stop" : "Mic";
  }

  const botSelect = $("bot-select");
  if (botSelect) {
    const bots = state.bots.length ? state.bots : [{ id: "bot-default", name: "bot-default" }];
    if (botSelect.options.length !== bots.length || !Array.from(botSelect.options).every((o, i) => o.value === bots[i].id)) {
      botSelect.replaceChildren();
      for (const b of bots) {
        const opt = el("option", "", b.name ? `${b.name} (${b.id})` : b.id);
        opt.value = b.id;
        botSelect.append(opt);
      }
    }
    botSelect.value = state.activeBotId;
  }
}

function renderSandboxPopover(sbMode) {
  const btn = $("tel-sandbox");
  const btnText = $("tel-sandbox-text");
  const title = $("sandbox-popover-title");
  const summary = $("sandbox-popover-summary");
  const detail = $("sandbox-popover-detail");
  const reasonEl = $("sandbox-popover-reason");
  if (!btn || !summary || !detail || !reasonEl) return;

  const isBwrap = sbMode === "bwrap";
  const isRestricted = sbMode === "restricted";
  const labelText = isRestricted ? "SANDBOX: restricted [!]" : isBwrap ? "SANDBOX: bwrap [OK]" : `SANDBOX: ${sbMode || "--"}`;
  if (btnText) btnText.textContent = labelText;
  else btn.textContent = labelText;
  btn.dataset.attention = isBwrap ? "ok" : isRestricted ? "warn" : "unknown";

  if (isRestricted) {
    title.textContent = "SANDBOX: RESTRICTED [ATTENTION]";
    summary.textContent = "Running in restricted subprocess fallback — Linux namespace isolation (bwrap) is not active on this host.";
    detail.textContent = "Host secrets are still stripped from child processes and dangerous commands are filtered, but full --unshare-all filesystem/PID/network namespaces require installing bubblewrap (bwrap) on Linux.";
  } else if (isBwrap) {
    title.textContent = "SANDBOX: BWRAP [ISOLATED]";
    summary.textContent = "Full Bubblewrap (bwrap --unshare-all) namespace isolation is active.";
    detail.textContent = "Commands run inside an isolated mount/PID/IPC/network namespace with stripped host secrets and workspace-only write access.";
  } else {
    title.textContent = "SANDBOX STATUS";
    summary.textContent = "Awaiting /healthz sandbox probe from locusd.";
    detail.textContent = "Start locusd or click Refresh probes to inspect active sandbox isolation.";
  }

  const reason = state.health?.sandbox_reason;
  if (reason) {
    reasonEl.textContent = `daemon probe: ${reason}`;
    reasonEl.hidden = false;
  } else {
    reasonEl.hidden = true;
  }
}

function renderTelemetryAndTopology() {
  const heapVal = state.health ? Number(state.health.heap_alloc_mib || 0) : null;
  const capVal = Number(state.health?.memory_cap_mib || 1536);
  const lvl = heapVal !== null ? heapLevel(heapVal, capVal) : "ok";

  const heapWrap = $("tel-heap-wrap");
  if (heapWrap) {
    heapWrap.dataset.level = lvl;
    heapWrap.setAttribute("aria-valuemax", String(capVal));
    heapWrap.setAttribute("aria-valuenow", String(heapVal !== null ? Math.round(heapVal) : 0));
  }
  const topParts = heapVal !== null ? asciiBarParts(heapVal, capVal, 8) : { fill: "", empty: "········" };
  const fillEl = $("tel-heap-fill");
  const emptyEl = $("tel-heap-empty");
  if (fillEl) fillEl.textContent = topParts.fill;
  if (emptyEl) emptyEl.textContent = topParts.empty;
  $("tel-heap-val").textContent = heapVal !== null ? `${heapVal.toFixed(1)}/${capVal}M` : `--/${capVal}M`;

  renderSandboxPopover(state.health?.sandbox_mode || "");

  // Single authoritative sequence indicator (no duplicate in sidebar)
  $("tel-seq").textContent = `SEQ #${state.lastSeenSeq}`;

  // System Map (used in both Start Screen and System view)
  const mapData = buildSystemMapData();
  renderTopologyInto($("ascii-topology"), mapData.lines);
  const sysSum = $("topology-summary");
  if (sysSum) sysSum.textContent = mapData.srSummary;

  renderTopologyInto($("start-ascii-topology"), mapData.lines);
  const startSr = $("start-topology-sr");
  if (startSr) startSr.textContent = mapData.srSummary;

  // System HEAP Gauge + Sparkline
  const sysGaugeWrap = $("sys-heap-gauge-wrap");
  const sysGauge = $("sys-heap-gauge");
  if (sysGauge && sysGaugeWrap) {
    const pct = heapVal !== null ? `${((heapVal / Math.max(1, capVal)) * 100).toFixed(1)}%` : "--%";
    const sysParts = heapVal !== null ? asciiBarParts(heapVal, capVal, 16) : { fill: "", empty: "················" };
    sysGauge.dataset.level = lvl;
    sysGauge.replaceChildren();
    const row1 = el("div", "gauge-line");
    row1.append(
      el("span", "topo-dim", "HEAP  "),
      el("span", "gauge-bracket", "["),
      el("span", "gauge-fill", sysParts.fill),
      el("span", "gauge-empty", sysParts.empty),
      el("span", "gauge-bracket", "]"),
      el("span", "topo-node", ` ${pct}`)
    );
    const row2 = el("div", "gauge-line");
    row2.append(
      el("span", "topo-dim", "USED  "),
      el("span", "topo-node", heapVal !== null ? `${heapVal.toFixed(1)} / ${capVal} MiB` : `-- / ${capVal} MiB`)
    );
    sysGauge.append(row1, row2);
    sysGaugeWrap.setAttribute("aria-valuemax", String(capVal));
    sysGaugeWrap.setAttribute("aria-valuenow", String(heapVal !== null ? Math.round(heapVal) : 0));
  }

  const sparkEl = $("heap-sparkline");
  if (sparkEl) {
    sparkEl.textContent = buildSparkline(state.heapHistory, capVal);
  }

  const tag = $("health-status-tag");
  if (tag) {
    tag.textContent = state.health ? `[${(state.health.status || "ok").toUpperCase()}]` : "[OFFLINE]";
    tag.dataset.state = state.health?.status === "ok" ? "online" : "offline";
  }

  const readyLabel = $("health-ready-label");
  if (readyLabel) {
    readyLabel.textContent = `/readyz: ${state.readyStatus} | protocol: ${state.health?.protocol || "locus.v1"} | llm: ${state.health?.llm_mode || "--"}`;
  }

  const metrics = $("health-metrics");
  if (metrics) {
    metrics.replaceChildren();
    const pairs = [
      ["Uptime", state.health ? formatDuration(state.health.uptime_sec) : "--"],
      ["Goroutines", state.health?.goroutines ?? "--"],
      ["Heap Alloc", heapVal !== null ? `${heapVal.toFixed(2)} MiB` : "--"],
      ["Memory Cap", `${capVal} MiB`],
    ];
    for (const [k, v] of pairs) {
      const cell = el("div", "kv-cell");
      cell.append(el("span", "kv-k", k), el("span", "kv-v tabular", v));
      metrics.append(cell);
    }
  }
}

function renderStartScreen() {
  const llmMeta = $("start-llm-meta");
  if (llmMeta) {
    llmMeta.textContent = `llm: ${state.health?.llm_mode || "--"} | uptime: ${state.health ? formatDuration(state.health.uptime_sec) : "--"}`;
  }

  // Real system status key/values
  const statusList = $("start-status-list");
  if (statusList) {
    statusList.replaceChildren();
    const sbMode = state.health?.sandbox_mode || "--";
    const rows = [
      ["DAEMON", state.connected ? "ONLINE" : state.health ? "HTTP OK" : "OFFLINE", state.connected ? "ok" : state.health ? "warn" : "danger"],
      ["READYZ", (state.readyStatus || "--").toUpperCase(), state.readyStatus === "ready" ? "ok" : "warn"],
      ["SANDBOX", sbMode.toUpperCase(), sbMode === "bwrap" ? "ok" : sbMode === "restricted" ? "warn" : ""],
      ["PASSKEYS", String(state.passkeys.length), state.passkeys.length > 0 ? "ok" : ""],
    ];
    for (const [k, v, st] of rows) {
      const box = el("div", "status-kv");
      const valEl = el("span", "status-kv-v tabular", v);
      if (st) valEl.dataset.state = st;
      box.append(el("span", "status-kv-k", k), valEl);
      statusList.append(box);
    }
  }

  // Home Overview HEAP gauge
  const startHeapVal = $("start-heap-val");
  const startHeapGauge = $("start-heap-gauge");
  const startHeapWrap = $("start-heap-bar-wrap");
  if (state.health && startHeapVal && startHeapGauge) {
    const cap = Number(state.health.memory_cap_mib || 1536);
    const heap = Number(state.health.heap_alloc_mib || 0);
    const pct = Math.min(100, Math.round((heap / Math.max(1, cap)) * 100));
    startHeapVal.textContent = `${heap.toFixed(1)} / ${cap} MiB (${pct}%)`;
    const lvl = heapLevel(heap, cap);
    if (startHeapWrap) {
      startHeapWrap.setAttribute("aria-valuenow", String(Math.round(heap)));
      startHeapWrap.setAttribute("aria-valuemax", String(cap));
      startHeapWrap.dataset.level = lvl;
    }
    const { filled, empty } = asciiBarParts(heap, cap, 22);
    startHeapGauge.replaceChildren(
      el("span", "gauge-bracket", "["),
      el("span", `gauge-fill${lvl ? ` is-${lvl}` : ""}`, filled),
      el("span", "gauge-empty", empty),
      el("span", "gauge-bracket", "]")
    );
  } else if (startHeapVal && startHeapGauge) {
    startHeapVal.textContent = "-- / 1536 MiB";
    startHeapGauge.replaceChildren(
      el("span", "gauge-bracket", "["),
      el("span", "gauge-empty", "······················"),
      el("span", "gauge-bracket", "]")
    );
  }

  // First-time passkey onboarding offer after pairing with pair_token
  const onboard = $("passkey-onboard-banner");
  if (onboard) {
    const shouldShow =
      state.justPaired &&
      !state.passkeyBannerDismissed &&
      state.passkeys.length === 0 &&
      Boolean(window.PublicKeyCredential);
    onboard.hidden = !shouldShow;
  }

  // Pending queue summary
  const pendingCount = state.approvals.length + (state.takeover ? 1 : 0) + (state.secretForm ? 1 : 0);
  const qRow = $("start-queue-row");
  const qText = $("start-queue-text");
  if (qRow && qText) {
    qRow.dataset.pending = String(pendingCount > 0);
    qText.textContent = pendingCount > 0
      ? `Pending decisions: ${pendingCount} awaiting review`
      : "Pending decisions: 0 (queue clear)";
  }

  // Recent tasks summary (real state.tasks)
  const recentEl = $("start-recent-tasks");
  if (recentEl) {
    recentEl.replaceChildren();
    const tasks = Array.from(state.tasks.values()).reverse().slice(0, 4);
    if (tasks.length === 0) {
      recentEl.append(el("div", "empty-compact", "No recent tasks recorded. Select a prompt on the right or type below to dispatch one."));
    } else {
      for (const tk of tasks) {
        const row = el("div", "status-kv");
        row.append(
          el("span", "status-kv-k tabular", `${tk.id.slice(0, 10)} (${tk.step_count ?? 0}/${tk.max_steps || "?"})`),
          el("span", "status-kv-v", (tk.status || "unknown").toUpperCase())
        );
        recentEl.append(row);
      }
    }
  }
}

function renderThreads() {
  const start = $("threads-start");
  const list = $("message-list");
  const ovBtn = $("btn-toggle-overview");
  if (!start || !list) return;

  const hasAnyTainted = Array.from(state.tasks.values()).some((t) => t.tainted);
  $("taint-banner-inline").hidden = !hasAnyTainted;

  const hasMsgs = state.messages.length > 0;
  if (ovBtn) {
    ovBtn.hidden = !hasMsgs;
    ovBtn.textContent = state.showOverviewOverride ? "Back to thread" : "Overview";
  }

  if (!hasMsgs || state.showOverviewOverride) {
    start.hidden = false;
    list.hidden = true;
    return;
  }

  start.hidden = true;
  list.hidden = false;
  list.replaceChildren();

  for (const m of state.messages) {
    const isUser = m.role === "user";
    const row = el("div", `msg-row ${isUser ? "user" : "assistant"}${m.streaming ? " streaming" : ""}`);
    const head = el("div", "msg-head");
    head.append(el("span", "", isUser ? "> OPERATOR" : "$ LOCUS"));
    if (m.taskId) head.append(el("span", "muted", `[${m.taskId.slice(0, 8)}]`));
    if (m.streaming) {
      const spin = el("span", "ascii-spin", currentSpinnerGlyph());
      spin.setAttribute("aria-hidden", "true");
      head.append(spin);
    }
    row.append(head, renderMessageBody(m.content, m.role));
    list.append(row);
  }

  const scroller = $("threads-scroll");
  scroller.scrollTop = scroller.scrollHeight;
}

function renderTaskRail() {
  const allTasks = Array.from(state.tasks.values()).reverse();
  const hasTasks = allTasks.length > 0;
  const layout = $("threads-layout");
  const rail = $("task-rail");
  const toggleBtn = $("btn-toggle-inspector");

  // Collapse Live Task panel completely when there are no tasks
  layout.classList.toggle("no-tasks", !hasTasks);
  rail.hidden = !hasTasks || !state.inspectorOpen;
  if (toggleBtn) {
    toggleBtn.hidden = !hasTasks || state.activeTab !== "threads";
    toggleBtn.setAttribute("aria-expanded", String(hasTasks && state.inspectorOpen));
  }

  $("task-count-label").textContent = String(allTasks.length);
  const activeSlot = $("active-task-card");
  const stepSlot = $("step-trace-list");
  const recentSlot = $("recent-tasks-list");
  activeSlot.replaceChildren();
  stepSlot.replaceChildren();
  recentSlot.replaceChildren();

  if (!hasTasks) return;

  const active = allTasks.find((t) => ["running", "queued", "waiting_approval", "waiting_takeover"].includes(t.status)) || allTasks[0];
  const isRunning = ["running", "queued"].includes(active.status);
  const card = el("article", `task-card${active.tainted ? " tainted" : ""}`);
  const top = el("div", "task-top");
  const idRow = el("span", "mono");
  if (isRunning) {
    const sp = el("span", "ascii-spin", currentSpinnerGlyph());
    sp.setAttribute("aria-hidden", "true");
    idRow.append(sp, el("span", "", ` ${active.id.slice(0, 10)}`));
  } else {
    idRow.textContent = active.id.slice(0, 12);
  }
  const stTag = el("span", "term-tag", `[${(active.status || "unknown").toUpperCase()}]`);
  stTag.dataset.state = active.status || "queued";
  top.append(idRow, stTag);
  card.append(top);

  const barWrap = el("div");
  barWrap.setAttribute("role", "progressbar");
  barWrap.setAttribute("aria-label", "Task step progress");
  barWrap.setAttribute("aria-valuemin", "0");
  barWrap.setAttribute("aria-valuemax", String(active.max_steps || 25));
  barWrap.setAttribute("aria-valuenow", String(active.step_count || 0));
  const barDiv = el("div", "ascii-bar");
  barDiv.setAttribute("aria-hidden", "true");
  barDiv.dataset.level =
    active.status === "completed" ? "ok"
    : active.status === "failed" || active.status === "cancelled" ? "danger"
    : active.status === "waiting_approval" || active.status === "waiting_takeover" ? "warn"
    : "accent";
  const parts = asciiBarParts(active.step_count || 0, active.max_steps || 25, 12);
  barDiv.append(
    el("span", "gauge-bracket", "["),
    el("span", "gauge-fill", parts.fill),
    el("span", "gauge-empty", parts.empty),
    el("span", "gauge-bracket", "]"),
    el("span", "topo-node", ` ${active.step_count || 0}/${active.max_steps || "?"}`)
  );
  barWrap.append(barDiv);
  card.append(barWrap);

  const meta = el("div", "task-meta tabular");
  meta.append(el("span", "", `tok: ${active.tokens_used ?? 0}`));
  meta.append(el("span", "", `cost: $${Number(active.cost_usd || 0).toFixed(4)}`));
  card.append(meta);

  if (active.tainted) {
    card.append(el("div", "taint-banner", `TAINTED — ${findTaintSourceHint(active.id)}`));
  }

  if (["running", "queued", "waiting_approval", "waiting_takeover"].includes(active.status)) {
    const btnRow = el("div", "row-actions");
    if (active.status === "waiting_approval" || active.status === "waiting_takeover") {
      const reviewBtn = el("button", "btn btn-sm btn-primary", "Review in Queue");
      reviewBtn.type = "button";
      reviewBtn.addEventListener("click", () => selectTab("queue"));
      btnRow.append(reviewBtn);
    }
    const cancelBtn = el("button", "btn btn-sm btn-danger", "Cancel task");
    cancelBtn.type = "button";
    cancelBtn.addEventListener("click", () => sendFrame("task.cancel", { task_id: active.id }));
    btnRow.append(cancelBtn);
    card.append(btnRow);
  }
  activeSlot.append(card);

  const steps = state.taskSteps.get(active.id) || [];
  if (steps.length > 0) {
    stepSlot.append(el("span", "sub-label", `STEP TRACE (${steps.length})`));
    for (const s of [...steps].reverse().slice(0, 20)) {
      const det = el("details", "step-card");
      const sum = el("summary");
      const arrow = el("span", "disclosure-arrow", "▸");
      arrow.setAttribute("aria-hidden", "true");
      const glyph = s.kind === "tool_call" ? "[>]" : s.kind === "tool_result" ? "[<]" : "[*]";
      const gSpan = el("span", "muted", glyph);
      gSpan.setAttribute("aria-hidden", "true");
      sum.append(arrow, gSpan, el("span", "", `#${s.stepIndex} ${s.kind}`));
      det.append(sum, el("pre", "step-payload", JSON.stringify(s.payload, null, 2)));
      stepSlot.append(det);
    }
  }

  const others = allTasks.filter((t) => t.id !== active.id).slice(0, 5);
  if (others.length > 0) {
    recentSlot.append(el("span", "sub-label", "RECENT TASKS"));
    for (const tk of others) {
      const row = el("div", "task-card");
      const rt = el("div", "task-top");
      rt.append(el("span", "mono", tk.id.slice(0, 10)));
      const tag = el("span", "term-tag", `[${(tk.status || "done").toUpperCase()}]`);
      tag.dataset.state = tk.status || "completed";
      rt.append(tag);
      row.append(rt);
      recentSlot.append(row);
    }
  }
}

function makeFramedPanel(title, metaText, extraClass = "") {
  const panel = el("article", `term-frame${extraClass ? " " + extraClass : ""}`);
  const head = el("div", "frame-head");
  const marker = el("span", `frame-marker${extraClass === "tainted" ? " danger" : extraClass === "takeover" ? " accent" : ""}`, "▪");
  marker.setAttribute("aria-hidden", "true");
  const h = el("h2", "frame-title", title);
  const rule = el("span", "frame-rule");
  rule.setAttribute("aria-hidden", "true");
  head.append(marker, h, rule);
  if (metaText) head.append(el("span", "frame-meta", metaText));
  const body = el("div", "frame-body stack-sm");
  panel.append(head, body);
  return { panel, body };
}

function renderQueue() {
  const secretSlot = $("secret-slot");
  const takeoverSlot = $("takeover-slot");
  const approvalsSlot = $("approvals-slot");
  const empty = $("queue-empty");

  secretSlot.replaceChildren();
  takeoverSlot.replaceChildren();
  approvalsSlot.replaceChildren();

  const total = state.approvals.length + (state.takeover ? 1 : 0) + (state.secretForm ? 1 : 0);
  $("queue-summary").textContent = `${total} pending`;
  empty.hidden = total > 0;

  // Secret Form
  if (state.secretForm) {
    const sf = state.secretForm;
    const { panel, body } = makeFramedPanel(`SECRET HANDOFF // ${sf.label}`, "[MASKED]", "takeover");
    body.append(el("p", "muted", "Injected directly to browserd or vault.enc and cleared from memory. Never logged or stored in SQLite."));

    const form = el("form", "stack-sm");
    form.autocomplete = "off";
    const field = el("div", "field");
    field.append(el("label", "", sf.label.toUpperCase()));
    const inp = el("input");
    inp.type = "password";
    inp.required = true;
    inp.autocomplete = "off";
    inp.placeholder = "Enter secret value…";
    field.append(inp);

    const btn = el("button", "btn btn-primary");
    btn.type = "submit";
    const sp = el("span", "ascii-spin", currentSpinnerGlyph());
    sp.setAttribute("aria-hidden", "true");
    sp.hidden = true;
    btn.append(sp, el("span", "btn-label", "Submit masked secret"));
    form.append(field, btn);
    form.addEventListener("submit", (e) => {
      e.preventDefault();
      if (!inp.value) return;
      setButtonLoading(btn, true, "Submitting…");
      sendFrame("secret.submit", { form_id: sf.formId, value: inp.value });
      inp.value = "";
      setTimeout(() => { if (btn.isConnected) setButtonLoading(btn, false); }, 450);
    });
    body.append(form);
    secretSlot.append(panel);
  }

  // Browser Takeover + Teach-a-Task
  if (state.takeover) {
    const t = state.takeover;
    const { panel, body } = makeFramedPanel(
      `BROWSER TAKEOVER // ${t.reason.toUpperCase()}`,
      state.streamingEnabled ? "[LIVE]" : "[0 FPS]",
      "takeover"
    );
    if (t.url) body.append(el("pre", "code-well", t.url));

    const actions = el("div", "row-actions");
    const btnStream = el("button", "btn btn-primary", state.streamingEnabled ? "Stop stream (0 FPS)" : "Start live stream");
    btnStream.type = "button";
    btnStream.addEventListener("click", () => {
      sendFrame("browser.stream", { enabled: !state.streamingEnabled, task_id: t.taskId });
    });
    const btnResume = el("button", "btn btn-warn", "Resume task");
    btnResume.type = "button";
    btnResume.addEventListener("click", () => sendFrame("takeover.resume", { task_id: t.taskId }));
    actions.append(btnStream, btnResume);
    body.append(actions);

    if (state.browserFrame && state.browserFrame.jpegBase64) {
      const wrap = el("div", "browser-frame-wrap");
      const img = el("img");
      img.alt = "Live browser worker viewport (click to tap)";
      img.src = `data:image/jpeg;base64,${state.browserFrame.jpegBase64}`;
      wrap.addEventListener("click", (ev) => {
        const rect = img.getBoundingClientRect();
        if (rect.width <= 0 || rect.height <= 0) return;
        const x = Math.min(1, Math.max(0, (ev.clientX - rect.left) / rect.width));
        const y = Math.min(1, Math.max(0, (ev.clientY - rect.top) / rect.height));
        sendFrame("browser.input", { type: "tap", x, y });
      });
      wrap.append(img);
      body.append(wrap);

      const ctrlForm = el("form", "browser-controls");
      const typeInput = el("input");
      typeInput.type = "text";
      typeInput.placeholder = "Type text into active field…";
      const typeBtn = el("button", "btn btn-sm", "Send text");
      typeBtn.type = "submit";
      const scrollUp = el("button", "btn btn-sm", "Scroll ↑");
      scrollUp.type = "button";
      scrollUp.addEventListener("click", () => sendFrame("browser.input", { type: "scroll", delta_y: -360 }));
      const scrollDown = el("button", "btn btn-sm", "Scroll ↓");
      scrollDown.type = "button";
      scrollDown.addEventListener("click", () => sendFrame("browser.input", { type: "scroll", delta_y: 360 }));
      ctrlForm.append(typeInput, typeBtn, scrollUp, scrollDown);
      ctrlForm.addEventListener("submit", (e) => {
        e.preventDefault();
        if (!typeInput.value) return;
        sendFrame("browser.input", { type: "type", text: typeInput.value });
        typeInput.value = "";
      });
      body.append(ctrlForm);
    }

    const recRow = el("form", "browser-controls");
    const recInput = el("input");
    recInput.type = "text";
    recInput.placeholder = "Skill name for Teach-a-Task…";
    recInput.value = state.recordingSkillName;
    recInput.disabled = state.recordingSkill;
    const recBtn = el("button", `btn btn-sm${state.recordingSkill ? " btn-danger" : ""}`, state.recordingSkill ? "Stop & save skill" : "Record skill");
    recBtn.type = "submit";
    recRow.append(recInput, recBtn);
    recRow.addEventListener("submit", (e) => {
      e.preventDefault();
      if (state.recordingSkill) {
        sendFrame("browser.record", { action: "stop", skill_name: state.recordingSkillName });
      } else {
        const name = recInput.value.trim() || `recorded-${Date.now()}`;
        state.recordingSkillName = name;
        sendFrame("browser.record", { action: "start", skill_name: name });
      }
    });
    body.append(recRow);
    takeoverSlot.append(panel);
  }

  // Approval Frames
  for (const ap of state.approvals) {
    const meta = ap.tainted ? "[TAINTED]" : ap.reviewVerdict ? `[${ap.reviewVerdict.toUpperCase()}]` : "[ASK]";
    const { panel, body } = makeFramedPanel(`ASK // ${ap.toolName}`, meta, ap.tainted ? "tainted" : "");

    if (ap.tainted) {
      body.append(el("div", "taint-banner", `TAINTED — ${findTaintSourceHint(ap.taskId)}`));
    }
    if (ap.reviewNote) body.append(el("p", "muted", `Review note: ${ap.reviewNote}`));
    if (ap.diffStat) body.append(el("pre", "code-well", ap.diffStat));
    if (ap.expiresAt) body.append(el("span", "muted", `expires_at: ${ap.expiresAt}`));

    const argsPre = el("pre", "code-well", ap.argsText);
    const argsEditor = el("textarea");
    argsEditor.rows = 6;
    argsEditor.value = ap.argsText;
    argsEditor.hidden = true;
    const editErr = el("p", "alert-inline");
    editErr.hidden = true;

    const editToggle = el("button", "btn btn-sm", "Edit args JSON");
    editToggle.type = "button";
    editToggle.addEventListener("click", () => {
      const editing = argsEditor.hidden;
      argsEditor.hidden = !editing;
      argsPre.hidden = editing;
      editToggle.textContent = editing ? "Preview args" : "Edit args JSON";
      editErr.hidden = true;
    });

    body.append(argsPre, argsEditor, editErr);

    const resolveEditedArgs = () => {
      if (argsEditor.hidden) return undefined;
      try {
        return JSON.parse(argsEditor.value);
      } catch {
        editErr.textContent = "Invalid JSON in edited arguments.";
        editErr.hidden = false;
        return null;
      }
    };

    const actions = el("div", "row-actions");
    const allowOnce = el("button", "btn btn-primary", "Allow once");
    allowOnce.type = "button";
    allowOnce.addEventListener("click", () => {
      const edited = resolveEditedArgs();
      if (edited === null) return;
      const payload = { approval_id: ap.id, decision: "allow_once" };
      if (edited !== undefined) payload.edited_args = edited;
      sendFrame("approval.decide", payload);
    });

    const allowAlways = el("button", "btn btn-warn", "Always allow");
    allowAlways.type = "button";
    allowAlways.addEventListener("click", () => {
      sendFrame("approval.decide", { approval_id: ap.id, decision: "always_allow" });
    });

    const reject = el("button", "btn btn-danger", "Reject");
    reject.type = "button";
    reject.addEventListener("click", () => {
      sendFrame("approval.decide", { approval_id: ap.id, decision: "reject" });
    });

    actions.append(allowOnce, allowAlways, reject, editToggle);
    body.append(actions);
    approvalsSlot.append(panel);
  }
}

function renderActivity() {
  const list = $("activity-list");
  const empty = $("activity-empty");
  list.replaceChildren();

  const q = state.activitySearch.trim().toLowerCase();
  const filtered = [...state.activities].reverse().filter((a) => {
    if (state.activityFilter === "task" && !a.kind.startsWith("task.") && !a.kind.startsWith("step.")) return false;
    if (state.activityFilter === "approval" && !a.kind.startsWith("approval.")) return false;
    if (state.activityFilter === "browser" && !a.kind.startsWith("browser.") && !a.kind.startsWith("takeover.") && !a.kind.startsWith("secret.")) return false;
    if (state.activityFilter === "alert" && a.severity === "normal") return false;
    if (q && !a.kind.toLowerCase().includes(q) && !a.full.toLowerCase().includes(q)) return false;
    return true;
  });

  $("activity-count").textContent = state.activities.length === filtered.length
    ? plural(filtered.length, "frame", "frames")
    : `${filtered.length}/${plural(state.activities.length, "frame", "frames")}`;
  empty.hidden = filtered.length > 0;

  for (const act of filtered) {
    const det = el("details", `activity-row${act.severity === "alert" ? " alert" : act.severity === "danger" ? " danger" : ""}`);
    const sum = el("summary");
    const arrow = el("span", "disclosure-arrow", "▸");
    arrow.setAttribute("aria-hidden", "true");
    const glyph = el("span", "muted", act.severity === "danger" ? "[x]" : act.severity === "alert" ? "[!]" : "[·]");
    glyph.setAttribute("aria-hidden", "true");
    sum.append(arrow, glyph, el("span", "act-kind", act.kind), el("span", "act-seq tabular", `#${act.seq}`));
    det.append(sum, el("pre", "step-payload", act.full));
    list.append(det);
  }
}

function renderApprovalMode() {
  const group = $("approval-mode-segmented");
  const hint = $("approval-mode-hint");
  if (!group) return;
  const mode = state.approvalMode || "restricted";
  for (const btn of group.querySelectorAll("[data-approval-mode]")) {
    const active = btn.dataset.approvalMode === mode;
    btn.setAttribute("aria-checked", active ? "true" : "false");
    btn.tabIndex = active ? 0 : -1;
  }
  if (hint) {
    if (mode === "turbo") {
      hint.textContent = "Turbo: auto-approves side-effect AND tainted tools (hard blocks like git.push main remain blocked).";
    } else if (mode === "safe_turbo") {
      hint.textContent = "Safe Turbo: auto-approves untainted side effects; still asks when tainted or on explicit ask rules.";
    } else {
      hint.textContent = "Restricted: manual approval required for side-effect and tainted tools.";
    }
  }
}

function b64urlToBytes(str) {
  const pad = "=".repeat((4 - (str.length % 4)) % 4);
  const b64 = (str + pad).replace(/-/g, "+").replace(/_/g, "/");
  const bin = atob(b64);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

function bytesToB64url(buf) {
  const bytes = buf instanceof Uint8Array ? buf : new Uint8Array(buf);
  let bin = "";
  for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
  return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

async function fetchPasskeys() {
  if (!state.authenticated) return;
  try {
    const res = await fetch("/api/web/passkey/list", { credentials: "same-origin" });
    if (!res.ok) return;
    const data = await res.json();
    state.passkeys = Array.isArray(data.passkeys) ? data.passkeys : [];
    renderPasskeys();
    renderStartScreen();
  } catch {
    // ignore transient offline error
  }
}

function renderPasskeys() {
  const list = $("passkey-list");
  if (!list) return;
  list.replaceChildren();
  if (!state.passkeys || state.passkeys.length === 0) {
    list.append(el("div", "empty-compact", "No passkeys registered yet. Click Add Passkey for one-tap login."));
    return;
  }
  for (const pk of state.passkeys) {
    const row = el("div", "item-row");
    const main = el("div", "item-main");
    main.append(
      el("div", "item-title", pk.label || "Passkey"),
      el("div", "item-meta", `rp: ${pk.rp_id} | uses: ${pk.sign_count ?? 0}`)
    );
    const delBtn = el("button", "btn btn-sm btn-danger", "Delete");
    delBtn.type = "button";
    delBtn.addEventListener("click", async () => {
      const res = await fetch("/api/web/passkey/delete", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ id: pk.id }),
      });
      if (res.ok) {
        showToast("Passkey removed", "ok");
        await fetchPasskeys();
      } else {
        showToast("Failed to remove passkey", "accent");
      }
    });
    row.append(main, delBtn);
    list.append(row);
  }
}

async function registerPasskey() {
  if (!window.PublicKeyCredential || !navigator.credentials) {
    showToast("Passkeys not supported on this browser/origin", "accent");
    return;
  }
  try {
    const optRes = await fetch("/api/web/passkey/register/options", {
      method: "POST",
      credentials: "same-origin",
    });
    const opts = await optRes.json();
    if (!optRes.ok) {
      setError(opts.error || "Failed to start passkey registration");
      return;
    }
    opts.challenge = b64urlToBytes(opts.challenge);
    opts.user.id = b64urlToBytes(opts.user.id);
    if (Array.isArray(opts.excludeCredentials)) {
      opts.excludeCredentials = opts.excludeCredentials.map((c) => ({ ...c, id: b64urlToBytes(c.id) }));
    }
    const cred = await navigator.credentials.create({ publicKey: opts });
    if (!cred) return;
    const verifyRes = await fetch("/api/web/passkey/register/verify", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        id: bytesToB64url(cred.rawId),
        label: `${state.deviceName || "Browser"} Passkey`,
        response: {
          clientDataJSON: bytesToB64url(cred.response.clientDataJSON),
          attestationObject: bytesToB64url(cred.response.attestationObject),
        },
      }),
    });
    const verified = await verifyRes.json();
    if (!verifyRes.ok) {
      setError(verified.error || "Passkey verification failed");
      return;
    }
    setError("");
    state.justPaired = false;
    state.passkeyBannerDismissed = true;
    showToast("Passkey added! Use Sign in with Passkey anytime.", "ok");
    await fetchPasskeys();
  } catch (err) {
    const isCancel = err && (err.name === "NotAllowedError" || err.name === "AbortError");
    setError(
      isCancel
        ? "Passkey registration prompt was cancelled or timed out. You can add one anytime from System."
        : err && err.message
          ? `Passkey registration failed: ${err.message}`
          : "Passkey registration cancelled."
    );
  }
}

async function loginWithPasskey(targetErrEl = null, fromPairScreen = false) {
  const errEl = targetErrEl || $("pair-error");
  if (!window.PublicKeyCredential || !navigator.credentials) {
    if (errEl) {
      errEl.textContent = "Passkeys are not supported on this browser or origin. Use a 120-second locus pair token instead.";
      errEl.hidden = false;
    }
    return;
  }
  if (errEl) errEl.hidden = true;
  const triggerBtn = fromPairScreen ? $("ps-passkey-login") : $("btn-passkey-login");
  if (fromPairScreen && triggerBtn) setButtonLoading(triggerBtn, true, "Waiting for key…");
  try {
    const optRes = await fetch("/api/web/passkey/login/options", {
      method: "POST",
      credentials: "same-origin",
    });
    const opts = await optRes.json().catch(() => ({}));
    if (!optRes.ok) {
      const msg = String(opts.error || "");
      if (errEl) {
        errEl.textContent = /no passkey/i.test(msg)
          ? "No passkey is registered on this daemon yet. Pair once with locus pair, then add a passkey."
          : msg || "No passkey registered yet. Pair once with locus pair first.";
        errEl.hidden = false;
      }
      return;
    }
    opts.challenge = b64urlToBytes(opts.challenge);
    if (Array.isArray(opts.allowCredentials)) {
      opts.allowCredentials = opts.allowCredentials.map((c) => ({ ...c, id: b64urlToBytes(c.id) }));
    }
    const assertion = await navigator.credentials.get({ publicKey: opts });
    if (!assertion) return;
    const verifyRes = await fetch("/api/web/passkey/login/verify", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        id: bytesToB64url(assertion.rawId),
        response: {
          clientDataJSON: bytesToB64url(assertion.response.clientDataJSON),
          authenticatorData: bytesToB64url(assertion.response.authenticatorData),
          signature: bytesToB64url(assertion.response.signature),
        },
      }),
    });
    const verified = await verifyRes.json().catch(() => ({}));
    if (!verifyRes.ok) {
      if (errEl) {
        errEl.textContent = verified.error || "Passkey sign-in failed. Try again or pair a fresh token.";
        errEl.hidden = false;
      }
      return;
    }
    state.authenticated = true;
    state.justPaired = false;
    state.deviceId = verified.device_id || "";
    state.deviceName = verified.device_name || "Web Browser";
    if (window.location.pathname !== "/") {
      history.replaceState(null, "", "/");
    }
    const dlg = $("pair-dialog");
    if (dlg && dlg.open) dlg.close();
    if (fromPairScreen) {
      state.bootDone = true;
      applyScreenVisibility();
    }
    showToast("Signed in with Passkey", "ok");
    connectWS();
    await fetchPasskeys();
    renderAll();
  } catch (err) {
    if (errEl) {
      const isCancel = err && (err.name === "NotAllowedError" || err.name === "AbortError");
      const isNet = err && (err.name === "TypeError" || /failed to fetch|network/i.test(err.message || ""));
      if (isNet) {
        errEl.textContent = `Cannot reach locusd at ${window.location.origin}. Check that locus serve --listen is running.`;
      } else if (isCancel) {
        errEl.textContent = "Passkey prompt was cancelled or timed out. Try again or pair with a 120-second locus pair token.";
      } else {
        errEl.textContent = err && err.message ? `Passkey error: ${err.message}` : "Passkey sign-in cancelled.";
      }
      errEl.hidden = false;
    }
  } finally {
    if (fromPairScreen && triggerBtn) setButtonLoading(triggerBtn, false);
  }
}

function renderDesktop() {
  const notice = $("desktop-disabled-notice");
  const panel = $("desktop-panel");
  const tag = $("desktop-status-tag");
  const meta = $("desktop-meta");
  const streamBtn = $("btn-desktop-stream");
  const takeoverBtn = $("btn-desktop-takeover");
  const img = $("desktop-img");
  const placeholder = $("desktop-placeholder");
  if (!notice || !panel || !tag) return;

  const st = state.desktopStatus || (state.health && state.health.desktopd) || null;
  const enabled = Boolean(st && st.enabled);

  notice.hidden = enabled;
  panel.hidden = !enabled;
  if (streamBtn) streamBtn.disabled = !enabled || !state.connected;
  if (takeoverBtn) takeoverBtn.disabled = !enabled || !state.connected;

  if (!enabled) {
    tag.textContent = "DISABLED";
    tag.dataset.state = "offline";
    if (meta) meta.textContent = "0 FPS";
    return;
  }

  const label = state.desktopTakeover
    ? "TAKEOVER"
    : state.desktopStreaming
      ? "STREAMING"
      : (st.state || "IDLE").toUpperCase();
  tag.textContent = label;
  tag.dataset.state = state.desktopTakeover ? "warning" : state.desktopStreaming ? "online" : "offline";

  if (meta) {
    meta.textContent = `${st.mode || "virtual"} · ${st.display || ":99"} · ${st.resolution || "1280x720"} · ${state.desktopStreaming ? "LIVE" : "0 FPS"}`;
  }
  if (streamBtn) {
    streamBtn.textContent = state.desktopStreaming ? "Stop stream" : "Start stream";
  }
  if (takeoverBtn) {
    takeoverBtn.textContent = state.desktopTakeover ? "Release takeover" : "Take over";
  }
  if (img && placeholder) {
    if (state.desktopFrame && state.desktopFrame.jpegBase64) {
      img.src = `data:image/jpeg;base64,${state.desktopFrame.jpegBase64}`;
      img.hidden = false;
      placeholder.hidden = true;
    } else {
      img.hidden = true;
      placeholder.hidden = false;
      placeholder.textContent = state.desktopStreaming
        ? "Waiting for first desktop frame…"
        : "Stream is paused (0 FPS). Click Start stream to view the live desktop.";
    }
  }
}

function stopDesktopStreamIfActive() {
  if (state.desktopStreaming && state.connected) {
    sendFrame("desktop.stream", { enabled: false });
    state.desktopStreaming = false;
    state.desktopFrame = null;
    renderDesktop();
  }
}

let activeSpeechRec = null;
let activeMediaRec = null;
let activeAudioChunks = [];

async function fetchVoiceStatus() {
  if (!state.authenticated) return;
  try {
    const res = await fetch("/api/web/voice/status", { credentials: "same-origin" });
    if (!res.ok) return;
    const data = await res.json();
    state.voiceApiConfigured = Boolean(data.api_configured);
    renderVoiceMode();
  } catch {
    // ignore
  }
}

function renderVoiceMode() {
  const group = $("voice-mode-segmented");
  const hint = $("voice-mode-hint");
  if (!group) return;
  const mode = state.voiceMode || "browser";
  for (const btn of group.querySelectorAll("[data-voice-mode]")) {
    const active = btn.dataset.voiceMode === mode;
    btn.setAttribute("aria-checked", active ? "true" : "false");
    btn.tabIndex = active ? 0 : -1;
  }
  if (hint) {
    const hasWebSpeech = Boolean(window.SpeechRecognition || window.webkitSpeechRecognition);
    if (mode === "off") {
      hint.textContent = "Off: voice dictation button is hidden.";
    } else if (mode === "api") {
      hint.textContent = state.voiceApiConfigured
        ? "Whisper API: records audio and transcribes via locusd (STT_BASE_URL). Voice never approves ASK gates."
        : "Whisper API selected — set STT_BASE_URL + STT_API_KEY in locus.env (e.g. Groq Whisper or local whisper.cpp).";
    } else {
      hint.textContent = hasWebSpeech
        ? "Browser: instant built-in speech recognition ($0, 0 MiB RAM). Voice never approves ASK gates."
        : "Browser Web Speech API unavailable here — switch to Whisper API in System.";
    }
  }
}

async function toggleVoiceDictation() {
  const chatInput = $("chat-input");
  if (!chatInput || !state.connected) return;

  // Stop if already listening/recording.
  if (state.voiceListening) {
    if (activeSpeechRec) {
      try { activeSpeechRec.stop(); } catch { /* ignore */ }
      activeSpeechRec = null;
    }
    if (activeMediaRec && activeMediaRec.state !== "inactive") {
      activeMediaRec.stop();
    }
    state.voiceListening = false;
    renderHeaderAndConn();
    return;
  }

  if (state.voiceMode === "api") {
    if (!navigator.mediaDevices || !navigator.mediaDevices.getUserMedia || !window.MediaRecorder) {
      showToast("MediaRecorder unavailable on this browser/origin", "accent");
      return;
    }
    try {
      const stream = await navigator.mediaDevices.getUserMedia({ audio: true });
      activeAudioChunks = [];
      const rec = new MediaRecorder(stream);
      activeMediaRec = rec;
      rec.ondataavailable = (ev) => {
        if (ev.data && ev.data.size > 0) activeAudioChunks.push(ev.data);
      };
      rec.onstop = async () => {
        for (const tr of stream.getTracks()) tr.stop();
        activeMediaRec = null;
        state.voiceListening = false;
        renderHeaderAndConn();
        const blob = new Blob(activeAudioChunks, { type: rec.mimeType || "audio/webm" });
        activeAudioChunks = [];
        if (blob.size === 0) return;
        showToast("Transcribing audio…");
        const fd = new FormData();
        fd.append("file", blob, "voice.webm");
        try {
          const res = await fetch("/api/web/voice/transcribe", {
            method: "POST",
            credentials: "same-origin",
            body: fd,
          });
          const data = await res.json();
          if (!res.ok) {
            setError(data.error || "Voice transcription failed");
            return;
          }
          if (data.text) {
            chatInput.value = chatInput.value ? `${chatInput.value} ${data.text}` : data.text;
            chatInput.focus();
            renderHeaderAndConn();
            showToast("Transcribed into composer", "ok");
          }
        } catch {
          setError("Voice transcription network error");
        }
      };
      rec.start();
      state.voiceListening = true;
      renderHeaderAndConn();
      showToast("Recording… click Stop when done");
    } catch (err) {
      setError(err && err.message ? `Mic permission error: ${err.message}` : "Microphone access denied");
    }
    return;
  }

  // Browser Web Speech API mode
  const SR = window.SpeechRecognition || window.webkitSpeechRecognition;
  if (!SR) {
    showToast("Browser speech unavailable — switch VOICE to Whisper API in System", "accent");
    return;
  }
  const rec = new SR();
  rec.lang = navigator.language || "en-US";
  rec.interimResults = true;
  rec.continuous = false;
  const baseText = chatInput.value.trim();
  rec.onresult = (ev) => {
    let transcript = "";
    for (let i = 0; i < ev.results.length; i++) {
      transcript += ev.results[i][0].transcript;
    }
    chatInput.value = baseText ? `${baseText} ${transcript.trim()}` : transcript.trim();
    renderHeaderAndConn();
  };
  rec.onerror = (ev) => {
    state.voiceListening = false;
    activeSpeechRec = null;
    renderHeaderAndConn();
    if (ev.error && ev.error !== "aborted") {
      showToast(`Voice error: ${ev.error}`, "accent");
    }
  };
  rec.onend = () => {
    state.voiceListening = false;
    activeSpeechRec = null;
    renderHeaderAndConn();
    chatInput.focus();
  };
  activeSpeechRec = rec;
  state.voiceListening = true;
  renderHeaderAndConn();
  rec.start();
  showToast("Listening… speak your task");
}

function renderThreadSelect() {
  const sel = $("thread-select");
  if (!sel) return;
  const ids = new Map();
  ids.set("default", { thread_id: "default", message_count: 0, preview: "" });
  for (const th of state.threads || []) {
    if (th && th.thread_id) ids.set(th.thread_id, th);
  }
  if (state.threadId && !ids.has(state.threadId)) {
    ids.set(state.threadId, { thread_id: state.threadId, message_count: 0, preview: "new session" });
  }
  sel.replaceChildren();
  for (const th of ids.values()) {
    const label = th.preview
      ? `${th.thread_id} (${th.message_count}) — ${th.preview.slice(0, 28)}`
      : (th.message_count ? `${th.thread_id} (${th.message_count})` : th.thread_id);
    const opt = el("option", "", label);
    opt.value = th.thread_id;
    opt.selected = th.thread_id === state.threadId;
    sel.append(opt);
  }
}

function renderLLMConfig() {
  const meta = $("llm-active-meta");
  const baseInput = $("llm-base-url");
  const modelInput = $("llm-model-input");
  const cfg = state.llmConfig;
  if (!cfg) return;
  if (meta) meta.textContent = `${cfg.mode || "openai"} · ${cfg.model || "--"}`;
  if (baseInput && document.activeElement !== baseInput && cfg.base_url) baseInput.value = cfg.base_url;
  if (modelInput && document.activeElement !== modelInput && cfg.model) modelInput.value = cfg.model;
}

function renderSystemPanels() {
  renderApprovalMode();
  renderVoiceMode();
  renderPasskeys();
  renderLLMConfig();
  $("session-meta").textContent = state.authenticated
    ? `${state.deviceName || "Web Browser"} // ${state.deviceId}`
    : "Not paired";

  // Routines
  const rtList = $("routine-list");
  rtList.replaceChildren();
  if (state.routines.length === 0) {
    rtList.append(el("div", "empty-compact", "No routines reported by routine.list."));
  } else {
    for (const rt of state.routines) {
      const degraded = state.degradedRoutines.has(rt.id) || (rt.consecutive_zero_inputs ?? 0) >= 3;
      const row = el("div", "item-row");
      const main = el("div", "item-main");
      const title = el("div", "item-title");
      title.append(el("span", "", rt.schedule_expr || rt.id));
      if (degraded) {
        const tag = el("span", "term-tag", "[DEGRADED]");
        tag.dataset.state = "warning";
        title.append(tag);
      } else if (!rt.enabled) {
        title.append(el("span", "term-tag", "[DISABLED]"));
      }
      main.append(title, el("div", "item-meta", `${rt.trigger_type || "cron"} | zero inputs: ${rt.consecutive_zero_inputs ?? 0} | id: ${rt.id}`));
      const runBtn = el("button", "btn btn-sm", "Run now");
      runBtn.type = "button";
      runBtn.addEventListener("click", () => sendFrame("routine.run", { routine_id: rt.id }));
      row.append(main, runBtn);
      rtList.append(row);
    }
  }

  // MCP Gateways
  const mcpList = $("mcp-list");
  mcpList.replaceChildren();
  if (state.mcpServers.length === 0) {
    mcpList.append(el("div", "empty-compact", "No MCP gateways configured. Run locus auth openconnector on your host."));
  } else {
    for (const srv of state.mcpServers) {
      const row = el("div", "item-row");
      const main = el("div", "item-main");
      main.append(
        el("div", "item-title", srv.name || "mcp"),
        el("div", "item-meta", `${srv.endpoint || srv.transport || "stdio"} | ${plural(srv.tool_count ?? 0, "tool", "tools")}`)
      );
      const tag = el("span", "term-tag", srv.connected ? "[ONLINE]" : "[OFFLINE]");
      tag.dataset.state = srv.connected ? "online" : "offline";
      row.append(main, tag);
      mcpList.append(row);
    }
  }

  // Memories
  const memList = $("memory-list");
  memList.replaceChildren();
  if (state.memories.length === 0) {
    memList.append(el("div", "empty-compact", "No persistent memories stored."));
  } else {
    for (const m of state.memories) {
      const row = el("div", "item-row");
      const main = el("div", "item-main");
      const title = el("div", "item-title");
      title.append(el("span", "term-tag", `[${m.category || "fact"}]`), el("span", "", m.key || ""));
      main.append(title, el("div", "item-meta", m.value || ""));
      const delBtn = el("button", "btn btn-sm btn-danger", "Delete");
      delBtn.type = "button";
      delBtn.addEventListener("click", () => sendFrame("memory.delete", { id: m.id }));
      row.append(main, delBtn);
      memList.append(row);
    }
  }

  // Skills
  const skList = $("skill-list");
  skList.replaceChildren();
  if (state.skills.length === 0) {
    skList.append(el("div", "empty-compact", "No recorded skills yet. Use Teach-a-Task during browser takeover."));
  } else {
    for (const sk of state.skills) {
      const det = el("details", "step-card");
      const sum = el("summary");
      const arrow = el("span", "disclosure-arrow", "▸");
      arrow.setAttribute("aria-hidden", "true");
      const g = el("span", "muted", "[*]");
      g.setAttribute("aria-hidden", "true");
      sum.append(arrow, g, el("span", "", sk.name || sk.id), el("span", "muted", `[${sk.source || "local"}]`));
      det.append(sum, el("pre", "step-payload", sk.markdown_spec || sk.steps_json || "No markdown spec."));
      skList.append(det);
    }
  }

  // Devices
  const devList = $("device-list");
  devList.replaceChildren();
  if (state.devices.length === 0) {
    devList.append(el("div", "empty-compact", "No paired devices returned."));
  } else {
    for (const d of state.devices) {
      const row = el("div", "item-row");
      const main = el("div", "item-main");
      const revoked = Boolean(d.revoked_at);
      const isSelf = d.device_id === state.deviceId;
      const title = el("div", "item-title");
      title.append(el("span", "", d.name || d.device_id));
      if (isSelf) {
        const tag = el("span", "term-tag", "[THIS BROWSER]");
        tag.dataset.state = "online";
        title.append(tag);
      }
      if (revoked) {
        title.append(el("span", "term-tag", "[REVOKED]"));
      }
      main.append(title, el("div", "item-meta", d.device_id));
      row.append(main);
      if (!revoked) {
        const revBtn = el("button", "btn btn-sm btn-danger", "Revoke");
        revBtn.type = "button";
        revBtn.addEventListener("click", () => {
          state.pendingRevokeDevice = d;
          $("revoke-dialog-copy").textContent = `Revoke "${d.name || d.device_id}" (${d.device_id})? Its live session will terminate immediately.`;
          $("revoke-dialog").showModal();
        });
        row.append(revBtn);
      }
      devList.append(row);
    }
  }
}

// ---------------------------------------------------------------------------
// Navigation, Theme & Command Palette (Ctrl/Cmd+K)
// ---------------------------------------------------------------------------
function selectTab(tabName, moveFocus = false) {
  if (state.activeTab === "desktop" && tabName !== "desktop") {
    stopDesktopStreamIfActive();
  }
  state.activeTab = tabName;
  const titles = {
    threads: "THREADS",
    queue: "ACTION QUEUE",
    activity: "ACTIVITY STREAM",
    system: "SYSTEM",
    desktop: "DESKTOP",
  };
  const docTitles = {
    threads: "Locus — Threads",
    queue: "Locus — Action Queue",
    activity: "Locus — Activity Stream",
    system: "Locus — System",
    desktop: "Locus — Desktop",
  };
  $("view-title").textContent = titles[tabName] || "LOCUS";
  document.title = docTitles[tabName] || "Locus — Control Room";

  for (const btn of document.querySelectorAll(".nav-item")) {
    const active = btn.dataset.tab === tabName;
    btn.setAttribute("aria-selected", String(active));
    btn.tabIndex = active ? 0 : -1;
    if (active && moveFocus) btn.focus();
  }
  for (const sec of document.querySelectorAll(".view")) {
    sec.hidden = sec.dataset.view !== tabName;
  }
  const hasTasks = state.tasks.size > 0;
  $("btn-toggle-inspector").hidden = tabName !== "threads" || !hasTasks;
  if (tabName === "desktop" && state.connected) {
    sendFrame("desktop.status", {});
  }
}

function getCommands() {
  const cmds = [
    { label: "Go to Threads", hint: "1", action: () => selectTab("threads") },
    { label: "Go to Action Queue", hint: "2", action: () => selectTab("queue") },
    { label: "Go to Activity Stream", hint: "3", action: () => selectTab("activity") },
    { label: "Go to System & Topology", hint: "4", action: () => selectTab("system") },
    { label: "Go to Desktop GUI", hint: "5", action: () => selectTab("desktop") },
    { label: "Sync catch-up now", hint: "WS", action: () => state.connected ? requestFullSync() : connectWS() },
    { label: "Refresh MCP gateways", hint: "MCP", action: () => sendFrame("mcp.refresh", {}) },
    { label: "Refresh health probes", hint: "HTTP", action: () => probeHealth() },
    { label: "Inspect sandbox status", hint: "SEC", action: () => $("sandbox-popover").togglePopover?.() },
    { label: "Toggle dark / light theme", hint: "THEME", action: () => toggleTheme() },
    { label: "Pair new token", hint: "AUTH", action: () => openPairDialog() },
    { label: "Replay boot sequence", hint: "BOOT", action: () => showBootAndProbe(true) },
    { label: "Sign out of browser session", hint: "AUTH", action: () => performLogout() },
  ];
  if (state.tasks.size > 0) {
    cmds.splice(7, 0, { label: "Toggle live task rail", hint: "UI", action: () => toggleInspector() });
  }
  if (externalCommands.length > 0) {
    cmds.unshift(...externalCommands);
  }
  return cmds;
}

function openPalette() {
  if (!state.authenticated) return;
  $("cmd-input").value = "";
  state.cmdSelectedIndex = 0;
  renderPaletteItems();
  $("cmd-dialog").showModal();
  $("cmd-input").focus();
}

function renderPaletteItems() {
  const list = $("cmd-list");
  const inp = $("cmd-input");
  const q = inp.value.trim().toLowerCase();
  cmdItemsFiltered = getCommands().filter((c) => c.label.toLowerCase().includes(q) || c.hint.toLowerCase().includes(q));
  if (state.cmdSelectedIndex >= cmdItemsFiltered.length) state.cmdSelectedIndex = 0;
  list.replaceChildren();
  let activeId = "";
  cmdItemsFiltered.forEach((cmd, idx) => {
    const btn = el("button", "cmd-item");
    btn.type = "button";
    btn.id = `cmd-opt-${idx}`;
    btn.setAttribute("role", "option");
    const isSel = idx === state.cmdSelectedIndex;
    btn.setAttribute("aria-selected", String(isSel));
    if (isSel) activeId = btn.id;
    btn.append(el("span", "", cmd.label), el("kbd", "", cmd.hint));
    btn.addEventListener("pointerenter", () => {
      if (!window.matchMedia("(hover: hover) and (pointer: fine)").matches) return;
      if (state.cmdSelectedIndex !== idx) {
        state.cmdSelectedIndex = idx;
        for (let i = 0; i < list.children.length; i++) {
          list.children[i].setAttribute("aria-selected", String(i === idx));
        }
        inp.setAttribute("aria-activedescendant", btn.id);
      }
    });
    btn.addEventListener("click", () => {
      $("cmd-dialog").close();
      cmd.action();
    });
    list.append(btn);
  });
  inp.setAttribute("aria-activedescendant", activeId);
  if (activeId) {
    const activeNode = $(activeId);
    activeNode?.scrollIntoView?.({ block: "nearest" });
  }
}

function syncThemeUI() {
  const api = window.LocusTheme;
  if (!api) return;
  const stored = api.getStored();
  const resolved = api.getResolvedScheme();
  const isDark = resolved === "dark";

  for (const id of ["btn-theme-toggle", "btn-pair-theme", "btn-landing-theme"]) {
    const btn = $(id);
    if (btn) {
      btn.setAttribute("aria-checked", String(isDark));
      const lbl = btn.querySelector(".theme-label-text");
      if (lbl) lbl.textContent = id === "btn-landing-theme" ? (isDark ? "DARK" : "LIGHT") : (isDark ? "THEME: DARK" : "THEME: LIGHT");
    }
  }
  if (landingScene) landingScene.syncTheme();
  if (signInAscii) signInAscii.syncTheme();
  const mobBtn = $("btn-mobile-theme");
  if (mobBtn) {
    mobBtn.setAttribute("aria-checked", String(isDark));
    const lbl = mobBtn.querySelector(".theme-label-short");
    if (lbl) lbl.textContent = isDark ? "DARK" : "LIGHT";
  }

  const seg = $("theme-segmented");
  if (seg) {
    const activeChoice = stored || "dark";
    for (const btn of seg.querySelectorAll(".seg-btn")) {
      const checked = btn.dataset.themeChoice === activeChoice;
      btn.setAttribute("aria-checked", String(checked));
      btn.tabIndex = checked ? 0 : -1;
    }
  }
}

function toggleTheme() {
  if (!window.LocusTheme) return;
  window.LocusTheme.toggle();
  syncThemeUI();
}

function setThemeChoice(choice) {
  if (!window.LocusTheme) return;
  window.LocusTheme.setStored(choice);
  syncThemeUI();
}

function toggleInspector() {
  if (state.tasks.size === 0) return;
  state.inspectorOpen = !state.inspectorOpen;
  $("threads-layout").classList.toggle("inspector-closed", !state.inspectorOpen);
  $("task-rail").hidden = !state.inspectorOpen;
  $("btn-toggle-inspector").setAttribute("aria-expanded", String(state.inspectorOpen));
}

function openPairDialog() {
  $("pair-error").hidden = true;
  $("pair-token-input").value = "";
  $("pair-dialog").showModal();
}

function setButtonLoading(btn, loading, loadingLabel) {
  if (!btn) return;
  const labelEl = btn.querySelector(".btn-label");
  const spinEl = btn.querySelector(".ascii-spin");
  if (loading) {
    if (labelEl && btn.dataset.origLabel === undefined) {
      btn.dataset.origLabel = labelEl.textContent;
    }
    if (labelEl && loadingLabel) labelEl.textContent = loadingLabel;
    if (spinEl) {
      spinEl.textContent = currentSpinnerGlyph();
      spinEl.hidden = false;
    }
    btn.setAttribute("aria-busy", "true");
    btn.disabled = true;
  } else {
    btn.removeAttribute("aria-busy");
    if (spinEl) spinEl.hidden = true;
    if (labelEl && btn.dataset.origLabel !== undefined) {
      labelEl.textContent = btn.dataset.origLabel;
      delete btn.dataset.origLabel;
    }
    btn.disabled = false;
  }
}

async function submitPairing(token, deviceName, errorEl) {
  errorEl.hidden = true;
  if (!token) {
    errorEl.textContent = "Paste a pair_token or the JSON output printed by locus pair.";
    errorEl.hidden = false;
    return false;
  }
  try {
    await transport.pair(token, deviceName || "Web Browser");
    return true;
  } catch (err) {
    const raw = String((err && err.message) || "Pairing failed");
    const isNet = err && (err.name === "TypeError" || /failed to fetch|network/i.test(raw));
    if (isNet) {
      errorEl.textContent = `Cannot reach locusd at ${window.location.origin}. Check that locus serve --listen is running, then click Re-check daemon.`;
    } else if (/invalid or expired|401/i.test(raw)) {
      errorEl.textContent = "Token expired, invalid, or already used. pair_token is single-use and valid for 120 seconds — run locus pair again on your host.";
    } else {
      errorEl.textContent = raw;
    }
    errorEl.hidden = false;
    return false;
  }
}

function resetLocalState() {
  state.messages = [];
  state.tasks.clear();
  state.taskSteps.clear();
  state.approvals = [];
  state.takeover = null;
  state.secretForm = null;
  state.activities = [];
  state.memories = [];
  state.routines = [];
  state.degradedRoutines.clear();
  state.mcpServers = [];
  state.skills = [];
  state.devices = [];
  state.health = null;
  state.readyStatus = "unknown";
  state.heapHistory = [];
  state.lastSeenSeq = 0;
  state.showOverviewOverride = false;
}

async function performLogout() {
  try {
    await transport.logout();
  } catch {
    /* still clear local UI state */
  }
  disconnectWS();
  state.authenticated = false;
  state.justPaired = false;
  state.passkeyBannerDismissed = false;
  state.publicRoute = "landing";
  state.deviceId = "";
  state.deviceName = "";
  resetLocalState();
  if (transport.mode !== "noise" && window.location.pathname !== "/") {
    history.pushState({ publicRoute: "landing" }, "", "/");
  }
  applyScreenVisibility();
  renderAll();
  void probeHealth();
  showToast("Signed out — session cookie cleared", "ok");
}

// ---------------------------------------------------------------------------
// Bindings & Startup
// ---------------------------------------------------------------------------
function bindEvents() {
  installDialogClosedByFallback();

  $("btn-skip-boot").addEventListener("click", dismissBoot);
  $("boot-screen").addEventListener("click", dismissBoot);

  // Landing & Sign-In navigation buttons
  for (const id of ["btn-landing-signin", "btn-hero-signin", "btn-cta-signin", "btn-install-signin", "btn-footer-signin"]) {
    const btn = $(id);
    if (btn) btn.addEventListener("click", () => navigatePublic("signin"));
  }

  // Hero interactive 5-tab playground (real Locus runtime invariants)
  const PLAYGROUND_SAMPLES = {
    sandbox: {
      cmd: "bwrap --unshare-all --ro-bind / / --tmpfs /tmp",
      out: "env:      stripped (0 host secrets inherited)\nnetwork:  disabled unless explicitly approved\ntimeout:  isolated subprocess under locusd",
    },
    taint: {
      cmd: "locus.policy.evaluate({ tool: \"git.push\", tainted: true })",
      out: "source:   browser.navigate (untrusted: true)\nstate:    tasks.tainted = 1 (enforced in Go)\ndecision: ASK — external side effect paused",
    },
    browser: {
      cmd: "browserd --stdio --single-slot",
      out: "engine:   Camoucat + Playwright (NDJSON stdio)\nstream:   0 FPS when dashboard viewer is idle\noutput:   untrusted: true tagged on DOM responses",
    },
    mcp: {
      cmd: "tools.search({ query: \"openconnector github pr\" })",
      out: "mode:     lazy BM25 discovery (LOCUS_MCP_LAZY)\nrepair:   schema-guided JSON-string arg decoding\npolicy:   write MCP tools require ASK while tainted",
    },
    vault: {
      cmd: "./bin/locus vault status",
      out: "store:    vault.enc (read by locusd only)\nredactor: O(n+m) in-memory secret scrubbing\nforms:    secret.submit bypasses LLM transcripts",
    },
  };
  const triggerSwapAnim = (node) => {
    if (!node || reducedMotionMql.matches) return;
    node.classList.remove("lp-swap-anim");
    void node.offsetWidth;
    node.classList.add("lp-swap-anim");
  };

  const activateTabGroup = (tabs, nextTab) => {
    for (const t of tabs) {
      const active = t === nextTab;
      t.setAttribute("aria-selected", String(active));
      t.tabIndex = active ? 0 : -1;
    }
  };

  const wireRovingTabKeys = (tabs, horizontal) => {
    tabs.forEach((tab, idx) => {
      tab.tabIndex = tab.getAttribute("aria-selected") === "true" ? 0 : -1;
      tab.addEventListener("keydown", (e) => {
        const prevKey = horizontal ? "ArrowLeft" : "ArrowUp";
        const nextKey = horizontal ? "ArrowRight" : "ArrowDown";
        let nextIdx = -1;
        if (e.key === nextKey) nextIdx = (idx + 1) % tabs.length;
        else if (e.key === prevKey) nextIdx = (idx - 1 + tabs.length) % tabs.length;
        else if (e.key === "Home") nextIdx = 0;
        else if (e.key === "End") nextIdx = tabs.length - 1;
        if (nextIdx >= 0) {
          e.preventDefault();
          tabs[nextIdx].focus();
          tabs[nextIdx].click();
        }
      });
    });
  };

  const pgTabs = Array.from(document.querySelectorAll("#lp-pg-tabs .lp-pg-tab"));
  const pgCmd = $("lp-pg-cmd");
  const pgOut = $("lp-pg-out");
  for (const tab of pgTabs) {
    tab.addEventListener("click", () => {
      const sample = PLAYGROUND_SAMPLES[tab.dataset.pgTab];
      if (!sample) return;
      activateTabGroup(pgTabs, tab);
      if (pgCmd) pgCmd.textContent = sample.cmd;
      if (pgOut) {
        pgOut.textContent = sample.out;
        triggerSwapAnim(pgOut);
      }
    });
  }
  wireRovingTabKeys(pgTabs, true);
  const pgCopy = $("lp-pg-copy");
  if (pgCopy) {
    pgCopy.addEventListener("click", async () => {
      const text = (pgCmd?.textContent || "").trim();
      if (!text) return;
      try {
        await navigator.clipboard.writeText(text);
        pgCopy.textContent = "✓";
        showToast("Copied command to clipboard", "ok");
        setTimeout(() => { pgCopy.textContent = "⧉"; }, 1400);
      } catch {
        showToast("Select and copy the command manually", "accent");
      }
    });
  }

  // CLI Command Explorer (5 real commands from README/AGENTS)
  const CMD_SAMPLES = {
    serve: {
      label: "Build & serve",
      code: "cd daemon\ngo test ./...\ngo build -o ../bin/locus ./cmd/locus\n./bin/locus serve --listen 127.0.0.1:8787\n\n# locusd web & ws listening addr=127.0.0.1:8787\n# socket mode=0600  db=SQLite WAL  vault=vault.enc",
    },
    pair: {
      label: "Pair browser",
      code: "./bin/locus pair\n\n# Single-use pairing token (valid 120s)\n# Exchange at /signin for an HttpOnly; SameSite=Strict cookie\n# Passkeys (WebAuthn) can be enrolled after pairing",
    },
    doctor: {
      label: "Doctor check",
      code: "./bin/locus doctor\n\n# Checks: SQLite WAL integrity, vault.enc readable,\n#         bwrap sandbox availability, browserd worker",
    },
    tui: {
      label: "Run TUI",
      code: "./bin/locus tui\n\n# Connects over local Unix domain socket (mode 0600)\n# Disconnecting the TUI never cancels running tasks",
    },
    vault: {
      label: "Vault & devices",
      code: "./bin/locus vault --help\n./bin/locus devices list\n./bin/locus auth status\n\n# Only locusd reads secrets; child processes run stripped",
    },
  };
  const cmdTabs = Array.from(document.querySelectorAll("#lp-cmd-tabs .lp-exp-tab"));
  const codeLabel = $("lp-code-label");
  const codePre = $("lp-code-pre");
  for (const tab of cmdTabs) {
    tab.addEventListener("click", () => {
      const sample = CMD_SAMPLES[tab.dataset.cmdTab];
      if (!sample) return;
      activateTabGroup(cmdTabs, tab);
      if (codeLabel) codeLabel.textContent = sample.label;
      if (codePre) {
        const codeEl = document.createElement("code");
        codeEl.textContent = sample.code;
        codePre.replaceChildren(codeEl);
        triggerSwapAnim(codePre);
      }
    });
  }
  wireRovingTabKeys(cmdTabs, false);

  // WCAG 2.2.2 pause/resume toggle for ambient dot-matrix & ASCII motion
  const lpMotionBtn = $("btn-lp-motion-toggle");
  if (lpMotionBtn) {
    lpMotionBtn.addEventListener("click", () => {
      if (!landingScene || typeof landingScene.setPaused !== "function") return;
      const next = !landingScene.isPaused();
      landingScene.setPaused(next);
      lpMotionBtn.setAttribute("aria-pressed", String(next));
      lpMotionBtn.textContent = next ? "Resume motion" : "Pause motion";
    });
  }
  const codeCopy = $("lp-code-copy");
  if (codeCopy) {
    codeCopy.addEventListener("click", async () => {
      const text = (codePre?.textContent || "").trim();
      if (!text) return;
      try {
        await navigator.clipboard.writeText(text);
        codeCopy.textContent = "Copied";
        showToast("Copied command to clipboard", "ok");
        setTimeout(() => { codeCopy.textContent = "Copy"; }, 1400);
      } catch {
        showToast("Select and copy the command manually", "accent");
      }
    });
  }

  // Interactive Step 4 illustration buttons (Approve / Reject / Reset)
  const storyApprove = $("btn-story-approve");
  const storyReject = $("btn-story-reject");
  const storyReset = $("btn-story-reset");
  const storyOutcome = $("story-decision-outcome");
  const storyIndex = $("story-decision-index");
  const setStoryDecision = (choice) => {
    if (landingScene && typeof landingScene.setDecision === "function") {
      landingScene.setDecision(choice);
    }
    if (!storyOutcome || !storyReset || !storyIndex) return;
    if (choice === "approved") {
      storyIndex.textContent = "04 · approved once";
      storyIndex.classList.remove("vault-step-red");
      storyOutcome.textContent = "One narrow channel opens. The action runs once, keyed by SHA-256 so it cannot execute twice.";
      storyOutcome.dataset.tone = "bone";
      storyOutcome.hidden = false;
      storyReset.hidden = false;
    } else if (choice === "rejected") {
      storyIndex.textContent = "04 · rejected";
      storyIndex.classList.add("vault-step-red");
      storyOutcome.textContent = "The tainted capsule is ejected. Locus saves a correction memory for future runs.";
      storyOutcome.dataset.tone = "orange";
      storyOutcome.hidden = false;
      storyReset.hidden = false;
    } else {
      storyIndex.textContent = "04";
      storyIndex.classList.remove("vault-step-red");
      storyOutcome.hidden = true;
      storyOutcome.textContent = "";
      storyReset.hidden = true;
    }
  };
  if (storyApprove) storyApprove.addEventListener("click", () => setStoryDecision("approved"));
  if (storyReject) storyReject.addEventListener("click", () => setStoryDecision("rejected"));
  if (storyReset) storyReset.addEventListener("click", () => setStoryDecision("pending"));

  // Right-edge diamond chapter stepper clicks
  for (const dot of document.querySelectorAll("#vault-stepper .vault-stepper-dot")) {
    dot.addEventListener("click", () => {
      const target = $(dot.dataset.target);
      if (target) target.scrollIntoView({ behavior: reducedMotionMql.matches ? "auto" : "smooth", block: "center" });
    });
  }

  // Bottom-right pause/resume toggle for 3D scene motion
  const pauseBtn = $("btn-scene-pause");
  const pauseGlyph = $("vault-pause-glyph");
  if (pauseBtn) {
    pauseBtn.addEventListener("click", () => {
      if (!landingScene || typeof landingScene.setPaused !== "function") return;
      const next = !landingScene.isPaused();
      landingScene.setPaused(next);
      pauseBtn.setAttribute("aria-pressed", String(next));
      pauseBtn.setAttribute("aria-label", next ? "Resume 3D motion" : "Pause 3D motion");
      if (pauseGlyph) pauseGlyph.textContent = next ? "▸" : "II";
    });
  }
  const backBtn = $("btn-pair-back");
  if (backBtn) backBtn.addEventListener("click", () => navigatePublic("landing"));

  window.addEventListener("popstate", () => {
    if (state.authenticated || transport.mode === "noise") return;
    state.publicRoute = initialPublicRoute();
    applyScreenVisibility();
  });

  // Landing 3D Containment Lattice interactive stage buttons
  for (const btn of document.querySelectorAll("#scene-stage-controls .stage-btn")) {
    btn.addEventListener("click", () => {
      if (btn.dataset.stage) setLandingStage(btn.dataset.stage, true);
    });
  }

  // Copy buttons for Quick Start & locus pair commands
  for (const btn of document.querySelectorAll("[data-copy-target]")) {
    btn.addEventListener("click", async () => {
      const target = $(btn.dataset.copyTarget);
      if (!target) return;
      const text = (target.textContent || "").trim();
      if (!text) return;
      let copied = false;
      try {
        if (navigator.clipboard && navigator.clipboard.writeText) {
          await navigator.clipboard.writeText(text);
          copied = true;
        }
      } catch {
        copied = false;
      }
      if (!copied) {
        const ta = document.createElement("textarea");
        ta.value = text;
        ta.setAttribute("readonly", "");
        ta.className = "sr-only";
        document.body.append(ta);
        ta.select();
        try {
          copied = document.execCommand("copy");
        } catch {
          copied = false;
        }
        ta.remove();
      }
      if (copied) {
        const orig = btn.textContent;
        btn.textContent = "Copied";
        btn.dataset.copied = "true";
        showToast("Copied command to clipboard", "ok");
        setTimeout(() => {
          btn.textContent = orig;
          delete btn.dataset.copied;
        }, 1600);
      } else {
        showToast("Select and copy the command manually", "accent");
      }
    });
  }

  // Pair screen form
  $("pair-screen-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    const submitBtn = $("ps-submit");
    if (submitBtn.getAttribute("aria-busy") === "true") return;
    setButtonLoading(submitBtn, true, "Authenticating…");
    try {
      const ok = await submitPairing(
        $("ps-token-input").value.trim(),
        $("ps-device-name").value.trim(),
        $("ps-error")
      );
      if (ok) {
        $("ps-token-input").value = "";
        state.justPaired = true;
        state.passkeyBannerDismissed = false;
        if (window.location.pathname !== "/") {
          history.replaceState(null, "", "/");
        }
        await checkSession();
        state.bootDone = true;
        applyScreenVisibility();
        await fetchPasskeys();
      }
    } finally {
      setButtonLoading(submitBtn, false);
    }
  });
  $("ps-check-health").addEventListener("click", probeHealth);

  // Re-pair modal form
  $("pair-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    const submitBtn = $("btn-submit-pair");
    if (submitBtn.getAttribute("aria-busy") === "true") return;
    setButtonLoading(submitBtn, true, "Authenticating…");
    try {
      const ok = await submitPairing(
        $("pair-token-input").value.trim(),
        $("pair-device-name").value.trim(),
        $("pair-error")
      );
      if (ok) {
        $("pair-token-input").value = "";
        $("pair-dialog").close();
        await checkSession();
      }
    } finally {
      setButtonLoading(submitBtn, false);
    }
  });
  $("btn-cancel-pair").addEventListener("click", () => $("pair-dialog").close());
  $("btn-repair").addEventListener("click", openPairDialog);

  // Revoke confirm dialog
  $("btn-cancel-revoke").addEventListener("click", () => {
    state.pendingRevokeDevice = null;
    $("revoke-dialog").close();
  });
  $("btn-confirm-revoke").addEventListener("click", () => {
    if (state.pendingRevokeDevice) {
      sendFrame("device.revoke", { device_id: state.pendingRevokeDevice.device_id });
      state.pendingRevokeDevice = null;
    }
    $("revoke-dialog").close();
  });

  // Nav tabs (click + WAI-ARIA APG roving arrow keys)
  const navTabs = Array.from(document.querySelectorAll(".nav-item"));
  for (const btn of navTabs) {
    btn.addEventListener("click", () => selectTab(btn.dataset.tab));
    btn.addEventListener("keydown", (e) => {
      const idx = navTabs.indexOf(btn);
      let next = -1;
      if (e.key === "ArrowDown" || e.key === "ArrowRight") next = (idx + 1) % navTabs.length;
      else if (e.key === "ArrowUp" || e.key === "ArrowLeft") next = (idx - 1 + navTabs.length) % navTabs.length;
      else if (e.key === "Home") next = 0;
      else if (e.key === "End") next = navTabs.length - 1;
      if (next >= 0) {
        e.preventDefault();
        selectTab(navTabs[next].dataset.tab, true);
      }
    });
  }

  // Start screen shortcuts & overview toggle
  $("btn-start-open-queue").addEventListener("click", () => selectTab("queue"));
  const ovBtn = $("btn-toggle-overview");
  if (ovBtn) {
    ovBtn.addEventListener("click", () => {
      state.showOverviewOverride = !state.showOverviewOverride;
      renderThreads();
    });
  }
  for (const btn of document.querySelectorAll("#example-prompts .prompt-item")) {
    btn.addEventListener("click", () => {
      const input = $("chat-input");
      input.value = btn.dataset.prompt || "";
      $("chat-send").disabled = !state.connected || !input.value.trim();
      input.focus();
      showToast("Prompt loaded — press Enter to dispatch");
    });
  }

  // Sandbox popover: anchor-positioning fallback + hover explanation on fine pointers
  const sbBtn = $("tel-sandbox");
  const sbPop = $("sandbox-popover");
  if (sbBtn && sbPop) {
    sbPop.addEventListener("beforetoggle", (ev) => {
      if (ev.newState !== "open") return;
      if (window.CSS?.supports?.("position-area: block-end")) return;
      const r = sbBtn.getBoundingClientRect();
      const popWidth = Math.min(440, window.innerWidth - 24);
      const left = Math.min(Math.max(12, r.left), Math.max(12, window.innerWidth - popWidth - 12));
      sbPop.style.top = `${Math.round(r.bottom + 6)}px`;
      sbPop.style.left = `${Math.round(left)}px`;
    });

    if (window.matchMedia("(hover: hover) and (pointer: fine)").matches) {
      let hoverTimer = null;
      const showPop = () => {
        clearTimeout(hoverTimer);
        try { if (!sbPop.matches(":popover-open")) sbPop.showPopover(); } catch { /* ignore */ }
      };
      const hidePop = () => {
        hoverTimer = setTimeout(() => {
          try { if (sbPop.matches(":popover-open")) sbPop.hidePopover(); } catch { /* ignore */ }
        }, 180);
      };
      sbBtn.addEventListener("mouseenter", showPop);
      sbBtn.addEventListener("mouseleave", hidePop);
      sbPop.addEventListener("mouseenter", () => clearTimeout(hoverTimer));
      sbPop.addEventListener("mouseleave", hidePop);
    }
  }

  // Theme switches & 3-state segmented control (with WAI-ARIA radiogroup arrow nav)
  for (const id of ["btn-theme-toggle", "btn-mobile-theme", "btn-pair-theme", "btn-landing-theme"]) {
    const btn = $(id);
    if (btn) btn.addEventListener("click", toggleTheme);
  }
  const themeSeg = $("theme-segmented");
  if (themeSeg) {
    const radios = Array.from(themeSeg.querySelectorAll(".seg-btn"));
    for (const btn of radios) {
      btn.addEventListener("click", () => setThemeChoice(btn.dataset.themeChoice));
      btn.addEventListener("keydown", (e) => {
        const idx = radios.indexOf(btn);
        let next = -1;
        if (e.key === "ArrowRight" || e.key === "ArrowDown") next = (idx + 1) % radios.length;
        else if (e.key === "ArrowLeft" || e.key === "ArrowUp") next = (idx - 1 + radios.length) % radios.length;
        if (next >= 0) {
          e.preventDefault();
          setThemeChoice(radios[next].dataset.themeChoice);
          radios[next].focus();
        }
      });
    }
  }
  if (window.LocusTheme) {
    window.LocusTheme.mql.addEventListener("change", () => {
      window.LocusTheme.applyMeta(window.LocusTheme.getStored());
      syncThemeUI();
    });
  }
  window.addEventListener("storage", (e) => {
    if (window.LocusTheme && e.key === window.LocusTheme.STORAGE_KEY) {
      window.LocusTheme.applyMeta(window.LocusTheme.getStored());
      syncThemeUI();
    }
  });
  syncThemeUI();

  // Topbar actions (single Ctrl+K trigger)
  $("btn-sync").addEventListener("click", () => {
    if (state.connected) {
      requestFullSync();
      showToast(`Synced with locusd (SEQ #${state.lastSeenSeq})`, "ok");
    } else {
      connectWS();
      showToast("Reconnecting WebSocket stream…");
    }
  });
  $("btn-toggle-inspector").addEventListener("click", toggleInspector);
  $("btn-open-palette").addEventListener("click", openPalette);
  $("btn-refresh-system").addEventListener("click", async () => {
    await probeHealth();
    if (state.connected) requestFullSync();
    showToast("Health & topology probes refreshed", "ok");
  });
  $("btn-mcp-refresh").addEventListener("click", () => {
    sendFrame("mcp.refresh", {});
    showToast("Requested MCP gateway refresh");
  });
  const modeGroup = $("approval-mode-segmented");
  if (modeGroup) {
    modeGroup.addEventListener("click", (e) => {
      const btn = e.target.closest("[data-approval-mode]");
      if (!btn) return;
      const mode = btn.dataset.approvalMode;
      sendFrame("policy.mode.set", { mode });
      state.approvalMode = mode;
      renderApprovalMode();
      showToast(`Approval mode set to ${btn.textContent}`, "ok");
    });
  }
  const ocForm = $("openconnector-form");
  if (ocForm) {
    ocForm.addEventListener("submit", (e) => {
      e.preventDefault();
      const endpoint = $("oc-endpoint").value.trim();
      const authHeader = $("oc-auth-header").value.trim() || "x-api-key";
      const keyInput = $("oc-api-key");
      const apiKey = keyInput.value.trim();
      sendFrame("openconnector.configure", { endpoint, api_key: apiKey, auth_header: authHeader });
      keyInput.value = "";
      showToast("Saving Open Connector config to vault.enc…");
    });
  }
  const addPasskeyBtn = $("btn-add-passkey");
  if (addPasskeyBtn) {
    addPasskeyBtn.addEventListener("click", registerPasskey);
  }
  const onboardAddBtn = $("btn-onboard-add-passkey");
  if (onboardAddBtn) {
    onboardAddBtn.addEventListener("click", registerPasskey);
  }
  const onboardDismissBtn = $("btn-onboard-dismiss");
  if (onboardDismissBtn) {
    onboardDismissBtn.addEventListener("click", () => {
      state.passkeyBannerDismissed = true;
      renderStartScreen();
    });
  }
  const passkeyLoginBtn = $("btn-passkey-login");
  if (passkeyLoginBtn) {
    if (!window.PublicKeyCredential) passkeyLoginBtn.hidden = true;
    passkeyLoginBtn.addEventListener("click", () => loginWithPasskey($("pair-error"), false));
  }
  const psPasskeyBtn = $("ps-passkey-login");
  if (psPasskeyBtn) {
    if (!window.PublicKeyCredential) {
      psPasskeyBtn.hidden = true;
      const note = $("ps-passkey-support-note");
      if (note) note.textContent = "Passkeys are unavailable on this browser or origin. Use the locus pair token form.";
    }
    psPasskeyBtn.addEventListener("click", () => loginWithPasskey($("ps-passkey-error"), true));
  }
  // Desktop view controls & 0-FPS idle enforcement
  const btnDeskStream = $("btn-desktop-stream");
  if (btnDeskStream) {
    btnDeskStream.addEventListener("click", () => {
      sendFrame("desktop.stream", { enabled: !state.desktopStreaming });
    });
  }
  const btnDeskTakeover = $("btn-desktop-takeover");
  if (btnDeskTakeover) {
    btnDeskTakeover.addEventListener("click", () => {
      sendFrame("desktop.takeover", { active: !state.desktopTakeover });
    });
  }
  const btnDeskRefresh = $("btn-desktop-refresh");
  if (btnDeskRefresh) {
    btnDeskRefresh.addEventListener("click", () => sendFrame("desktop.status", {}));
  }
  const deskImg = $("desktop-img");
  if (deskImg) {
    deskImg.addEventListener("click", (e) => {
      if (!state.connected || !state.desktopStreaming) return;
      const rect = deskImg.getBoundingClientRect();
      if (rect.width <= 0 || rect.height <= 0) return;
      const x = Math.max(0, Math.min(1, (e.clientX - rect.left) / rect.width));
      const y = Math.max(0, Math.min(1, (e.clientY - rect.top) / rect.height));
      sendFrame("desktop.input", { type: "click", x, y, button: 1, clicks: 1 });
    });
    deskImg.addEventListener("wheel", (e) => {
      if (!state.connected || !state.desktopStreaming) return;
      e.preventDefault();
      sendFrame("desktop.input", { type: "scroll", dx: e.deltaX, dy: e.deltaY });
    }, { passive: false });
  }
  const deskTypeForm = $("desktop-type-form");
  if (deskTypeForm) {
    deskTypeForm.addEventListener("submit", (e) => {
      e.preventDefault();
      const inp = $("desktop-type-input");
      const text = inp ? inp.value : "";
      if (!text || !state.connected) return;
      sendFrame("desktop.input", { type: "type", text });
      inp.value = "";
    });
  }
  const deskKeyForm = $("desktop-key-form");
  if (deskKeyForm) {
    deskKeyForm.addEventListener("submit", (e) => {
      e.preventDefault();
      const inp = $("desktop-key-input");
      const combo = inp ? inp.value.trim() : "";
      if (!combo || !state.connected) return;
      sendFrame("desktop.input", { type: "key", combo });
      inp.value = "";
    });
  }
  const deskSecretForm = $("desktop-secret-form");
  if (deskSecretForm) {
    deskSecretForm.addEventListener("submit", (e) => {
      e.preventDefault();
      const inp = $("desktop-secret-input");
      const value = inp ? inp.value : "";
      if (!value || !state.connected) return;
      sendFrame("desktop.secret.type", { value });
      inp.value = "";
    });
  }
  document.addEventListener("visibilitychange", () => {
    if (document.hidden) stopDesktopStreamIfActive();
  });
  const voiceGroup = $("voice-mode-segmented");
  if (voiceGroup) {
    voiceGroup.addEventListener("click", (e) => {
      const btn = e.target.closest("[data-voice-mode]");
      if (!btn) return;
      state.voiceMode = btn.dataset.voiceMode;
      try { localStorage.setItem("locus_voice_mode", state.voiceMode); } catch { /* ignore */ }
      renderVoiceMode();
      renderHeaderAndConn();
      showToast(`Voice mode set to ${btn.textContent}`, "ok");
    });
  }
  const chatMicBtn = $("chat-mic");
  if (chatMicBtn) {
    chatMicBtn.addEventListener("click", toggleVoiceDictation);
  }
  $("btn-logout").addEventListener("click", performLogout);
  const navLogoutBtn = $("btn-nav-logout");
  if (navLogoutBtn) navLogoutBtn.addEventListener("click", performLogout);

  $("bot-select").addEventListener("change", (e) => {
    state.activeBotId = e.target.value;
  });
  const threadSel = $("thread-select");
  if (threadSel) {
    threadSel.addEventListener("change", (e) => {
      const tid = e.target.value || "default";
      state.threadId = tid;
      const lbl = $("active-thread-label");
      if (lbl) lbl.textContent = tid;
      state.messages = [];
      state.showOverviewOverride = false;
      sendFrame("thread.messages", { thread_id: tid });
      renderThreads();
      showToast(`Switched to session "${tid}"`, "ok");
    });
  }
  const newThreadBtn = $("btn-new-thread");
  if (newThreadBtn) {
    newThreadBtn.addEventListener("click", () => {
      const tid = `thr-${Date.now().toString(36).slice(-5)}`;
      state.threadId = tid;
      const lbl = $("active-thread-label");
      if (lbl) lbl.textContent = tid;
      state.messages = [];
      state.showOverviewOverride = false;
      renderThreadSelect();
      renderThreads();
      const input = $("chat-input");
      if (input) input.focus();
      showToast(`Started new session "${tid}"`, "ok");
    });
  }
  const llmPreset = $("llm-provider-preset");
  if (llmPreset) {
    llmPreset.addEventListener("change", () => {
      const v = llmPreset.value;
      if (!v || v === "custom") return;
      const [u, m] = v.split("|");
      if (u && $("llm-base-url")) $("llm-base-url").value = u;
      if (m && $("llm-model-input")) $("llm-model-input").value = m;
    });
  }
  const llmForm = $("llm-config-form");
  if (llmForm) {
    llmForm.addEventListener("submit", (e) => {
      e.preventDefault();
      const base_url = $("llm-base-url") ? $("llm-base-url").value.trim() : "";
      const model = $("llm-model-input") ? $("llm-model-input").value.trim() : "";
      const keyInp = $("llm-api-key");
      const api_key = keyInp ? keyInp.value.trim() : "";
      sendFrame("llm.config.set", { base_url, model, api_key });
      if (keyInp) keyInp.value = "";
      showToast(`Switching LLM to ${model || base_url}…`, "ok");
    });
  }

  // Chat composer (IME-safe Enter-to-submit per modern-web-guidance)
  const chatInput = $("chat-input");
  chatInput.addEventListener("input", () => {
    $("chat-send").disabled = !state.connected || !chatInput.value.trim();
  });
  chatInput.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !e.shiftKey) {
      e.preventDefault();
      if (e.isComposing || e.keyCode === 229) return;
      $("chat-form").requestSubmit();
    }
  });
  $("chat-form").addEventListener("submit", (e) => {
    e.preventDefault();
    const text = chatInput.value.trim();
    if (!text || !state.connected) return;
    const sendBtn = $("chat-send");
    setButtonLoading(sendBtn, true, "Sending…");
    state.showOverviewOverride = false;
    state.messages.push({ id: `local-${Date.now()}`, role: "user", content: text, streaming: false });
    // Mid-run steering: if a task is actively running on this thread, steer it instead of queueing a competing task.
    let activeTaskId = "";
    for (const t of state.tasks.values()) {
      if (t.thread_id === state.threadId && t.status === "running") {
        activeTaskId = t.task_id || t.id || "";
        break;
      }
    }
    if (activeTaskId) {
      sendFrame("task.steer", { task_id: activeTaskId, text });
    } else {
      sendFrame("chat.send", { thread_id: state.threadId, bot_id: state.activeBotId, text });
    }
    chatInput.value = "";
    renderThreads();
    renderHeaderAndConn();
    setTimeout(() => {
      setButtonLoading(sendBtn, false);
      sendBtn.disabled = !state.connected || !chatInput.value.trim();
    }, 280);
  });

  // Activity filters
  for (const chip of document.querySelectorAll("#activity-filters .filter-btn")) {
    chip.addEventListener("click", () => {
      state.activityFilter = chip.dataset.filter;
      for (const c of document.querySelectorAll("#activity-filters .filter-btn")) {
        c.setAttribute("aria-pressed", String(c === chip));
      }
      renderActivity();
    });
  }
  $("activity-search").addEventListener("input", (e) => {
    state.activitySearch = e.target.value || "";
    renderActivity();
  });

  // Memory category chips & form (with WAI-ARIA radiogroup arrow nav)
  const memRadios = Array.from(document.querySelectorAll("#category-chips .filter-btn"));
  const selectMemCategory = (chip, focusIt = false) => {
    state.memoryCategory = chip.dataset.cat;
    for (const c of memRadios) {
      const checked = c === chip;
      c.setAttribute("aria-checked", String(checked));
      c.tabIndex = checked ? 0 : -1;
    }
    if (focusIt) chip.focus();
  };
  for (const chip of memRadios) {
    chip.addEventListener("click", () => selectMemCategory(chip));
    chip.addEventListener("keydown", (e) => {
      const idx = memRadios.indexOf(chip);
      let next = -1;
      if (e.key === "ArrowRight" || e.key === "ArrowDown") next = (idx + 1) % memRadios.length;
      else if (e.key === "ArrowLeft" || e.key === "ArrowUp") next = (idx - 1 + memRadios.length) % memRadios.length;
      if (next >= 0) {
        e.preventDefault();
        selectMemCategory(memRadios[next], true);
      }
    });
  }
  $("memory-form").addEventListener("submit", (e) => {
    e.preventDefault();
    const key = $("mem-key").value.trim();
    const value = $("mem-val").value.trim();
    if (!key || !value || !state.connected) return;
    const saveBtn = $("btn-save-memory");
    setButtonLoading(saveBtn, true, "Saving…");
    sendFrame("memory.upsert", { scope: "global", category: state.memoryCategory, key, value });
    $("mem-key").value = "";
    $("mem-val").value = "";
    showToast(`Saved memory "${key}"`, "ok");
    setTimeout(() => setButtonLoading(saveBtn, false), 320);
  });

  // Command palette keyboard navigation (IME-safe Enter)
  $("cmd-input").addEventListener("input", () => {
    state.cmdSelectedIndex = 0;
    renderPaletteItems();
  });
  $("cmd-input").addEventListener("keydown", (e) => {
    if (e.key === "ArrowDown") {
      e.preventDefault();
      state.cmdSelectedIndex = (state.cmdSelectedIndex + 1) % Math.max(1, cmdItemsFiltered.length);
      renderPaletteItems();
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      state.cmdSelectedIndex = (state.cmdSelectedIndex - 1 + cmdItemsFiltered.length) % Math.max(1, cmdItemsFiltered.length);
      renderPaletteItems();
    } else if (e.key === "Enter" && cmdItemsFiltered[state.cmdSelectedIndex]) {
      e.preventDefault();
      if (e.isComposing || e.keyCode === 229) return;
      const cmd = cmdItemsFiltered[state.cmdSelectedIndex];
      $("cmd-dialog").close();
      cmd.action();
    }
  });

  // Global keyboard shortcuts
  document.addEventListener("keydown", (e) => {
    if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") {
      e.preventDefault();
      if ($("cmd-dialog").open) {
        $("cmd-dialog").close();
      } else {
        openPalette();
      }
      return;
    }
    const tag = (e.target && e.target.tagName) || "";
    const inInput = tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT";
    if (!state.authenticated || inInput || $("cmd-dialog").open || $("pair-dialog").open) return;
    if (e.key === "1") selectTab("threads");
    else if (e.key === "2") selectTab("queue");
    else if (e.key === "3") selectTab("activity");
    else if (e.key === "4") selectTab("system");
    else if (e.key === "5") selectTab("desktop");
  });

  // Animated ASCII spinner tick (updates visible spinners without re-rendering full DOM)
  setInterval(() => {
    if (reducedMotionMql.matches) return;
    spinnerTick += 1;
    const glyph = currentSpinnerGlyph();
    for (const sp of document.querySelectorAll(".ascii-spin:not([hidden])")) {
      sp.textContent = glyph;
    }
    if (state.reconnecting) {
      const cg = $("conn-glyph");
      const mg = $("mobile-conn-glyph");
      if (cg) cg.textContent = glyph;
      if (mg) mg.textContent = glyph;
    }
  }, 120);
}

window.LocusUI = {
  registerCommands(cmds) {
    externalCommands.splice(0, externalCommands.length, ...cmds);
  },
  showToast,
  async switchDaemon() {
    disconnectWS();
    resetLocalState();
    await checkSession();
    state.bootDone = true;
    applyScreenVisibility();
    renderAll();
  },
};

bindEvents();
startHealthPolling();
(async function initialBoot() {
  if (transport.mode === "noise") {
    showBootAndProbe(false);
    return;
  }
  await Promise.all([probeHealth(), checkSession()]);
  state.bootDone = true;
  applyScreenVisibility();
  renderAll();
})();
// Warn when served over plain HTTP on a non-loopback host (PinchTab-inspired local-first posture).
if (window.location.protocol === "http:" && !["localhost", "127.0.0.1", "[::1]"].includes(window.location.hostname)) {
  setError("Security notice: plain HTTP on a non-loopback host. Use HTTPS (altr tunnel / Cloudflare Tunnel / Tailscale) or SSH port-forwarding.");
}
