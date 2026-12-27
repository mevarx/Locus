import test from "node:test";
import assert from "node:assert/strict";
import { build } from "esbuild";
import path from "node:path";
import os from "node:os";
import fs from "node:fs";
import { fileURLToPath, pathToFileURL } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
const hubRoot = path.resolve(here, "..");

function createMockD1() {
  const users = new Map();
  const sessions = new Map();
  const daemons = new Map();

  return {
    users,
    sessions,
    daemons,
    prepare(sql) {
      const norm = sql.replace(/\s+/g, " ").trim();
      let args = [];
      const stmt = {
        bind(...v) {
          args = v;
          return stmt;
        },
        async first() {
          if (norm.includes("FROM sessions s JOIN users u")) {
            const sess = sessions.get(args[0]);
            if (!sess) return null;
            const user = users.get(sess.user_id);
            if (!user) return null;
            return { ...user, expires_at: sess.expires_at };
          }
          if (norm.startsWith("SELECT id FROM users WHERE github_id")) {
            for (const u of users.values()) if (u.github_id === args[0]) return { id: u.id };
            return null;
          }
          return null;
        },
        async all() {
          if (norm.includes("FROM daemons WHERE user_id")) {
            const results = [];
            for (const d of daemons.values()) {
              if (d.user_id === args[0]) {
                results.push({
                  id: d.id,
                  label: d.label,
                  wss_url: d.wss_url,
                  vm_pubkey: d.vm_pubkey,
                  created_at: d.created_at,
                  last_connected_at: d.last_connected_at,
                });
              }
            }
            return { results };
          }
          return { results: [] };
        },
        async run() {
          if (norm.startsWith("INSERT INTO daemons")) {
            daemons.set(args[0], {
              id: args[0],
              user_id: args[1],
              label: args[2],
              wss_url: args[3],
              vm_pubkey: args[4],
              created_at: args[5],
              last_connected_at: null,
            });
            return { meta: { changes: 1 } };
          }
          if (norm.startsWith("UPDATE daemons SET label")) {
            const d = daemons.get(args[1]);
            if (!d || d.user_id !== args[2]) return { meta: { changes: 0 } };
            d.label = args[0];
            return { meta: { changes: 1 } };
          }
          if (norm.startsWith("UPDATE daemons SET last_connected_at")) {
            const d = daemons.get(args[1]);
            if (!d || d.user_id !== args[2]) return { meta: { changes: 0 } };
            d.last_connected_at = args[0];
            return { meta: { changes: 1 } };
          }
          if (norm.startsWith("DELETE FROM daemons")) {
            const d = daemons.get(args[0]);
            if (!d || d.user_id !== args[1]) return { meta: { changes: 0 } };
            daemons.delete(args[0]);
            return { meta: { changes: 1 } };
          }
          if (norm.startsWith("DELETE FROM sessions")) {
            const ok = sessions.delete(args[0]);
            return { meta: { changes: ok ? 1 : 0 } };
          }
          return { meta: { changes: 0 } };
        },
      };
      return stmt;
    },
  };
}

async function sha256Hex(s) {
  const buf = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(s));
  return Array.from(new Uint8Array(buf), (b) => b.toString(16).padStart(2, "0")).join("");
}

