// Locus Hub browser bootstrap:
//   - Optional GitHub OAuth sign-in (or direct no-account Noise_IK pairing)
//   - Zero-knowledge daemon registry loaded from /api/hub/daemons
//   - Per-daemon Ed25519 client keys kept STRICTLY in IndexedDB (never sent to Hub)
//   - Mounts window.LocusTransport and loads shared /app.js (single UI codebase)

import {
  generateClientIdentity,
  connectNoiseWS,
  bytesToBase64,
  base64ToBytes,
} from "./noise-client.js";

const IDB_NAME = "locus-hub-keys";
const IDB_STORE = "identities";
const ACTIVE_DAEMON_KEY = "locus-hub-active-daemon";
const DIRECT_DAEMONS_KEY = "locus-hub-direct-daemons";

function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined && text !== null) node.textContent = String(text);
  return node;
}

function openKeyDB() {
  return new Promise((resolve, reject) => {
    const req = indexedDB.open(IDB_NAME, 1);
    req.onupgradeneeded = () => {
      const db = req.result;
      if (!db.objectStoreNames.contains(IDB_STORE)) {
        db.createObjectStore(IDB_STORE);
      }
    };
    req.onsuccess = () => resolve(req.result);
    req.onerror = () => reject(req.error);
  });
}

async function getOrCreateDaemonSeed(daemonId) {
  const db = await openKeyDB();
  const existing = await new Promise((resolve, reject) => {
    const tx = db.transaction(IDB_STORE, "readonly");
    const req = tx.objectStore(IDB_STORE).get(daemonId);
    req.onsuccess = () => resolve(req.result || null);
    req.onerror = () => reject(req.error);
  });
  if (existing && typeof existing.seedB64 === "string") {
    db.close();
    return { seed: base64ToBytes(existing.seedB64), deviceId: existing.deviceId || "", deviceName: existing.deviceName || "Locus Hub" };
  }
  const id = await generateClientIdentity();
  const seedB64 = bytesToBase64(id.seed);
  await new Promise((resolve, reject) => {
    const tx = db.transaction(IDB_STORE, "readwrite");
    tx.objectStore(IDB_STORE).put({ seedB64, deviceId: "", deviceName: "Locus Hub" }, daemonId);
    tx.oncomplete = () => resolve();
    tx.onerror = () => reject(tx.error);
  });
  db.close();
  return { seed: id.seed, deviceId: "", deviceName: "Locus Hub" };
}

async function saveDaemonDeviceMeta(daemonId, deviceId, deviceName) {
  const db = await openKeyDB();
  const existing = await new Promise((resolve) => {
    const tx = db.transaction(IDB_STORE, "readonly");
    const req = tx.objectStore(IDB_STORE).get(daemonId);
    req.onsuccess = () => resolve(req.result || null);
    req.onerror = () => resolve(null);
  });
  if (!existing) {
    db.close();
    return;
  }
  await new Promise((resolve) => {
    const tx = db.transaction(IDB_STORE, "readwrite");
    tx.objectStore(IDB_STORE).put({ ...existing, deviceId, deviceName }, daemonId);
    tx.oncomplete = () => resolve();
    tx.onerror = () => resolve();
  });
  db.close();
}

async function deleteDaemonKey(daemonId) {
  const db = await openKeyDB();
  await new Promise((resolve) => {
    const tx = db.transaction(IDB_STORE, "readwrite");
    tx.objectStore(IDB_STORE).delete(daemonId);
    tx.oncomplete = () => resolve();
    tx.onerror = () => resolve();
  });
  db.close();
}

function loadDirectDaemons() {
  try {
    const raw = JSON.parse(localStorage.getItem(DIRECT_DAEMONS_KEY) || "[]");
    return Array.isArray(raw) ? raw : [];
  } catch {
    return [];
  }
}

function saveDirectDaemons(list) {
  try {
    localStorage.setItem(DIRECT_DAEMONS_KEY, JSON.stringify(list));
  } catch { /* ignore */ }
}

