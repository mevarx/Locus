package dev.locus.crypto

import org.bouncycastle.crypto.generators.Ed25519KeyPairGenerator
import org.bouncycastle.crypto.modes.ChaCha20Poly1305
import org.bouncycastle.crypto.params.AEADParameters
import org.bouncycastle.crypto.params.Ed25519KeyGenerationParameters
import org.bouncycastle.crypto.params.Ed25519PrivateKeyParameters
import org.bouncycastle.crypto.params.Ed25519PublicKeyParameters
import org.bouncycastle.crypto.params.KeyParameter
import org.bouncycastle.crypto.params.X25519PrivateKeyParameters
import org.bouncycastle.crypto.params.X25519PublicKeyParameters
import java.math.BigInteger
import java.nio.ByteBuffer
import java.nio.ByteOrder
import java.security.MessageDigest
import java.security.SecureRandom
import java.util.Base64
import javax.crypto.Mac
import javax.crypto.spec.SecretKeySpec

/**
 * Pure-Kotlin implementation of Noise_IK_25519_ChaChaPoly_SHA256 matching
 * daemon/internal/transport/noise.go byte-for-byte.
 */
object NoiseIK {
    const val PROTOCOL_NAME = "Noise_IK_25519_ChaChaPoly_SHA256"
    private val CURVE_P: BigInteger = BigInteger.ONE.shiftLeft(255).subtract(BigInteger.valueOf(19))
    private val random = SecureRandom()

    data class DeviceIdentity(
        val ed25519Seed: ByteArray,
        val ed25519Pub: ByteArray,
        val x25519Priv: ByteArray,
        val x25519Pub: ByteArray,
    ) {
        fun pubkeyBase64(): String = Base64.getEncoder().encodeToString(ed25519Pub)
    }

    fun generateIdentity(): DeviceIdentity {
        val gen = Ed25519KeyPairGenerator()
        gen.init(Ed25519KeyGenerationParameters(random))
        val kp = gen.generateKeyPair()
        val priv = kp.private as Ed25519PrivateKeyParameters
        val pub = kp.public as Ed25519PublicKeyParameters
        return identityFromSeed(priv.encoded, pub.encoded)
    }

    fun identityFromSeed(seed: ByteArray, pubOverride: ByteArray? = null): DeviceIdentity {
        require(seed.size == 32) { "Ed25519 seed must be 32 bytes" }
        val edPub = pubOverride ?: Ed25519PrivateKeyParameters(seed, 0).generatePublicKey().encoded
        val xPriv = ed25519SeedToX25519(seed)
        val xPub = X25519PrivateKeyParameters(xPriv, 0).generatePublicKey().encoded
        return DeviceIdentity(seed.copyOf(), edPub.copyOf(), xPriv, xPub)
    }

    fun ed25519SeedToX25519(seed: ByteArray): ByteArray {
        val h = MessageDigest.getInstance("SHA-512").digest(seed)
        val out = h.copyOfRange(0, 32)
        out[0] = (out[0].toInt() and 248).toByte()
        out[31] = (out[31].toInt() and 127).toByte()
        out[31] = (out[31].toInt() or 64).toByte()
        return out
    }

    /**
     * Converts an Ed25519 public key to its Curve25519 Montgomery u-coordinate:
     * u = (1 + y) * (1 - y)^(-1) mod (2^255 - 19).
     */
    fun ed25519PubToX25519(edPub: ByteArray): ByteArray {
        require(edPub.size == 32) { "Invalid Ed25519 public key length" }
        val be = ByteArray(32)
        for (i in 0 until 32) {
            be[31 - i] = edPub[i]
        }
        be[0] = (be[0].toInt() and 0x7f).toByte()
        val y = BigInteger(1, be)
        val num = BigInteger.ONE.add(y).mod(CURVE_P)
        val den = BigInteger.ONE.subtract(y).mod(CURVE_P)
        val u = num.multiply(den.modInverse(CURVE_P)).mod(CURVE_P)

        val uBE = u.toByteArray()
        val out = ByteArray(32)
        var idx = 0
        for (i in uBE.indices.reversed()) {
            if (idx >= 32) break
            out[idx++] = uBE[i]
        }
        return out
    }