test("Locus Hub Worker API enforces auth, zero-knowledge validation, isolation, and CSP", async () => {
  const tmpOut = path.join(os.tmpdir(), `locus-hub-worker-${Date.now()}.mjs`);
  await build({
    entryPoints: [path.join(hubRoot, "src", "index.ts")],
    bundle: true,
    format: "esm",
    platform: "neutral",
    target: "es2022",
    outfile: tmpOut,
  });

  try {
    const mod = await import(pathToFileURL(tmpOut).href);
    const worker = mod.default;
    const db = createMockD1();
    const env = {
      DB: db,
      ASSETS: { fetch: async () => new Response("<html>ok</html>", { status: 200 }) },
      GITHUB_CLIENT_ID: "gh-test-id",
      GITHUB_CLIENT_SECRET: "gh-test-secret",
    };

    // 1. Seed two isolated users & sessions
    const tokA = "session-token-user-a";
    const tokB = "session-token-user-b";
    const future = Math.floor(Date.now() / 1000) + 3600;
    db.users.set("user-a", { id: "user-a", github_id: "1", login: "alice", avatar_url: null });
    db.users.set("user-b", { id: "user-b", github_id: "2", login: "bob", avatar_url: null });
    db.sessions.set(await sha256Hex(tokA), { user_id: "user-a", expires_at: future });
    db.sessions.set(await sha256Hex(tokB), { user_id: "user-b", expires_at: future });

    // 2. Unauthenticated /api/hub/daemons returns 401 + CSP headers
    const rUnauth = await worker.fetch(new Request("https://hub.example.com/api/hub/daemons"), env);
    assert.equal(rUnauth.status, 401);
    assert.ok(rUnauth.headers.get("Content-Security-Policy")?.includes("script-src 'self'"));
    assert.equal(rUnauth.headers.get("X-Frame-Options"), "DENY");

    // 3. OAuth callback rejects mismatched CSRF state
    const rBadOAuth = await worker.fetch(
      new Request("https://hub.example.com/api/hub/auth/callback?code=abc&state=wrong", {
        headers: { Cookie: "locus_hub_oauth=expected.verifier" },
      }),
      env
    );
    assert.equal(rBadOAuth.status, 400);

    // 4. Hard zero-knowledge check: refuse pair_token / private keys
    const validPub = Buffer.alloc(32, 7).toString("base64");
    const rSecret = await worker.fetch(
      new Request("https://hub.example.com/api/hub/daemons", {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          Cookie: `locus_hub_session=${tokA}`,
          Origin: "https://hub.example.com",
        },
        body: JSON.stringify({
          label: "Altare VM",
          wss_url: "wss://vm.example.com/v1/ws",
          vm_pubkey: validPub,
          pair_token: "MUST_BE_REJECTED",
        }),
      }),
      env
    );
    assert.equal(rSecret.status, 400);
    const secretBody = await rSecret.json();
    assert.match(secretBody.error, /Refused secret field/);

    // 5. Alice creates a daemon successfully
    const rCreate = await worker.fetch(
      new Request("https://hub.example.com/api/hub/daemons", {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          Cookie: `locus_hub_session=${tokA}`,
          Origin: "https://hub.example.com",
        },
        body: JSON.stringify({
          label: "Altare VM",
          wss_url: "wss://vm.example.com/v1/ws",
          vm_pubkey: validPub,
        }),
      }),
      env
    );
    assert.equal(rCreate.status, 201);
    const { daemon } = await rCreate.json();
    assert.equal(daemon.label, "Altare VM");

    // 6. Cross-user isolation: Bob CANNOT see, rename, or delete Alice's daemon
    const rBobList = await worker.fetch(
      new Request("https://hub.example.com/api/hub/daemons", {
        headers: { Cookie: `locus_hub_session=${tokB}` },
      }),
      env
    );
    const bobData = await rBobList.json();
    assert.equal(bobData.daemons.length, 0);

    const rBobDel = await worker.fetch(
      new Request(`https://hub.example.com/api/hub/daemons/${daemon.id}`, {
        method: "DELETE",
        headers: {
          Cookie: `locus_hub_session=${tokB}`,
          Origin: "https://hub.example.com",
        },
      }),
      env
    );
    assert.equal(rBobDel.status, 404);

    // 7. Alice deletes her own daemon cleanly
    const rAliceDel = await worker.fetch(
      new Request(`https://hub.example.com/api/hub/daemons/${daemon.id}`, {
        method: "DELETE",
        headers: {
          Cookie: `locus_hub_session=${tokA}`,
          Origin: "https://hub.example.com",
        },
      }),
      env
    );
    assert.equal(rAliceDel.status, 200);
  } finally {
    fs.rmSync(tmpOut, { force: true });
  }
});
