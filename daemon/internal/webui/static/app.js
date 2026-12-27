// Locus Self-Hosted Control Plane (locus.v1)
// Security invariant: zero innerHTML usage; all untrusted DOM/LLM text rendered via textContent.

const state = {
  authenticated: false,
  connected: false,
  deviceId: "",
  deviceName: "",
  threadId: "default",
  activeBotId: "bot-default",
  lastSeenSeq: 0,
  activeTab: "threads",
  streamingEnabled: false,
  messages: [],
  approvals: [],
  takeover: null,
  secretForm: null,
  browserFrame: null,
  activities: [],
  memories: [],
  routines: [],
  mcpServers: [],
  devices: [],
  memoryCategory: "fact",
  error: "",
};

let ws = null;
let reconnectTimer = null;

const $ = (id) => document.getElementById(id);

function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined && text !== null) node.textContent = String(text);
  return node;
}

// Progressive light-dismiss fallback when <dialog closedby="any"> is unsupported (Safari).
function installDialogClosedByFallback() {
  if ("closedBy" in HTMLDialogElement.prototype) return;
  const outside = (e, dialog) => {
    const r = dialog.getBoundingClientRect();
    return e.clientX < r.left || e.clientX > r.right || e.clientY < r.top || e.clientY > r.bottom;
  };
  for (const dialog of document.querySelectorAll('dialog[closedby="any"]')) {
    let pressedOutside = false;
    dialog.addEventListener("pointerdown", (e) => {
      pressedOutside = outside(e, dialog);
    });
    dialog.addEventListener("pointerup", (e) => {
      if (pressedOutside && outside(e, dialog)) dialog.close();
    });
  }
}

function setError(msg) {
  state.error = msg || "";
  const banner = $("error-banner");
  if (state.error) {
    banner.textContent = state.error;
    banner.hidden = false;
  } else {
    banner.hidden = true;
    banner.textContent = "";
  }
}

function sendFrame(kind, payload = {}) {
  if (!ws || ws.readyState !== WebSocket.OPEN) return false;
  ws.send(JSON.stringify({ kind, payload }));
  return true;
}

async function checkSession() {
  try {
    const res = await fetch("/api/web/session", { credentials: "same-origin" });
    if (!res.ok) throw new Error("Session check failed");
    const data = await res.json();
    state.authenticated = Boolean(data.authenticated);
    state.deviceId = data.device_id || "";
    state.deviceName = data.device_name || "";
    renderHeaderAndSession();
    if (state.authenticated) {
      connectWS();
    } else {
      disconnectWS();
      renderAll();
    }
  } catch (err) {
    setError(err.message || "Unable to reach locusd");
  }
}

function disconnectWS() {
  if (reconnectTimer) {
    clearTimeout(reconnectTimer);
    reconnectTimer = null;
  }
  if (ws) {
    try { ws.close(); } catch { /* ignore */ }
    ws = null;
  }
  state.connected = false;
  state.streamingEnabled = false;
}

