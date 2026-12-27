# Locus Hub (`hub/`)

Optional **zero-knowledge universal frontend** for Locus (`locus.v1`), deployed on **Cloudflare Workers + D1**.

Users sign in with GitHub OAuth (or click **Connect directly without Hub account**), register multiple `locusd` endpoints (`wss://<host>/v1/ws` + `vm_pubkey`), and connect **directly from their browser to each daemon over `Noise_IK_25519_ChaChaPoly_SHA256` E2EE**.

## Zero-Knowledge Boundary

| Stored in Hub D1 | Stays ONLY on User's `locusd` VM |
| :--- | :--- |
| GitHub user profile (`id`, `login`, `avatar_url`) | `LLM_API_KEY`, `vault.enc`, OAuth tokens |
| SHA-256 hashed Hub session tokens | `locus.db`, prompts, tool calls, approvals, event log |
| Daemon metadata (`label`, `wss_url`, `vm_pubkey`) | Client Ed25519 keys (stored locally in browser IndexedDB) |

`POST /api/hub/daemons` explicitly rejects any payload containing `pair_token`, `ed25519_privkey`, `private_key`, `api_key`, `llm_api_key`, `secret`, or `token`.

## Local Development & Testing

```bash
cd hub
npm install
npm run build:client   # syncs ../daemon/internal/webui/static/ -> public/ and bundles hub-boot.js
npm test               # Noise_IK Go<->JS interop + Worker API security tests
```

## Deploying to Cloudflare Workers + D1

1. **Create D1 database and apply migration:**
   ```bash
   npx wrangler d1 create locus-hub
   # Copy the returned database_id into hub/wrangler.jsonc
   npx wrangler d1 migrations apply locus-hub --remote
   ```
2. **Create a GitHub OAuth App:**
   - Homepage URL: `https://<your-hub-domain>`
   - Authorization callback URL: `https://<your-hub-domain>/api/hub/auth/callback`
3. **Set Wrangler secrets (never commit these):**
   ```bash
   npx wrangler secret put GITHUB_CLIENT_ID
   npx wrangler secret put GITHUB_CLIENT_SECRET
   ```
4. **Deploy:**
   ```bash
   npm run deploy
   ```