function parsePairInput(rawInput) {
  const trimmed = String(rawInput || "").trim();
  if (!trimmed) throw new Error("Paste the JSON printed by `locus pair` or enter a pair_token.");
  if (trimmed.startsWith("{")) {
    const parsed = JSON.parse(trimmed);
    if (!parsed.pair_token || !parsed.transport || !parsed.vm_pubkey) {
      throw new Error("JSON must include transport, vm_pubkey, and pair_token.");
    }
    return {
      wss_url: String(parsed.transport).trim(),
      vm_pubkey: String(parsed.vm_pubkey).trim(),
      pair_token: String(parsed.pair_token).trim(),
    };
  }
  return { pair_token: trimmed, wss_url: "", vm_pubkey: "" };
}

const hubState = {
  user: null, // null when running direct no-account mode
  directMode: false,
  daemons: [],
  activeDaemonId: "",
  activeConn: null,
};

function getActiveDaemon() {
  return hubState.daemons.find((d) => d.id === hubState.activeDaemonId) || null;
}

async function hubFetch(path, opts = {}) {
  const res = await fetch(path, {
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", ...(opts.headers || {}) },
    ...opts,
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || `Hub API error (${res.status})`);
  return data;
}

async function registerDaemonOnHubOrLocal({ label, wss_url, vm_pubkey }) {
  // Zero-knowledge guarantee: NEVER include pair_token or private keys in Hub API payload.
  if (hubState.user) {
    const data = await hubFetch("/api/hub/daemons", {
      method: "POST",
      body: JSON.stringify({ label, wss_url, vm_pubkey }),
    });
    hubState.daemons.push(data.daemon);
    return data.daemon;
  }
  const d = {
    id: crypto.randomUUID(),
    label,
    wss_url,
    vm_pubkey,
    created_at: Date.now(),
  };
  hubState.daemons.push(d);
  saveDirectDaemons(hubState.daemons);
  return d;
}

async function removeDaemon(daemonId) {
  if (hubState.user) {
    await hubFetch(`/api/hub/daemons/${encodeURIComponent(daemonId)}`, { method: "DELETE" });
  } else {
    saveDirectDaemons(hubState.daemons.filter((d) => d.id !== daemonId));
  }
  hubState.daemons = hubState.daemons.filter((d) => d.id !== daemonId);
  await deleteDaemonKey(daemonId);
  if (hubState.activeDaemonId === daemonId) {
    hubState.activeDaemonId = hubState.daemons[0]?.id || "";
    try { localStorage.setItem(ACTIVE_DAEMON_KEY, hubState.activeDaemonId); } catch { /* ignore */ }
  }
  renderDaemonSwitcher();
  if (window.LocusUI) await window.LocusUI.switchDaemon();
}

function createNoiseTransport() {
  return {
    mode: "noise",

    async checkSession() {
      const daemon = getActiveDaemon();
      if (!daemon) return { authenticated: false };
      const rec = await getOrCreateDaemonSeed(daemon.id);
      if (!rec.deviceId) return { authenticated: false };
      return {
        authenticated: true,
        device_id: rec.deviceId,
        device_name: `${daemon.label} (${rec.deviceName})`,
      };
    },

    async pair(tokenOrJson, deviceName) {
      const parsed = parsePairInput(tokenOrJson);
      let daemon = getActiveDaemon();
      if (parsed.wss_url && parsed.vm_pubkey) {
        if (!daemon || daemon.wss_url !== parsed.wss_url || daemon.vm_pubkey !== parsed.vm_pubkey) {
          daemon = await registerDaemonOnHubOrLocal({
            label: deviceName || "Locus VM",
            wss_url: parsed.wss_url,
            vm_pubkey: parsed.vm_pubkey,
          });
          hubState.activeDaemonId = daemon.id;
          try { localStorage.setItem(ACTIVE_DAEMON_KEY, daemon.id); } catch { /* ignore */ }
          renderDaemonSwitcher();
        }
      }
      if (!daemon) {
        throw new Error("Paste the full JSON printed by `locus pair` (including transport & vm_pubkey).");
      }

      const rec = await getOrCreateDaemonSeed(daemon.id);
      const clientIdentity = await generateClientIdentity(rec.seed);
      const handle = await connectNoiseWS({
        wssUrl: daemon.wss_url,
        vmPubkeyBase64: daemon.vm_pubkey,
        clientIdentity,
        deviceName: deviceName || "Locus Hub",
        pairToken: parsed.pair_token,
      });
      const info = await handle.ready;
      handle.close();
      await saveDaemonDeviceMeta(daemon.id, info.device_id, deviceName || "Locus Hub");
      return { ok: true, device_id: info.device_id, device_name: daemon.label };
    },

    async logout() {
      const daemon = getActiveDaemon();
      if (daemon) {
        await deleteDaemonKey(daemon.id);
      }
      if (hubState.activeConn) {
        hubState.activeConn.close();
        hubState.activeConn = null;
      }
    },

    async probeHealth() {
      // Telemetry flows over encrypted WS daemon.status in Hub mode.
      return null;
    },

    connect({ onOpen, onEnvelope, onClose, onError }) {
      const daemon = getActiveDaemon();
      if (!daemon) {
        setTimeout(() => onClose?.({ code: 1008 }), 0);
        return { isOpen: () => false, send: () => false, close: () => {} };
      }

      let live = null;
      let closedManually = false;

      (async () => {
        try {
          const rec = await getOrCreateDaemonSeed(daemon.id);
          const clientIdentity = await generateClientIdentity(rec.seed);
          const handle = await connectNoiseWS({
            wssUrl: daemon.wss_url,
            vmPubkeyBase64: daemon.vm_pubkey,
            clientIdentity,
            deviceName: rec.deviceName || "Locus Hub",
            pairToken: "",
            onOpen: (info) => {
              if (!closedManually) {
                if (hubState.user) {
                  hubFetch(`/api/hub/daemons/${encodeURIComponent(daemon.id)}`, {
                    method: "PATCH",
                    body: JSON.stringify({ touch: true }),
                  }).catch(() => {});
                }
                onOpen?.({
                  device_id: info.device_id,
                  device_name: `${daemon.label} (${rec.deviceName || "Locus Hub"})`,
                });
              }
            },
            onEnvelope,
            onClose: (ev) => {
              if (!closedManually) onClose?.(ev);
            },
            onError,
          });
          live = handle;
          hubState.activeConn = handle;
          await handle.ready;
        } catch (err) {
          if (!closedManually) {
            onError?.(err);
            onClose?.({ code: /unauthorized|revoked|1008/i.test(err?.message || "") ? 1008 : 1006 });
          }
        }
      })();

      return {
        isOpen: () => Boolean(live && live.isOpen()),
        send: (kind, payload = {}) => (live ? live.send(kind, payload) : false),
        close: () => {
          closedManually = true;
          if (live) live.close();
          hubState.activeConn = null;
        },
      };
    },
  };
}

function renderAuthGate() {
  const overlay = el("div", "hub-auth-overlay");
  overlay.id = "hub-auth-overlay";

  const frame = el("div", "term-frame term-frame-hero hub-auth-frame");
  const head = el("div", "frame-head");
  const marker = el("span", "frame-marker accent", "▪");
  marker.setAttribute("aria-hidden", "true");
  head.append(marker, el("span", "frame-title", "LOCUS HUB // ZERO-KNOWLEDGE CONTROL PLANE"), el("span", "frame-rule"), el("span", "frame-meta", "E2EE"));

  const body = el("div", "frame-body stack-md");
  const logo = el("pre", "ascii-logo ascii-logo-sm",
`██╗      ██████╗  ██████╗██╗   ██╗███████╗
██║     ██╔═══██╗██╔════╝██║   ██║██╔════╝
██║     ██║   ██║██║     ██║   ██║███████╗
██║     ██║   ██║██║     ██║   ██║╚════██║
███████╗╚██████╔╝╚██████╗╚██████╔╝███████║
╚══════╝ ╚═════╝  ╚═════╝ ╚═════╝ ╚══════╝`
  );
  logo.setAttribute("aria-hidden", "true");

  const copy = el("p", "muted", "Manage all your self-hosted locusd VMs from one URL. The Hub stores only daemon labels, wss:// URLs, and public keys. All prompts, secrets, and tasks travel directly browser ↔ daemon over Noise_IK E2EE.");

  const actions = el("div", "stack-sm");
  const ghBtn = el("a", "btn btn-primary", "Sign in with GitHub");
  ghBtn.href = "/api/hub/auth/github";
  ghBtn.style.textDecoration = "none";

  const directBtn = el("button", "btn", "Connect directly without Hub account");
  directBtn.type = "button";
  directBtn.addEventListener("click", async () => {
    overlay.remove();
    hubState.directMode = true;
    hubState.daemons = loadDirectDaemons();
    hubState.activeDaemonId = localStorage.getItem(ACTIVE_DAEMON_KEY) || hubState.daemons[0]?.id || "";
    await bootSharedUI();
  });

  actions.append(ghBtn, directBtn);
  body.append(logo, copy, actions);
  frame.append(head, body);
  overlay.append(frame);
  document.body.append(overlay);
}

function renderDaemonSwitcher() {
  const navRail = document.querySelector(".nav-rail");
  const navLinks = document.querySelector(".nav-links");
  if (!navRail || !navLinks) return;

  let panel = document.getElementById("hub-daemon-panel");
  if (!panel) {
    panel = el("div", "hub-daemon-panel");
    panel.id = "hub-daemon-panel";
    navRail.insertBefore(panel, navLinks);
  }
  panel.replaceChildren();

  panel.append(el("div", "nav-section-head", "DAEMONS"));
  const list = el("div", "hub-daemon-list");
  for (const d of hubState.daemons) {
    const btn = el("button", "hub-daemon-btn");
    btn.type = "button";
    btn.setAttribute("aria-current", String(d.id === hubState.activeDaemonId));
    btn.append(el("span", "hub-daemon-dot", d.id === hubState.activeDaemonId ? "●" : "○"));
    btn.append(el("span", "hub-daemon-label", d.label));
    btn.addEventListener("click", async () => {
      if (hubState.activeDaemonId === d.id) return;
      hubState.activeDaemonId = d.id;
      try { localStorage.setItem(ACTIVE_DAEMON_KEY, d.id); } catch { /* ignore */ }
      renderDaemonSwitcher();
      if (window.LocusUI) {
        await window.LocusUI.switchDaemon();
        window.LocusUI.showToast(`Switched to ${d.label}`, "ok");
      }
    });
    list.append(btn);
  }
  panel.append(list);

  const rowBtns = el("div", "hub-row-btns");
  const addBtn = el("button", "btn btn-xs", "+ Add daemon");
  addBtn.type = "button";
  addBtn.style.flex = "1";
  addBtn.addEventListener("click", openAddDaemonDialog);
  rowBtns.append(addBtn);
  panel.append(rowBtns);

  if (hubState.user) {
    let userRow = document.getElementById("hub-user-row");
    const navFooter = document.querySelector(".nav-footer");
    if (navFooter) {
      if (!userRow) {
        userRow = el("div", "hub-user-row hub-divider");
        userRow.id = "hub-user-row";
        navFooter.append(userRow);
      }
      userRow.replaceChildren();
      userRow.append(el("span", "", `@${hubState.user.login}`));
      const outBtn = el("button", "btn btn-xs", "Hub out");
      outBtn.type = "button";
      outBtn.addEventListener("click", async () => {
        await fetch("/api/hub/auth/logout", { method: "POST", credentials: "same-origin" });
        location.reload();
      });
      userRow.append(outBtn);
    }
  }
}

function openAddDaemonDialog() {
  let dlg = document.getElementById("hub-add-daemon-dialog");
  if (!dlg) {
    dlg = el("dialog", "term-dialog");
    dlg.id = "hub-add-daemon-dialog";
    dlg.setAttribute("closedby", "any");

    const head = el("div", "frame-head");
    const marker = el("span", "frame-marker accent", "▪");
    marker.setAttribute("aria-hidden", "true");
    head.append(marker, el("h1", "frame-title", "ADD & PAIR DAEMON (E2EE)"), el("span", "frame-rule"), el("kbd", "", "ESC"));

    const form = el("form", "dialog-body stack-sm");
    form.autocomplete = "off";

    const fLabel = el("div", "field");
    fLabel.append(el("label", "", "DAEMON_NICKNAME"));
    const inpLabel = el("input");
    inpLabel.type = "text";
    inpLabel.required = true;
    inpLabel.placeholder = "e.g. Altare VM";
    fLabel.append(inpLabel);

    const fJson = el("div", "field");
    fJson.append(el("label", "", "LOCUS_PAIR_JSON"));
    const inpJson = el("textarea");
    inpJson.rows = 4;
    inpJson.required = true;
    inpJson.placeholder = '{"v":"locus.v1","transport":"wss://.../v1/ws","vm_pubkey":"...","pair_token":"..."}';
    fJson.append(inpJson);

    const note = el("p", "muted", "pair_token is sent directly to your VM during the Noise_IK handshake and is NEVER uploaded to Locus Hub.");
    const errEl = el("p", "alert-inline");
    errEl.hidden = true;

    const actions = el("div", "row-actions");
    const cancelBtn = el("button", "btn", "Cancel");
    cancelBtn.type = "button";
    cancelBtn.addEventListener("click", () => dlg.close());
    const subBtn = el("button", "btn btn-primary", "Pair over Noise_IK");
    subBtn.type = "submit";
    actions.append(cancelBtn, subBtn);

    form.append(fLabel, fJson, note, errEl, actions);
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      errEl.hidden = true;
      subBtn.disabled = true;
      try {
        await window.LocusTransport.pair(inpJson.value.trim(), inpLabel.value.trim());
        inpJson.value = "";
        inpLabel.value = "";
        dlg.close();
        renderDaemonSwitcher();
        if (window.LocusUI) {
          await window.LocusUI.switchDaemon();
          window.LocusUI.showToast("Daemon paired over Noise_IK E2EE", "ok");
        }
      } catch (err) {
        errEl.textContent = err.message || "Pairing failed";
        errEl.hidden = false;
      } finally {
        subBtn.disabled = false;
      }
    });

    dlg.append(head, form);
    document.body.append(dlg);
  }
  dlg.showModal();
}