    private fun generateX25519Keypair(): Pair<ByteArray, ByteArray> {
        val priv = ByteArray(32)
        random.nextBytes(priv)
        priv[0] = (priv[0].toInt() and 248).toByte()
        priv[31] = (priv[31].toInt() and 127).toByte()
        priv[31] = (priv[31].toInt() or 64).toByte()
        val pub = X25519PrivateKeyParameters(priv, 0).generatePublicKey().encoded
        return priv to pub
    }

    private fun x25519DH(priv: ByteArray, pub: ByteArray): ByteArray {
        val out = ByteArray(32)
        X25519PrivateKeyParameters(priv, 0).generateSecret(X25519PublicKeyParameters(pub, 0), out, 0)
        return out
    }

    private fun hmacSha256(key: ByteArray, data: ByteArray): ByteArray {
        val mac = Mac.getInstance("HmacSHA256")
        mac.init(SecretKeySpec(key, "HmacSHA256"))
        return mac.doFinal(data)
    }

    private fun hkdf2(chainingKey: ByteArray, ikm: ByteArray): Pair<ByteArray, ByteArray> {
        val temp = hmacSha256(chainingKey, ikm)
        val out1 = hmacSha256(temp, byteArrayOf(0x01))
        val out2Input = ByteArray(out1.size + 1)
        System.arraycopy(out1, 0, out2Input, 0, out1.size)
        out2Input[out1.size] = 0x02
        val out2 = hmacSha256(temp, out2Input)
        return out1 to out2
    }

    private fun noiseNonce(n: Long): ByteArray {
        val buf = ByteBuffer.allocate(12).order(ByteOrder.LITTLE_ENDIAN)
        buf.putInt(0)
        buf.putLong(n)
        return buf.array()
    }

    private fun aeadSeal(key: ByteArray, nonce: ByteArray, ad: ByteArray?, pt: ByteArray): ByteArray {
        val c = ChaCha20Poly1305()
        c.init(true, AEADParameters(KeyParameter(key), 128, nonce, ad ?: ByteArray(0)))
        val out = ByteArray(c.getOutputSize(pt.size))
        var len = c.processBytes(pt, 0, pt.size, out, 0)
        len += c.doFinal(out, len)
        return if (len == out.size) out else out.copyOf(len)
    }

    private fun aeadOpen(key: ByteArray, nonce: ByteArray, ad: ByteArray?, ct: ByteArray): ByteArray {
        val c = ChaCha20Poly1305()
        c.init(false, AEADParameters(KeyParameter(key), 128, nonce, ad ?: ByteArray(0)))
        val out = ByteArray(c.getOutputSize(ct.size))
        var len = c.processBytes(ct, 0, ct.size, out, 0)
        len += c.doFinal(out, len)
        return if (len == out.size) out else out.copyOf(len)
    }

    class CipherState(private val key: ByteArray?) {
        private var nonce: Long = 0L

        @Synchronized
        fun encrypt(ad: ByteArray?, plaintext: ByteArray): ByteArray {
            val k = key ?: return plaintext.copyOf()
            val ct = aeadSeal(k, noiseNonce(nonce), ad, plaintext)
            nonce++
            return ct
        }

        @Synchronized
        fun decrypt(ad: ByteArray?, ciphertext: ByteArray): ByteArray {
            val k = key ?: return ciphertext.copyOf()
            val pt = aeadOpen(k, noiseNonce(nonce), ad, ciphertext)
            nonce++
            return pt
        }
    }

    class NoiseSession(private val send: CipherState, private val recv: CipherState) {
        fun encryptFrame(plaintext: ByteArray): ByteArray = send.encrypt(null, plaintext)
        fun decryptFrame(ciphertext: ByteArray): ByteArray = recv.decrypt(null, ciphertext)
    }

    private class SymmetricState(protocolName: String) {
        var ck: ByteArray
        var h: ByteArray
        var cipher: CipherState = CipherState(null)

