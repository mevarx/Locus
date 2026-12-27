// Zero-knowledge daemon registry API (/api/hub/daemons).
// Stores ONLY {label, wss_url, vm_pubkey}. Explicitly rejects any secret fields.

import type { HubEnv, HubUser } from "./auth";
import { jsonResponse, isSameOrigin } from "./auth";

const FORBIDDEN_SECRET_FIELDS = new Set([
  "pair_token",
  "ed25519_privkey",
  "private_key",
  "api_key",
  "llm_api_key",
  "secret",
  "token",
]);

export interface DaemonRow {
  id: string;
  user_id: string;
  label: string;
  wss_url: string;
  vm_pubkey: string;
  created_at: number;
  last_connected_at: number | null;
}

export function validateWssUrl(raw: string): string | null {
  try {
    const u = new URL(raw.trim());
    const isLocalDev = u.protocol === "ws:" && (u.hostname === "127.0.0.1" || u.hostname === "localhost");
    if (u.protocol !== "wss:" && !isLocalDev) return null;
    if (!u.pathname.endsWith("/v1/ws")) return null;
    return u.toString();
  } catch {
    return null;
  }
}

export function validatePubkeyBase64(raw: string): string | null {
  try {
    const s = raw.trim();
    const bin = atob(s);
    if (bin.length !== 32) return null;
    return s;
  } catch {
    return null;
  }
}

export function hasForbiddenSecretField(body: Record<string, unknown>): string | null {
  for (const key of Object.keys(body)) {
    if (FORBIDDEN_SECRET_FIELDS.has(key.toLowerCase())) {
      return key;
    }
  }
  return null;
}

export async function handleListDaemons(user: HubUser, env: HubEnv): Promise<Response> {
  const { results } = await env.DB.prepare(
    `SELECT id, label, wss_url, vm_pubkey, created_at, last_connected_at
     FROM daemons WHERE user_id = ?1 ORDER BY created_at ASC`
  )
    .bind(user.id)
    .all<Omit<DaemonRow, "user_id">>();
  return jsonResponse({ daemons: results || [] });
}

export async function handleCreateDaemon(req: Request, user: HubUser, env: HubEnv): Promise<Response> {
  if (!isSameOrigin(req)) return jsonResponse({ error: "Forbidden origin" }, 403);
  let body: Record<string, unknown>;
  try {
    body = (await req.json()) as Record<string, unknown>;
  } catch {
    return jsonResponse({ error: "Invalid JSON body" }, 400);
  }
  if (!body || typeof body !== "object") {
    return jsonResponse({ error: "Invalid JSON object" }, 400);
  }

  const forbidden = hasForbiddenSecretField(body);
  if (forbidden) {
    return jsonResponse(
      { error: `Refused secret field "${forbidden}": Hub is zero-knowledge and stores metadata only.` },
      400
    );
  }

  const label = String(body.label || "").trim().slice(0, 64);
  const wssUrl = validateWssUrl(String(body.wss_url || ""));
  const vmPubkey = validatePubkeyBase64(String(body.vm_pubkey || ""));

  if (!label) return jsonResponse({ error: "label is required" }, 400);
  if (!wssUrl) return jsonResponse({ error: "wss_url must be a valid wss://.../v1/ws URL" }, 400);
  if (!vmPubkey) return jsonResponse({ error: "vm_pubkey must be a 32-byte Base64 Ed25519 key" }, 400);

  const id = crypto.randomUUID();
  const now = Math.floor(Date.now() / 1000);
  await env.DB.prepare(
    `INSERT INTO daemons (id, user_id, label, wss_url, vm_pubkey, created_at)
     VALUES (?1, ?2, ?3, ?4, ?5, ?6)`
  )
    .bind(id, user.id, label, wssUrl, vmPubkey, now)
    .run();

  return jsonResponse(
    {
      daemon: {
        id,
        label,
        wss_url: wssUrl,
        vm_pubkey: vmPubkey,
        created_at: now,
        last_connected_at: null,
      },
    },
    201
  );
}

export async function handlePatchDaemon(
  req: Request,
  user: HubUser,
  env: HubEnv,
  daemonId: string
): Promise<Response> {
  if (!isSameOrigin(req)) return jsonResponse({ error: "Forbidden origin" }, 403);
  let body: Record<string, unknown>;
  try {
    body = (await req.json()) as Record<string, unknown>;
  } catch {
    return jsonResponse({ error: "Invalid JSON body" }, 400);
  }
  const forbidden = hasForbiddenSecretField(body);
  if (forbidden) {
    return jsonResponse({ error: `Refused secret field "${forbidden}"` }, 400);
  }

  const now = Math.floor(Date.now() / 1000);
  if (body.label !== undefined) {
    const label = String(body.label).trim().slice(0, 64);
    if (!label) return jsonResponse({ error: "label cannot be empty" }, 400);
    const res = await env.DB.prepare(`UPDATE daemons SET label = ?1 WHERE id = ?2 AND user_id = ?3`)
      .bind(label, daemonId, user.id)
      .run();
    if (!res.meta.changes) return jsonResponse({ error: "Daemon not found" }, 404);
  }
  if (body.touch) {
    const res = await env.DB.prepare(`UPDATE daemons SET last_connected_at = ?1 WHERE id = ?2 AND user_id = ?3`)
      .bind(now, daemonId, user.id)
      .run();
    if (!res.meta.changes) return jsonResponse({ error: "Daemon not found" }, 404);
  }
  return jsonResponse({ ok: true });
}

export async function handleDeleteDaemon(
  req: Request,
  user: HubUser,
  env: HubEnv,
  daemonId: string
): Promise<Response> {
  if (!isSameOrigin(req)) return jsonResponse({ error: "Forbidden origin" }, 403);
  const res = await env.DB.prepare(`DELETE FROM daemons WHERE id = ?1 AND user_id = ?2`)
    .bind(daemonId, user.id)
    .run();
  if (!res.meta.changes) return jsonResponse({ error: "Daemon not found" }, 404);
  return jsonResponse({ ok: true });
}