function registerHubCommands() {
  if (!window.LocusUI) return;
  const cmds = [
    { label: "Add & pair new daemon (Noise_IK)", hint: "HUB", action: () => openAddDaemonDialog() },
    ...hubState.daemons.map((d) => ({
      label: `Switch daemon: ${d.label}`,
      hint: d.id === hubState.activeDaemonId ? "ACTIVE" : "VM",
      action: async () => {
        hubState.activeDaemonId = d.id;
        try { localStorage.setItem(ACTIVE_DAEMON_KEY, d.id); } catch { /* ignore */ }
        renderDaemonSwitcher();
        await window.LocusUI.switchDaemon();
        window.LocusUI.showToast(`Switched to ${d.label}`, "ok");
      },
    })),
  ];
  const active = getActiveDaemon();
  if (active) {
    cmds.push({
      label: `Remove daemon "${active.label}" from Hub`,
      hint: "DEL",
      action: () => removeDaemon(active.id),
    });
  }
  window.LocusUI.registerCommands(cmds);
}

async function bootSharedUI() {
  window.LocusTransport = createNoiseTransport();
  const appModulePath = "/app.js";
  await import(appModulePath);
  renderDaemonSwitcher();
  registerHubCommands();
}

async function init() {
  try {
    const me = await hubFetch("/api/hub/me");
    if (me.authenticated && me.user) {
      hubState.user = me.user;
      const list = await hubFetch("/api/hub/daemons");
      hubState.daemons = Array.isArray(list.daemons) ? list.daemons : [];
      const savedId = (() => {
        try { return localStorage.getItem(ACTIVE_DAEMON_KEY) || ""; } catch { return ""; }
      })();
      hubState.activeDaemonId = hubState.daemons.some((d) => d.id === savedId)
        ? savedId
        : hubState.daemons[0]?.id || "";
      await bootSharedUI();
      return;
    }
  } catch {
    // Fall through to auth gate.
  }
  renderAuthGate();
}

init();