function connectWS() {
  disconnectWS();
  if (!state.authenticated) return;
  const proto = location.protocol === "https:" ? "wss:" : "ws:";
  const url = `${proto}//${location.host}/v1/web/ws`;
  const socket = new WebSocket(url);
  ws = socket;

  socket.addEventListener("open", () => {
    state.connected = true;
    setError("");
    sendFrame("sync.request", { last_seen_seq: state.lastSeenSeq, thread_id: state.threadId });
    sendFrame("memory.list", { scope: "global" });
    sendFrame("routine.list", {});
    sendFrame("mcp.status", {});
    sendFrame("device.list", {});
    renderAll();
  });

  socket.addEventListener("message", (event) => {
    try {
      const env = JSON.parse(event.data);
      handleEnvelope(env);
    } catch {
      /* ignore malformed frame */
    }
  });

  socket.addEventListener("close", (ev) => {
    state.connected = false;
    state.streamingEnabled = false;
    renderHeaderAndSession();
    if (ev.code === 1008) {
      state.authenticated = false;
      setError("Session revoked or unauthorized. Pair again with locus pair.");
      renderAll();
      return;
    }
    if (state.authenticated) {
      reconnectTimer = setTimeout(connectWS, 2500);
    }
  });

  socket.addEventListener("error", () => {
    state.connected = false;
    renderHeaderAndSession();
  });
}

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
      if (Array.isArray(p.messages)) {
        state.messages = p.messages.map((m) => ({
          id: m.id,
          role: m.role,
          content: m.content,
        }));
      }
      if (Array.isArray(p.pending_approvals)) {
        state.approvals = p.pending_approvals.map(normalizeApproval);
      }
      if (Array.isArray(p.events)) {
        for (const ev of p.events) {
          pushActivity(ev.seq, ev.kind, ev.payload);
        }
      }
      break;
    }
    case "chat.chunk": {
      const id = `${p.task_id || "msg"}-${env.seq || Date.now()}`;
      if (!state.messages.some((m) => m.id === id)) {
        state.messages.push({ id, role: "assistant", content: p.text || "" });
      }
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
      state.secretForm = null;
      state.browserFrame = null;
      state.streamingEnabled = false;
      break;
    }
    case "secret.form": {
      state.secretForm = {
        formId: p.form_id || "",
        taskId: p.task_id || "",
        label: p.label || "Secret value",
      };
      break;
    }
    case "secret.accepted": {
      state.secretForm = null;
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
    case "routine.run.ok": {
      sendFrame("routine.list", {});
      break;
    }
    case "mcp.status":
    case "mcp.refreshed": {
      state.mcpServers = Array.isArray(p.servers) ? p.servers : [];
      if (p.error) setError(p.error);
      break;
    }
    case "device.list": {
      state.devices = Array.isArray(p.devices) ? p.devices : [];
      break;
    }
    case "device.revoked": {
      sendFrame("device.list", {});
      break;
    }
    case "error": {
      if (p.error) setError(p.error);
      break;
    }
    default: {
      if (env.seq > 0) {
        pushActivity(env.seq, kind, p);
      }
      break;
    }
  }
  renderAll();
}

function normalizeApproval(raw) {
  const argsObj = raw.args !== undefined ? raw.args : raw.args_json;
  const argsText = typeof argsObj === "string" ? argsObj : JSON.stringify(argsObj ?? {}, null, 2);
  return {
    id: raw.approval_id || raw.id || "",
    taskId: raw.task_id || "",
    toolName: raw.tool_name || "",
    argsText,
    tainted: Boolean(raw.tainted),
    reviewVerdict: raw.review_verdict || "",
    reviewNote: raw.review_note || "",
    diffStat: raw.diff_stat || "",
  };
}

function pushActivity(seq, kind, payload) {
  if (!kind) return;
  const key = `${seq}-${kind}`;
  if (state.activities.some((a) => a.key === key)) return;
  const summary = typeof payload === "string" ? payload : JSON.stringify(payload || {});
  state.activities.push({
    key,
    seq: seq || 0,
    kind,
    summary: summary.slice(0, 320),
    isAlert: kind === "routine.degraded" || kind === "takeover.request" || kind === "approval.request",
  });
  if (state.activities.length > 200) {
    state.activities = state.activities.slice(-200);
  }
}

function renderAll() {
  renderHeaderAndSession();
  renderThreads();
  renderActions();
  renderActivity();
  renderSystem();
}

function renderHeaderAndSession() {
  const online = state.connected;
  const label = online ? "Connected" : state.authenticated ? "Reconnecting" : "Offline";
  const seqText = online ? `#${state.lastSeenSeq}` : "";

  for (const [pillId, lblId, seqId] of [
    ["conn-pill", "conn-label", "conn-seq"],
    ["mobile-conn-pill", "mobile-conn-label", "mobile-conn-seq"],
  ]) {
    const pill = $(pillId);
    if (!pill) continue;
    pill.dataset.state = online ? "online" : "offline";
    $(lblId).textContent = label;
    $(seqId).textContent = seqText;
  }

  $("btn-sync").hidden = !state.authenticated;
  $("btn-open-pair").hidden = state.authenticated;
  $("btn-logout").hidden = !state.authenticated;

  const badgeCount = state.approvals.length + (state.takeover ? 1 : 0);
  const badge = $("actions-badge");
  badge.hidden = badgeCount === 0;
  badge.textContent = String(badgeCount);

  $("session-meta").textContent = state.authenticated
    ? `${state.deviceName || "Web Browser"} (${state.deviceId})`
    : "Not paired — authenticate with a single-use token from locus pair.";

  const chatInput = $("chat-input");
  const chatSend = $("chat-send");
  chatInput.disabled = !state.connected;
  chatSend.disabled = !state.connected || !chatInput.value.trim();
  chatInput.placeholder = state.connected
    ? "Send a task to Locus…"
    : "Pair this browser to start sending tasks…";
}

