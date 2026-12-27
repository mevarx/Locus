// Pure-JS/WebCrypto Noise_IK_25519_ChaChaPoly_SHA256 browser & Node client.
// Matches daemon/internal/transport/noise.go and ws.go byte-for-byte.
// Uses audited @noble/curves (Ed25519/X25519) + @noble/ciphers (ChaCha20-Poly1305)
// and standard WebCrypto SHA-256 / SHA-512 / HMAC-SHA256.

import { x25519, ed25519 } from "@noble/curves/ed25519";
import { chacha20poly1305 } from "@noble/ciphers/chacha";

export const NOISE_PROTOCOL_NAME = "Noise_IK_25519_ChaChaPoly_SHA256";

const CURVE_P = (1n << 255n) - 19n;
const encoder = new TextEncoder();
const decoder = new TextDecoder();

export function bytesToBase64(bytes) {
  if (typeof Buffer !== "undefined") {
    return Buffer.from(bytes).toString("base64");
  }
  let s = "";
  for (let i = 0; i < bytes.length; i++) s += String.fromCharCode(bytes[i]);
  return btoa(s);
}

export function base64ToBytes(b64) {
  if (typeof Buffer !== "undefined") {
    return new Uint8Array(Buffer.from(b64.trim(), "base64"));
  }
  const bin = atob(b64.trim());
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

export function bytesToHex(bytes) {
  return Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("");
}

function concatBytes(...arrays) {
  const total = arrays.reduce((sum, a) => sum + a.length, 0);
  const out = new Uint8Array(total);
  let off = 0;
  for (const a of arrays) {
    out.set(a, off);
    off += a.length;
  }
  return out;
}

function mod(a, p) {
  const r = a % p;
  return r >= 0n ? r : r + p;
}

function modPow(base, exp, modulus) {
  let result = 1n;
  let b = mod(base, modulus);
  let e = exp;
  while (e > 0n) {
    if (e & 1n) result = (result * b) % modulus;
    e >>= 1n;
    b = (b * b) % modulus;
  }
  return result;
}

async function sha256(data) {
  const buf = await globalThis.crypto.subtle.digest("SHA-256", data);
  return new Uint8Array(buf);
}

async function sha512(data) {
  const buf = await globalThis.crypto.subtle.digest("SHA-512", data);
  return new Uint8Array(buf);
}

async function hmacSha256(key, data) {
  const rawKey = key.length > 0 ? key : new Uint8Array([0]);
  const cryptoKey = await globalThis.crypto.subtle.importKey(
    "raw",
    rawKey,
    { name: "HMAC", hash: "SHA-256" },
    false,
    ["sign"]
  );
  const sig = await globalThis.crypto.subtle.sign("HMAC", cryptoKey, data);
  return new Uint8Array(sig);
}

async function hkdf2(chainingKey, ikm) {
  const temp = await hmacSha256(chainingKey, ikm || new Uint8Array(0));
  const out1 = await hmacSha256(temp, new Uint8Array([0x01]));
  const out2 = await hmacSha256(temp, concatBytes(out1, new Uint8Array([0x02])));
  return [out1, out2];
}

// Ed25519 seed (32B) -> clamped X25519 scalar (RFC 8032 / RFC 7748), matching noise.go.
export async function ed25519SeedToX25519(seed) {
  const h = await sha512(seed);
  const out = h.slice(0, 32);
  out[0] &= 248;
  out[31] &= 127;
  out[31] |= 64;
  return out;
}

// Ed25519 public key (32B LE) -> Curve25519 Montgomery u-coordinate (32B LE):
// u = (1 + y) * (1 - y)^(-1) mod (2^255 - 19). Matches noise.go Ed25519PubToX25519.
export function ed25519PubToX25519(edPub) {
  if (!(edPub instanceof Uint8Array) || edPub.length !== 32) {
    throw new Error("Invalid Ed25519 public key length");
  }
  const masked = edPub.slice();
  masked[31] &= 0x7f;
  let y = 0n;
  for (let i = 31; i >= 0; i--) {
    y = (y << 8n) | BigInt(masked[i]);
  }
  const num = mod(1n + y, CURVE_P);
  const den = mod(1n - y, CURVE_P);
  if (den === 0n) throw new Error("Degenerate Ed25519 public key (y == 1)");
  const denInv = modPow(den, CURVE_P - 2n, CURVE_P);
  let u = mod(num * denInv, CURVE_P);
  const out = new Uint8Array(32);
  for (let i = 0; i < 32; i++) {
    out[i] = Number(u & 0xffn);
    u >>= 8n;
  }
  return out;
}

export async function generateClientIdentity(seedOverride) {
  const seed = seedOverride ? seedOverride.slice() : ed25519.utils.randomPrivateKey();
  const edPub = ed25519.getPublicKey(seed);
  const xPriv = await ed25519SeedToX25519(seed);
  const xPub = x25519.getPublicKey(xPriv);
  return {
    seed,
    edPub,
    edPubBase64: bytesToBase64(edPub),
    xPriv,
    xPub,
  };
}

function generateX25519Keypair() {
  const priv = new Uint8Array(32);
  globalThis.crypto.getRandomValues(priv);
  priv[0] &= 248;
  priv[31] &= 127;
  priv[31] |= 64;
  const pub = x25519.getPublicKey(priv);
  return { priv, pub };
}

function noiseNonce(counter) {
  const nonce = new Uint8Array(12);
  let n = BigInt(counter);
  for (let i = 4; i < 12; i++) {
    nonce[i] = Number(n & 0xffn);
    n >>= 8n;
  }
  return nonce;
}

class CipherState {
  constructor(key = null) {
    this.key = key;
    this.nonce = 0n;
  }
  encrypt(ad, plaintext) {
    if (!this.key) return plaintext.slice();
    const cipher = chacha20poly1305(this.key, noiseNonce(this.nonce), ad || new Uint8Array(0));
    const ct = cipher.encrypt(plaintext);
    this.nonce += 1n;
    return ct;
  }
  decrypt(ad, ciphertext) {
    if (!this.key) return ciphertext.slice();
    const cipher = chacha20poly1305(this.key, noiseNonce(this.nonce), ad || new Uint8Array(0));
    const pt = cipher.decrypt(ciphertext);
    this.nonce += 1n;
    return pt;
  }
}

class SymmetricState {
  constructor(ck, h) {
    this.ck = ck;
    this.h = h;
    this.cipher = new CipherState(null);
  }
  static async create(protocolName) {
    const raw = encoder.encode(protocolName);
    let h = new Uint8Array(32);
    if (raw.length <= 32) {
      h.set(raw);
    } else {
      h = await sha256(raw);
    }
    return new SymmetricState(h.slice(), h.slice());
  }
  async mixHash(data) {
    this.h = await sha256(concatBytes(this.h, data || new Uint8Array(0)));
  }
  async mixKey(ikm) {
    const [ck, k] = await hkdf2(this.ck, ikm);
    this.ck = ck;
    this.cipher = new CipherState(k);
  }
  async encryptAndHash(plaintext) {
    const ct = this.cipher.encrypt(this.h, plaintext);
    await this.mixHash(ct);
    return ct;
  }
  async decryptAndHash(ciphertext) {
    const pt = this.cipher.decrypt(this.h, ciphertext);
    await this.mixHash(ciphertext);
    return pt;
  }
  async split() {
    const [k1, k2] = await hkdf2(this.ck, new Uint8Array(0));
    return [new CipherState(k1), new CipherState(k2)];
  }
}

export class NoiseInitiator {
  constructor(ss, clientPriv, clientPub, serverXPub) {
    this.ss = ss;
    this.sPriv = clientPriv;
    this.sPub = clientPub;
    this.rsPub = serverXPub;
    this.ePriv = null;
  }
  static async create(clientPriv, clientPub, serverXPub) {
    const ss = await SymmetricState.create(NOISE_PROTOCOL_NAME);
    await ss.mixHash(new Uint8Array(0));
    await ss.mixHash(serverXPub);
    return new NoiseInitiator(ss, clientPriv, clientPub, serverXPub);
  }
  async writeMessage1(payloadBytes) {
    const e = generateX25519Keypair();
    this.ePriv = e.priv;
    await this.ss.mixHash(e.pub);

    const es = x25519.getSharedSecret(e.priv, this.rsPub);
    await this.ss.mixKey(es);

    const encS = await this.ss.encryptAndHash(this.sPub);

    const ssVal = x25519.getSharedSecret(this.sPriv, this.rsPub);
    await this.ss.mixKey(ssVal);

    const encPayload = await this.ss.encryptAndHash(payloadBytes);
    return concatBytes(e.pub, encS, encPayload);
  }
  async readMessage2(msg) {
    if (msg.length < 48) throw new Error("Noise message 2 too short");
    const rePub = msg.slice(0, 32);
    await this.ss.mixHash(rePub);

    const ee = x25519.getSharedSecret(this.ePriv, rePub);
    await this.ss.mixKey(ee);

    const se = x25519.getSharedSecret(this.sPriv, rePub);
    await this.ss.mixKey(se);

    const payload = await this.ss.decryptAndHash(msg.slice(32));
    const [send, recv] = await this.ss.split();
    return {
      payload,
      session: {
        encryptFrame: (pt) => send.encrypt(null, pt),
        decryptFrame: (ct) => recv.decrypt(null, ct),
      },
    };
  }
}

export async function connectNoiseWS({
  wssUrl,
  vmPubkeyBase64,
  clientIdentity,
  deviceName = "Locus Hub",
  pairToken = "",
  WebSocketImpl = globalThis.WebSocket,
  onEnvelope,
  onOpen,
  onClose,
  onError,
}) {
  const vmEdBytes = base64ToBytes(vmPubkeyBase64);
  const vmXPub = ed25519PubToX25519(vmEdBytes);
  const initiator = await NoiseInitiator.create(
    clientIdentity.xPriv,
    clientIdentity.xPub,
    vmXPub
  );

  const socket = new WebSocketImpl(wssUrl);
  socket.binaryType = "arraybuffer";

  let session = null;
  let closed = false;
  let handshakeDone = false;

  const ready = new Promise((resolve, reject) => {
    socket.addEventListener("open", async () => {
      try {
        const hsPayload = encoder.encode(
          JSON.stringify({
            device_name: deviceName,
            ed25519_pubkey: clientIdentity.edPubBase64,
            ...(pairToken ? { pair_token: pairToken } : {}),
          })
        );
        const msg1 = await initiator.writeMessage1(hsPayload);
        socket.send(msg1);
      } catch (err) {
        reject(err);
        try { socket.close(); } catch { /* ignore */ }
      }
    });

    socket.addEventListener("message", async (ev) => {
      try {
        const raw =
          ev.data instanceof ArrayBuffer
            ? new Uint8Array(ev.data)
            : typeof Buffer !== "undefined" && Buffer.isBuffer(ev.data)
            ? new Uint8Array(ev.data)
            : new Uint8Array(ev.data.buffer || ev.data);

        if (!handshakeDone) {
          const { payload, session: sess } = await initiator.readMessage2(raw);
          const resp = JSON.parse(decoder.decode(payload));
          if (!resp.ok) {
            throw new Error(resp.error || "Noise handshake rejected");
          }
          session = sess;
          handshakeDone = true;
          const info = { device_id: resp.device_id || "", vm_pubkey: resp.vm_pubkey || "" };
          resolve(info);
          if (onOpen) onOpen(info);
          return;
        }

        const plain = session.decryptFrame(raw);
        const env = JSON.parse(decoder.decode(plain));
        if (onEnvelope) onEnvelope(env);
      } catch (err) {
        if (!handshakeDone) {
          reject(err);
        } else if (onError) {
          onError(err);
        }
        try { socket.close(); } catch { /* ignore */ }
      }
    });

    socket.addEventListener("close", (ev) => {
      closed = true;
      if (!handshakeDone) {
        reject(new Error(ev?.reason || `WebSocket closed (${ev?.code || 0})`));
      }
      if (onClose) onClose(ev);
    });

    socket.addEventListener("error", (ev) => {
      if (!handshakeDone) {
        reject(new Error("Unable to connect to daemon /v1/ws"));
      }
      if (onError) onError(ev);
    });
  });

  return {
    ready,
    isOpen: () => !closed && handshakeDone && socket.readyState === 1,
    send: (kind, payload = {}) => {
      if (closed || !handshakeDone || !session || socket.readyState !== 1) return false;
      const plain = encoder.encode(JSON.stringify({ kind, payload }));
      const ct = session.encryptFrame(plain);
      socket.send(ct);
      return true;
    },
    close: () => {
      closed = true;
      try { socket.close(); } catch { /* ignore */ }
    },
  };
}
