// Default same-origin transport for the embedded self-hosted Locus Web App (PWA).
// Uses HttpOnly; SameSite=Strict session cookies, /api/web/*, /v1/web/ws, and /healthz+/readyz.
export function createSessionTransport() {
  return {
    mode: "session",

    async checkSession() {
      const res = await fetch("/api/web/session", {
        credentials: "same-origin",
        cache: "no-store",
      });
      if (!res.ok) throw new Error(`Session check failed (${res.status})`);
      return res.json();
    },

    async pair(tokenOrJson, deviceName) {
      const res = await fetch("/api/web/pair", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          pair_token: tokenOrJson,
          device_name: deviceName || "Web Browser",
        }),
      });
      const data = await res.json();
      if (!res.ok) throw new Error(data.error || "Pairing failed");
      return data;
    },

    async logout() {
      await fetch("/api/web/logout", {
        method: "POST",
        credentials: "same-origin",
      });
    },

    async probeHealth() {
      const [hRes, rRes] = await Promise.all([
        fetch("/healthz", { cache: "no-store" }),
        fetch("/readyz", { cache: "no-store" }),
      ]);
      const health = hRes.ok ? await hRes.json() : null;
      let readyStatus = "not_ready";
      if (rRes.ok) {
        const rData = await rRes.json();
        readyStatus = rData.status || "ready";
      }
      return { health, readyStatus };
    },

    connect({ onOpen, onEnvelope, onClose, onError }) {
      const proto = location.protocol === "https:" ? "wss:" : "ws:";
      const socket = new WebSocket(`${proto}//${location.host}/v1/web/ws`);

      socket.addEventListener("open", () => onOpen());
      socket.addEventListener("message", (event) => {
        try {
          onEnvelope(JSON.parse(event.data));
        } catch {
          /* ignore malformed frame */
        }
      });
      socket.addEventListener("close", (ev) => onClose(ev));
      socket.addEventListener("error", (ev) => onError(ev));

      return {
        isOpen: () => socket.readyState === WebSocket.OPEN,
        send: (kind, payload = {}) => {
          if (socket.readyState !== WebSocket.OPEN) return false;
          socket.send(JSON.stringify({ kind, payload }));
          return true;
        },
        close: () => {
          try { socket.close(); } catch { /* ignore */ }
        },
      };
    },
  };
}