function renderThreads() {
  const empty = $("threads-empty");
  const list = $("message-list");
  const heroBtn = $("hero-pair-btn");
  const heroCopy = $("threads-empty-copy");

  if (state.messages.length === 0) {
    empty.hidden = false;
    list.hidden = true;
    heroBtn.hidden = state.authenticated;
    if (state.authenticated) {
      heroCopy.textContent = "Daemon connected. Send a task below — tasks continue running autonomously even if you close this tab.";
    }
    return;
  }

  empty.hidden = true;
  list.hidden = false;
  list.replaceChildren();

  for (const m of state.messages) {
    const isUser = m.role === "user";
    const row = el("div", `msg-row ${isUser ? "user" : "assistant"}`);
    if (!isUser) {
      const role = el("div", "msg-role");
      const mark = el("img", "brand-mark");
      mark.src = "/locus-logo.svg";
      mark.alt = "";
      mark.width = 18;
      mark.height = 18;
      role.append(mark, el("span", "", m.role === "assistant" ? "Locus" : m.role));
      row.append(role);
    }
    row.append(el("div", "msg-bubble", m.content));
    list.append(row);
  }
  const scroller = $("threads-scroll");
  scroller.scrollTop = scroller.scrollHeight;
}

function renderActions() {
  const takeoverSlot = $("takeover-slot");
  const approvalsSlot = $("approvals-slot");
  const empty = $("actions-empty");

  takeoverSlot.replaceChildren();
  approvalsSlot.replaceChildren();

  const hasAny = Boolean(state.takeover) || state.approvals.length > 0;
  empty.hidden = hasAny;

  if (state.takeover) {
    const t = state.takeover;
    const panel = el("article", "panel takeover");
    const head = el("div", "panel-header");
    const left = el("div");
    const pill = el("span", "status-pill", `Browser takeover: ${t.reason}`);
    pill.dataset.state = "warning";
    left.append(pill);
    head.append(left);
    panel.append(head);

    if (t.url) {
      panel.append(el("pre", "code-well", t.url));
    }

    const actions = el("div", "row-actions");
    const btnStream = el(
      "button",
      "btn-primary",
      state.streamingEnabled ? "Stop stream (0 FPS)" : "Live stream"
    );
    btnStream.type = "button";
    btnStream.addEventListener("click", () => {
      sendFrame("browser.stream", { enabled: !state.streamingEnabled, task_id: t.taskId });
    });

    const btnResume = el("button", "btn-secondary", "Resume task");
    btnResume.type = "button";
    btnResume.addEventListener("click", () => {
      sendFrame("takeover.resume", { task_id: t.taskId });
    });
    actions.append(btnStream, btnResume);
    panel.append(actions);

    if (state.browserFrame && state.browserFrame.jpegBase64) {
      const wrap = el("div", "browser-frame-wrap");
      const img = el("img");
      img.alt = "Live Camoucat browser frame (click to interact)";
      img.src = `data:image/jpeg;base64,${state.browserFrame.jpegBase64}`;
      wrap.addEventListener("click", (ev) => {
        const rect = img.getBoundingClientRect();
        if (rect.width <= 0 || rect.height <= 0) return;
        const nx = Math.min(1, Math.max(0, (ev.clientX - rect.left) / rect.width));
        const ny = Math.min(1, Math.max(0, (ev.clientY - rect.top) / rect.height));
        sendFrame("browser.input", { type: "tap", x: nx, y: ny });
      });
      wrap.append(img);
      panel.append(wrap);
    }

    if (state.secretForm) {
      const sf = state.secretForm;
      const form = el("form", "memory-form");
      form.append(el("h2", "", "Direct masked secret handoff"));
      form.append(el("p", "panel-sub", "Injected directly to browserd or vault.enc — never stored in SQLite or LLM transcripts."));
      const field = el("div", "field");
      const lbl = el("label", "", sf.label);
      const inp = el("input");
      inp.type = "password";
      inp.required = true;
      inp.autocomplete = "off";
      field.append(lbl, inp);
      const btn = el("button", "btn-primary", "Submit masked secret");
      btn.type = "submit";
      form.append(field, btn);
      form.addEventListener("submit", (e) => {
        e.preventDefault();
        if (!inp.value) return;
        sendFrame("secret.submit", { form_id: sf.formId, value: inp.value });
        inp.value = "";
      });
      panel.append(form);
    }

    takeoverSlot.append(panel);
  }

  for (const ap of state.approvals) {
    const panel = el("article", `panel ${ap.tainted ? "tainted" : ""}`);
    const head = el("div", "panel-header");
    const title = el("h2", "mono", ap.toolName);
    head.append(title);
    if (ap.tainted) {
      const pill = el("span", "status-pill", "Tainted input");
      pill.dataset.state = "tainted";
      head.append(pill);
    }
    panel.append(head);

    if (ap.reviewVerdict || ap.reviewNote) {
      panel.append(el("p", "panel-sub", `${ap.reviewVerdict ? `[${ap.reviewVerdict}] ` : ""}${ap.reviewNote}`));
    }
    if (ap.diffStat) {
      panel.append(el("pre", "code-well", ap.diffStat));
    }
    panel.append(el("pre", "code-well", ap.argsText));

    const actions = el("div", "row-actions");
    const allowOnce = el("button", "btn-primary", "Allow once");
    allowOnce.type = "button";
    allowOnce.addEventListener("click", () => sendFrame("approval.decide", { approval_id: ap.id, decision: "allow_once" }));

    const allowAlways = el("button", "btn-secondary", "Always allow");
    allowAlways.type = "button";
    allowAlways.addEventListener("click", () => sendFrame("approval.decide", { approval_id: ap.id, decision: "always_allow" }));

    const reject = el("button", "btn-danger-ghost", "Reject");
    reject.type = "button";
    reject.addEventListener("click", () => sendFrame("approval.decide", { approval_id: ap.id, decision: "reject" }));

    actions.append(allowOnce, allowAlways, reject);
    panel.append(actions);
    approvalsSlot.append(panel);
  }
}

