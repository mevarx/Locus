import test from "node:test";
import assert from "node:assert/strict";
import { spawn, execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import os from "node:os";
import { fileURLToPath } from "node:url";
import {
  generateClientIdentity,
  ed25519PubToX25519,
  connectNoiseWS,
  bytesToHex,
} from "../src/client/noise-client.js";

const here = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(here, "..", "..");
const locusBin = path.join(repoRoot, "bin", process.platform === "win32" ? "locus.exe" : "locus");

function sleep(ms) {
  return new Promise((r) => setTimeout(r, ms));
}

test("Ed25519 -> X25519 conversion matches Go daemon vector exactly", async () => {
  const seed = new Uint8Array(32);
  for (let i = 0; i < 32; i++) seed[i] = i + 1;
  const id = await generateClientIdentity(seed);
  const converted = ed25519PubToX25519(id.edPub);
  assert.equal(bytesToHex(converted), bytesToHex(id.xPub));

  // Verify against Go's TestEd25519ToX25519ConversionMatchesSeedDerivation output.
  const goOut = execFileSync(
    "go",
    ["test", "-v", "./internal/transport", "-run", "TestEd25519ToX25519ConversionMatchesSeedDerivation"],
    { cwd: path.join(repoRoot, "daemon"), encoding: "utf8" }
  );
  const m = /VECTOR ed_pub=([0-9a-f]+) x_pub=([0-9a-f]+) x_priv=([0-9a-f]+)/.exec(goOut);
  assert.ok(m, `Expected Go vector output, got: ${goOut}`);
  assert.equal(bytesToHex(id.edPub), m[1], "ed_pub mismatch vs Go");
  assert.equal(bytesToHex(converted), m[2], "x_pub mismatch vs Go");
  assert.equal(bytesToHex(id.xPriv), m[3], "x_priv mismatch vs Go");
});

test("Browser Noise_IK client handshakes, syncs, reads daemon.status, reconnects, and respects revoke", async () => {
  // Rebuild latest Go binary first so daemon.status handler is included.
  execFileSync("go", ["build", "-o", locusBin, "./cmd/locus"], {
    cwd: path.join(repoRoot, "daemon"),
  });

  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "locus-noise-interop-"));
  const dbPath = path.join(tmpDir, "locus.db");
  const sockPath = path.join(tmpDir, "locusd.sock");
  const port = 18791;
  const wssUrl = `ws://127.0.0.1:${port}/v1/ws`;

  const daemon = spawn(
    locusBin,
    ["serve", "--listen", `127.0.0.1:${port}`, "--db", dbPath, "--socket", sockPath],
    { stdio: "ignore", env: { ...process.env, LOCUS_DATA_DIR: tmpDir } }
  );

  try {
    // Wait for daemon HTTP ready.
    let up = false;
    for (let i = 0; i < 40; i++) {
      try {
        const res = await fetch(`http://127.0.0.1:${port}/readyz`);
        if (res.ok) {
          up = true;
          break;
        }
      } catch { /* retry */ }
      await sleep(150);
    }
    assert.ok(up, "Temporary locusd failed to start");

    const pairOut = execFileSync(
      locusBin,
      ["pair", "--db", dbPath, "--transport", wssUrl],
      { encoding: "utf8", env: { ...process.env, LOCUS_DATA_DIR: tmpDir } }
    );
    const qr = JSON.parse(pairOut);

    const clientIdentity = await generateClientIdentity();

    // 1. Initial pairing handshake with pair_token.
    const frames1 = [];
    const c1 = await connectNoiseWS({
      wssUrl,
      vmPubkeyBase64: qr.vm_pubkey,
      clientIdentity,
      deviceName: "Hub Interop Test",
      pairToken: qr.pair_token,
      onEnvelope: (env) => frames1.push(env),
    });
    const info1 = await c1.ready;
    assert.ok(info1.device_id, "Expected non-empty device_id");
    assert.equal(c1.send("sync.request", { last_seen_seq: 0, thread_id: "default" }), true);
    assert.equal(c1.send("daemon.status", {}), true);

    for (let i = 0; i < 30 && frames1.length < 2; i++) await sleep(100);
    const catchup = frames1.find((f) => f.kind === "sync.catchup");
    const status = frames1.find((f) => f.kind === "daemon.status");
    assert.ok(catchup, `Expected sync.catchup, got ${JSON.stringify(frames1)}`);
    assert.ok(status, `Expected daemon.status, got ${JSON.stringify(frames1)}`);
    assert.equal(status.seq, 0, "daemon.status must be ephemeral seq=0");
    assert.equal(status.payload.protocol, "locus.v1");
    assert.equal(status.payload.readyz, "ready");
    assert.equal("api_key" in status.payload, false);
    c1.close();
    await sleep(150);

    // 2. Reconnect using saved Ed25519 key WITHOUT pair_token.
    const frames2 = [];
    const c2 = await connectNoiseWS({
      wssUrl,
      vmPubkeyBase64: qr.vm_pubkey,
      clientIdentity,
      deviceName: "Hub Interop Test",
      pairToken: "",
      onEnvelope: (env) => frames2.push(env),
    });
    const info2 = await c2.ready;
    assert.equal(info2.device_id, info1.device_id);
    c2.send("daemon.status", {});
    for (let i = 0; i < 30 && frames2.length < 1; i++) await sleep(100);
    assert.equal(frames2[0]?.kind, "daemon.status");
    c2.close();
    await sleep(150);

    // 3. Revoke device and confirm reconnect fails.
    execFileSync(locusBin, ["devices", "revoke", info1.device_id, "--db", dbPath], {
      env: { ...process.env, LOCUS_DATA_DIR: tmpDir },
    });
    let rejected = false;
    try {
      const c3 = await connectNoiseWS({
        wssUrl,
        vmPubkeyBase64: qr.vm_pubkey,
        clientIdentity,
        deviceName: "Hub Interop Test",
        pairToken: "",
      });
      await c3.ready;
      c3.close();
    } catch {
      rejected = true;
    }
    assert.equal(rejected, true, "Revoked device must be rejected");
  } finally {
    daemon.kill("SIGKILL");
    await sleep(250);
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});
