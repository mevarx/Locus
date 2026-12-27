// Locus Hub Cloudflare Worker entrypoint.
// Serves zero-knowledge auth + daemon registry APIs and static AMOLED Control Room assets.

import {
  type HubEnv,
  handleGitHubLogin,
  handleGitHubCallback,
  handleLogout,
  resolveHubSession,
  jsonResponse,
} from "./auth";
import {
  handleListDaemons,
  handleCreateDaemon,
  handlePatchDaemon,
  handleDeleteDaemon,
} from "./daemons";

function withSecurityHeaders(res: Response): Response {
  const headers = new Headers(res.headers);
  headers.set(
    "Content-Security-Policy",
    [
      "default-src 'self'",
      "script-src 'self'",
      "style-src 'self'",
      "img-src 'self' data: https://avatars.githubusercontent.com",
      "connect-src 'self' wss: ws:",
      "object-src 'none'",
      "base-uri 'none'",
      "frame-ancestors 'none'",
      "form-action 'self'",
    ].join("; ")
  );
  headers.set("X-Frame-Options", "DENY");
  headers.set("X-Content-Type-Options", "nosniff");
  headers.set("Referrer-Policy", "strict-origin-when-cross-origin");
  headers.set("Cross-Origin-Opener-Policy", "same-origin-allow-popups");
  headers.set("Permissions-Policy", "camera=(), geolocation=(), microphone=()");
  return new Response(res.body, {
    status: res.status,
    statusText: res.statusText,
    headers,
  });
}

export default {
  async fetch(req: Request, env: HubEnv): Promise<Response> {
    const url = new URL(req.url);
    const { pathname } = url;

    if (pathname.startsWith("/api/hub/")) {
      try {
        // Public auth endpoints
        if (pathname === "/api/hub/auth/github" && req.method === "GET") {
          return withSecurityHeaders(await handleGitHubLogin(req, env));
        }
        if (pathname === "/api/hub/auth/callback" && req.method === "GET") {
          return withSecurityHeaders(await handleGitHubCallback(req, env));
        }
        if (pathname === "/api/hub/auth/logout" && req.method === "POST") {
          return withSecurityHeaders(await handleLogout(req, env));
        }
        if (pathname === "/api/hub/me" && req.method === "GET") {
          const user = await resolveHubSession(req, env);
          if (!user) return withSecurityHeaders(jsonResponse({ authenticated: false }));
          return withSecurityHeaders(jsonResponse({ authenticated: true, user }));
        }

        // Protected daemon registry endpoints
        const user = await resolveHubSession(req, env);
        if (!user) {
          return withSecurityHeaders(jsonResponse({ error: "Unauthorized" }, 401));
        }

        if (pathname === "/api/hub/daemons") {
          if (req.method === "GET") return withSecurityHeaders(await handleListDaemons(user, env));
          if (req.method === "POST") return withSecurityHeaders(await handleCreateDaemon(req, user, env));
          return withSecurityHeaders(jsonResponse({ error: "Method not allowed" }, 405));
        }

        const match = /^\/api\/hub\/daemons\/([a-zA-Z0-9-]+)$/.exec(pathname);
        if (match) {
          const daemonId = match[1];
          if (req.method === "PATCH") return withSecurityHeaders(await handlePatchDaemon(req, user, env, daemonId));
          if (req.method === "DELETE") return withSecurityHeaders(await handleDeleteDaemon(req, user, env, daemonId));
          return withSecurityHeaders(jsonResponse({ error: "Method not allowed" }, 405));
        }

        return withSecurityHeaders(jsonResponse({ error: "Not found" }, 404));
      } catch (err) {
        console.error(
          JSON.stringify({
            level: "error",
            path: pathname,
            method: req.method,
            error: err instanceof Error ? err.message : String(err),
          })
        );
        return withSecurityHeaders(jsonResponse({ error: "Internal server error" }, 500));
      }
    }

    const assetRes = await env.ASSETS.fetch(req);
    return withSecurityHeaders(assetRes);
  },
} satisfies ExportedHandler<HubEnv>;