function renderActivity() {
  const list = $("activity-list");
  const empty = $("activity-empty");
  list.replaceChildren();
  empty.hidden = state.activities.length > 0;

  for (const act of [...state.activities].reverse()) {
    const row = el("article", `activity-row ${act.isAlert ? "alert" : ""}`);
    row.append(el("div", "activity-rail"));
    const body = el("div", "activity-body");
    const head = el("div", "activity-head");
    head.append(el("span", "activity-kind", act.kind));
    head.append(el("span", "activity-seq", `#${act.seq}`));
    body.append(head, el("p", "activity-summary", act.summary));
    row.append(body);
    list.append(row);
  }
}

function renderSystem() {
  const memList = $("memory-list");
  memList.replaceChildren();
  for (const m of state.memories) {
    const row = el("div", "item-row");
    const main = el("div", "item-main");
    const title = el("div", "item-title");
    title.append(el("span", "tag", m.category || "fact"), document.createTextNode(m.key || ""));
    main.append(title, el("div", "item-meta", m.value || ""));
    const del = el("button", "btn-danger-ghost", "Delete");
    del.type = "button";
    del.addEventListener("click", () => sendFrame("memory.delete", { id: m.id }));
    row.append(main, del);
    memList.append(row);
  }

  const rtList = $("routine-list");
  rtList.replaceChildren();
  if (state.routines.length === 0) {
    const row = el("div", "item-row");
    row.append(el("div", "item-meta", "No routines scheduled."));
    rtList.append(row);
  } else {
    for (const rt of state.routines) {
      const row = el("div", "item-row");
      const main = el("div", "item-main");
      main.append(
        el("div", "item-title mono", rt.schedule_expr || rt.id),
        el("div", "item-meta tabular", `${rt.trigger_type} · zero inputs: ${rt.consecutive_zero_inputs ?? 0}`)
      );
      const run = el("button", "btn-secondary", "Run");
      run.type = "button";
      run.addEventListener("click", () => sendFrame("routine.run", { routine_id: rt.id }));
      row.append(main, run);
      rtList.append(row);
    }
  }

  const mcpList = $("mcp-list");
  mcpList.replaceChildren();
  if (state.mcpServers.length === 0) {
    const row = el("div", "item-row");
    row.append(el("div", "item-meta", "No MCP servers configured. Run locus auth openconnector on your host."));
    mcpList.append(row);
  } else {
    for (const srv of state.mcpServers) {
      const row = el("div", "item-row");
      const main = el("div", "item-main");
      main.append(
        el("div", "item-title", srv.name || "mcp"),
        el("div", "item-meta mono", `${srv.endpoint || srv.transport || ""} (${srv.tool_count ?? 0} tools)`)
      );
      const pill = el("span", "status-pill", srv.connected ? "Connected" : "Offline");
      pill.dataset.state = srv.connected ? "online" : "offline";
      row.append(main, pill);
      mcpList.append(row);
    }
  }

  const devList = $("device-list");
  devList.replaceChildren();
  for (const d of state.devices) {
    const row = el("div", "item-row");
    const main = el("div", "item-main");
    const revoked = Boolean(d.revoked_at);
    main.append(
      el("div", "item-title", d.name || d.device_id),
      el("div", "item-meta mono", revoked ? `Revoked (${d.device_id})` : d.device_id)
    );
    row.append(main);
    if (!revoked) {
      const rev = el("button", "btn-danger-ghost", "Revoke");
      rev.type = "button";
      rev.addEventListener("click", () => sendFrame("device.revoke", { device_id: d.device_id }));
      row.append(rev);
    }
    devList.append(row);
  }
}

