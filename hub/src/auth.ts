// Locus Hub GitHub OAuth (state + PKCE) and D1 session management.
// Session tokens are opaque 32-byte random values; ONLY their SHA-256 hash is stored in D1.

export interface HubEnv {
  DB: D1Database;
  ASSETS: Fetcher;
  HUB_ENV?: string;
  GITHUB_CLIENT_ID?: string;
  GITHUB_CLIENT_SECRET?: string;
}

export interface HubUser {
  id: string;
  github_id: string;
  login: string;
  avatar_url: string | null;
}

const SESSION_COOKIE = "__Host-locus_hub_session";
const SESSION_COOKIE_DEV = "locus_hub_session";
const OAUTH_STATE_COOKIE = "locus_hub_oauth";
const SESSION_TTL_SEC = 30 * 24 * 60 * 60;

function toBase64Url(bytes: Uint8Array): string {
  let bin = "";
  for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
  return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

function randomToken(byteLen = 32): string {
  const buf = new Uint8Array(byteLen);
  crypto.getRandomValues(buf);
  return toBase64Url(buf);
}

export async function sha256Hex(input: string): Promise<string> {
  const data = new TextEncoder().encode(input);
  const digest = await crypto.subtle.digest("SHA-256", data);
  return Array.from(new Uint8Array(digest), (b) => b.toString(16).padStart(2, "0")).join("");
}

async function pkceChallenge(verifier: string): Promise<string> {
  const data = new TextEncoder().encode(verifier);
  const digest = await crypto.subtle.digest("SHA-256", data);
  return toBase64Url(new Uint8Array(digest));
}

function constantTimeEqual(a: string, b: string): boolean {
  if (a.length !== b.length) return false;
  let diff = 0;
  for (let i = 0; i < a.length; i++) {
    diff |= a.charCodeAt(i) ^ b.charCodeAt(i);
  }
  return diff === 0;
}

export function isHTTPS(req: Request): boolean {
  const url = new URL(req.url);
  if (url.protocol === "https:") return true;
  return req.headers.get("X-Forwarded-Proto")?.toLowerCase() === "https";
}

function parseCookies(req: Request): Record<string, string> {
  const header = req.headers.get("Cookie") || "";
  const out: Record<string, string> = {};
  for (const part of header.split(";")) {
    const idx = part.indexOf("=");
    if (idx <= 0) continue;
    const k = part.slice(0, idx).trim();
    const v = part.slice(idx + 1).trim();
    if (k) out[k] = decodeURIComponent(v);
  }
  return out;
}

export function isSameOrigin(req: Request): boolean {
  const origin = req.headers.get("Origin");
  if (!origin) return true;
  try {
    return new URL(origin).host === new URL(req.url).host;
  } catch {
    return false;
  }
}

export function jsonResponse(body: unknown, status = 200, extraHeaders?: HeadersInit): Response {
  const headers = new Headers(extraHeaders);
  headers.set("Content-Type", "application/json; charset=utf-8");
  headers.set("Cache-Control", "no-store");
  return new Response(JSON.stringify(body), { status, headers });
}

export async function resolveHubSession(req: Request, env: HubEnv): Promise<HubUser | null> {
  const cookies = parseCookies(req);
  const raw = cookies[SESSION_COOKIE] || cookies[SESSION_COOKIE_DEV] || "";
  if (!raw) return null;

  const tokenHash = await sha256Hex(raw);
  const now = Math.floor(Date.now() / 1000);
  const row = await env.DB.prepare(
    `SELECT u.id, u.github_id, u.login, u.avatar_url, s.expires_at
     FROM sessions s
     JOIN users u ON u.id = s.user_id
     WHERE s.token_hash = ?1`
  )
    .bind(tokenHash)
    .first<HubUser & { expires_at: number }>();

  if (!row || row.expires_at < now) {
    if (row) {
      await env.DB.prepare(`DELETE FROM sessions WHERE token_hash = ?1`).bind(tokenHash).run();
    }
    return null;
  }
  return {
    id: row.id,
    github_id: row.github_id,
    login: row.login,
    avatar_url: row.avatar_url,
  };
}

export async function handleGitHubLogin(req: Request, env: HubEnv): Promise<Response> {
  if (!env.GITHUB_CLIENT_ID) {
    return jsonResponse({ error: "GitHub OAuth not configured on this Hub" }, 503);
  }
  const url = new URL(req.url);
  const state = randomToken(16);
  const verifier = randomToken(32);
  const challenge = await pkceChallenge(verifier);
  const callbackUrl = `${url.origin}/api/hub/auth/callback`;

  const ghUrl = new URL("https://github.com/login/oauth/authorize");
  ghUrl.searchParams.set("client_id", env.GITHUB_CLIENT_ID);
  ghUrl.searchParams.set("redirect_uri", callbackUrl);
  ghUrl.searchParams.set("scope", "read:user");
  ghUrl.searchParams.set("state", state);
  ghUrl.searchParams.set("code_challenge", challenge);
  ghUrl.searchParams.set("code_challenge_method", "S256");

  const secure = isHTTPS(req) ? "; Secure" : "";
  const cookieVal = encodeURIComponent(`${state}.${verifier}`);
  return new Response(null, {
    status: 302,
    headers: {
      Location: ghUrl.toString(),
      "Set-Cookie": `${OAUTH_STATE_COOKIE}=${cookieVal}; Path=/api/hub/auth/callback; HttpOnly; SameSite=Lax; Max-Age=600${secure}`,
    },
  });
}

export async function handleGitHubCallback(req: Request, env: HubEnv): Promise<Response> {
  if (!env.GITHUB_CLIENT_ID || !env.GITHUB_CLIENT_SECRET) {
    return jsonResponse({ error: "GitHub OAuth not configured" }, 503);
  }
  const url = new URL(req.url);
  const code = url.searchParams.get("code") || "";
  const returnedState = url.searchParams.get("state") || "";
  const cookies = parseCookies(req);
  const oauthCookie = cookies[OAUTH_STATE_COOKIE] || "";
  const [expectedState, verifier] = oauthCookie.split(".");

  if (!code || !returnedState || !expectedState || !verifier || !constantTimeEqual(returnedState, expectedState)) {
    return jsonResponse({ error: "Invalid OAuth state" }, 400);
  }

  const tokenRes = await fetch("https://github.com/login/oauth/access_token", {
    method: "POST",
    headers: {
      Accept: "application/json",
      "Content-Type": "application/json",
    },
    body: JSON.stringify({
      client_id: env.GITHUB_CLIENT_ID,
      client_secret: env.GITHUB_CLIENT_SECRET,
      code,
      code_verifier: verifier,
      redirect_uri: `${url.origin}/api/hub/auth/callback`,
    }),
  });
  if (!tokenRes.ok) {
    return jsonResponse({ error: "OAuth token exchange failed" }, 502);
  }
  const tokenData = (await tokenRes.json()) as { access_token?: string };
  if (!tokenData.access_token) {
    return jsonResponse({ error: "Missing OAuth access token" }, 502);
  }

  const userRes = await fetch("https://api.github.com/user", {
    headers: {
      Authorization: `Bearer ${tokenData.access_token}`,
      "User-Agent": "Locus-Hub",
      Accept: "application/vnd.github+json",
    },
  });
  if (!userRes.ok) {
    return jsonResponse({ error: "Failed to read GitHub profile" }, 502);
  }
  const ghUser = (await userRes.json()) as { id: number; login: string; avatar_url?: string };
  const githubId = String(ghUser.id);
  const now = Math.floor(Date.now() / 1000);

  let userRow = await env.DB.prepare(`SELECT id FROM users WHERE github_id = ?1`)
    .bind(githubId)
    .first<{ id: string }>();

  const userId = userRow?.id || crypto.randomUUID();
  if (!userRow) {
    await env.DB.prepare(
      `INSERT INTO users (id, github_id, login, avatar_url, created_at) VALUES (?1, ?2, ?3, ?4, ?5)`
    )
      .bind(userId, githubId, ghUser.login, ghUser.avatar_url || null, now)
      .run();
  } else {
    await env.DB.prepare(`UPDATE users SET login = ?1, avatar_url = ?2 WHERE id = ?3`)
      .bind(ghUser.login, ghUser.avatar_url || null, userId)
      .run();
  }

  const rawSession = randomToken(32);
  const tokenHash = await sha256Hex(rawSession);
  await env.DB.prepare(
    `INSERT INTO sessions (token_hash, user_id, expires_at, created_at) VALUES (?1, ?2, ?3, ?4)`
  )
    .bind(tokenHash, userId, now + SESSION_TTL_SEC, now)
    .run();

  const secure = isHTTPS(req);
  const cookieName = secure ? SESSION_COOKIE : SESSION_COOKIE_DEV;
  const headers = new Headers({ Location: "/" });
  headers.append(
    "Set-Cookie",
    `${cookieName}=${rawSession}; Path=/; HttpOnly; SameSite=Lax; Max-Age=${SESSION_TTL_SEC}${secure ? "; Secure" : ""}`
  );
  headers.append(
    "Set-Cookie",
    `${OAUTH_STATE_COOKIE}=; Path=/api/hub/auth/callback; HttpOnly; SameSite=Lax; Max-Age=0${secure ? "; Secure" : ""}`
  );
  return new Response(null, { status: 302, headers });
}

export async function handleLogout(req: Request, env: HubEnv): Promise<Response> {
  if (!isSameOrigin(req)) {
    return jsonResponse({ error: "Forbidden origin" }, 403);
  }
  const cookies = parseCookies(req);
  const raw = cookies[SESSION_COOKIE] || cookies[SESSION_COOKIE_DEV] || "";
  if (raw) {
    const tokenHash = await sha256Hex(raw);
    await env.DB.prepare(`DELETE FROM sessions WHERE token_hash = ?1`).bind(tokenHash).run();
  }
  const headers = new Headers();
  headers.append("Set-Cookie", `${SESSION_COOKIE}=; Path=/; HttpOnly; Secure; SameSite=Lax; Max-Age=0`);
  headers.append("Set-Cookie", `${SESSION_COOKIE_DEV}=; Path=/; HttpOnly; SameSite=Lax; Max-Age=0`);
  headers.set("Clear-Site-Data", `"cookies", "storage", "cache"`);
  return jsonResponse({ ok: true }, 200, headers);
}