        init {
            val nameBytes = protocolName.toByteArray(Charsets.UTF_8)
            h = if (nameBytes.size <= 32) {
                nameBytes.copyOf(32)
            } else {
                MessageDigest.getInstance("SHA-256").digest(nameBytes)
            }
            ck = h.copyOf()
        }

        fun mixHash(data: ByteArray) {
            val md = MessageDigest.getInstance("SHA-256")
            md.update(h)
            md.update(data)
            h = md.digest()
        }

        fun mixKey(ikm: ByteArray) {
            val (nextCk, k) = hkdf2(ck, ikm)
            ck = nextCk
            cipher = CipherState(k)
        }

        fun encryptAndHash(pt: ByteArray): ByteArray {
            val ct = cipher.encrypt(h, pt)
            mixHash(ct)
            return ct
        }

        fun decryptAndHash(ct: ByteArray): ByteArray {
            val pt = cipher.decrypt(h, ct)
            mixHash(ct)
            return pt
        }

        fun split(): Pair<CipherState, CipherState> {
            val (k1, k2) = hkdf2(ck, ByteArray(0))
            return CipherState(k1) to CipherState(k2)
        }
    }

    class Initiator(
        private val clientPriv: ByteArray,
        private val clientPub: ByteArray,
        private val serverPub: ByteArray,
    ) {
        private val ss = SymmetricState(PROTOCOL_NAME)
        private lateinit var ePriv: ByteArray

        init {
            ss.mixHash(ByteArray(0))
            ss.mixHash(serverPub)
        }

        fun writeMessage1(payload: ByteArray): ByteArray {
            val (ep, epub) = generateX25519Keypair()
            ePriv = ep
            ss.mixHash(epub)
            ss.mixKey(x25519DH(ePriv, serverPub))
            val encS = ss.encryptAndHash(clientPub)
            ss.mixKey(x25519DH(clientPriv, serverPub))
            val encPayload = ss.encryptAndHash(payload)
            return epub + encS + encPayload
        }

        fun readMessage2(msg: ByteArray): Pair<ByteArray, NoiseSession> {
            require(msg.size >= 48) { "Noise message 2 too short" }
            val rePub = msg.copyOfRange(0, 32)
            ss.mixHash(rePub)
            ss.mixKey(x25519DH(ePriv, rePub))
            ss.mixKey(x25519DH(clientPriv, rePub))
            val payload = ss.decryptAndHash(msg.copyOfRange(32, msg.size))
            val (send, recv) = ss.split()
            return payload to NoiseSession(send, recv)
        }
    }

    class Responder(
        private val serverPriv: ByteArray,
        private val serverPub: ByteArray,
    ) {
        private val ss = SymmetricState(PROTOCOL_NAME)
        private lateinit var rePub: ByteArray
        private lateinit var rsPub: ByteArray

        init {
            ss.mixHash(ByteArray(0))
            ss.mixHash(serverPub)
        }

        fun readMessage1(msg: ByteArray): Pair<ByteArray, ByteArray> {
            require(msg.size >= 96) { "Noise message 1 too short" }
            rePub = msg.copyOfRange(0, 32)
            ss.mixHash(rePub)
            ss.mixKey(x25519DH(serverPriv, rePub))
            rsPub = ss.decryptAndHash(msg.copyOfRange(32, 80))
            ss.mixKey(x25519DH(serverPriv, rsPub))
            val payload = ss.decryptAndHash(msg.copyOfRange(80, msg.size))
            return payload to rsPub
        }

        fun writeMessage2(payload: ByteArray): Pair<ByteArray, NoiseSession> {
            val (ep, epub) = generateX25519Keypair()
            ss.mixHash(epub)
            ss.mixKey(x25519DH(ep, rePub))
            ss.mixKey(x25519DH(ep, rsPub))
            val encPayload = ss.encryptAndHash(payload)
            val (c1, c2) = ss.split()
            // Responder sends with c2 and receives with c1.
            return (epub + encPayload) to NoiseSession(c2, c1)
        }
    }
}