function selectTab(tabName) {
  state.activeTab = tabName;
  const titles = { threads: "Threads", actions: "Actions", activity: "Activity", memory: "System" };
  $("view-title").textContent = titles[tabName] || "Locus";

  for (const btn of document.querySelectorAll(".nav-item")) {
    btn.setAttribute("aria-selected", String(btn.dataset.tab === tabName));
  }
  for (const sec of document.querySelectorAll(".view")) {
    sec.hidden = sec.dataset.view !== tabName;
  }
}

function openPairDialog() {
  $("pair-error").hidden = true;
  $("pair-token-input").value = "";
  $("pair-dialog").showModal();
}

function bindEvents() {
  installDialogClosedByFallback();

  for (const btn of document.querySelectorAll(".nav-item")) {
    btn.addEventListener("click", () => selectTab(btn.dataset.tab));
  }

  $("btn-open-pair").addEventListener("click", openPairDialog);
  $("hero-pair-btn").addEventListener("click", openPairDialog);
  $("btn-repair").addEventListener("click", openPairDialog);
  $("btn-cancel-pair").addEventListener("click", () => $("pair-dialog").close());

  $("btn-sync").addEventListener("click", () => {
    if (state.connected) {
      sendFrame("sync.request", { last_seen_seq: state.lastSeenSeq, thread_id: state.threadId });
      sendFrame("memory.list", { scope: "global" });
      sendFrame("routine.list", {});
      sendFrame("mcp.status", {});
      sendFrame("device.list", {});
    } else {
      connectWS();
    }
  });

  $("btn-mcp-refresh").addEventListener("click", () => sendFrame("mcp.refresh", {}));

  $("btn-logout").addEventListener("click", async () => {
    await fetch("/api/web/logout", { method: "POST", credentials: "same-origin" });
    disconnectWS();
    state.authenticated = false;
    state.deviceId = "";
    state.messages = [];
    state.approvals = [];
    state.activities = [];
    renderAll();
  });

  $("pair-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    const errEl = $("pair-error");
    errEl.hidden = true;
    const token = $("pair-token-input").value.trim();
    const deviceName = $("pair-device-name").value.trim() || "Web Browser";
    try {
      const res = await fetch("/api/web/pair", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ pair_token: token, device_name: deviceName }),
      });
      const data = await res.json();
      if (!res.ok) throw new Error(data.error || "Pairing failed");
      $("pair-dialog").close();
      await checkSession();
    } catch (err) {
      errEl.textContent = err.message || "Pairing failed";
      errEl.hidden = false;
    }
  });

  const chatInput = $("chat-input");
  chatInput.addEventListener("input", () => {
    $("chat-send").disabled = !state.connected || !chatInput.value.trim();
  });
  chatInput.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !e.shiftKey) {
      e.preventDefault();
      $("chat-form").requestSubmit();
    }
  });

  $("chat-form").addEventListener("submit", (e) => {
    e.preventDefault();
    const text = chatInput.value.trim();
    if (!text || !state.connected) return;
    state.messages.push({ id: `local-${Date.now()}`, role: "user", content: text });
    sendFrame("chat.send", { thread_id: state.threadId, bot_id: state.activeBotId, text });
    chatInput.value = "";
    renderThreads();
    renderHeaderAndSession();
  });

  for (const chip of document.querySelectorAll("#category-chips .chip")) {
    chip.addEventListener("click", () => {
      state.memoryCategory = chip.dataset.cat;
      for (const c of document.querySelectorAll("#category-chips .chip")) {
        c.setAttribute("aria-checked", String(c === chip));
      }
    });
  }

  $("memory-form").addEventListener("submit", (e) => {
    e.preventDefault();
    const key = $("mem-key").value.trim();
    const value = $("mem-val").value.trim();
    if (!key || !value || !state.connected) return;
    sendFrame("memory.upsert", {
      scope: "global",
      category: state.memoryCategory,
      key,
      value,
    });
    $("mem-key").value = "";
    $("mem-val").value = "";
  });
}

bindEvents();
checkSession();
