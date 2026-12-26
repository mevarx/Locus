package dev.locus

import dev.locus.crypto.NoiseIK
import dev.locus.protocol.PairingQR
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertThrows
import org.junit.Test

class NoiseIKTest {
    private fun hexToBytes(hex: String): ByteArray {
        val len = hex.length / 2
        val out = ByteArray(len)
        for (i in 0 until len) {
            out[i] = hex.substring(i * 2, i * 2 + 2).toInt(16).toByte()
        }
        return out
    }

    private fun bytesToHex(bytes: ByteArray): String =
        bytes.joinToString("") { "%02x".format(it) }

    @Test
    fun ed25519ToX25519MatchesGoVector() {
        val seed = ByteArray(32) { (it + 1).toByte() }
        val expectedEdPub = "79b5562e8fe654f94078b112e8a98ba7901f853ae695bed7e0e3910bad049664"
        val expectedXPub = "4a3807d064d077181cc070989e76891d20dca5559548dc2c77c1a50273882b38"
        val expectedXPriv = "70788f1a0cea001a2631dae5d05dbd062008d5b30f50b9e29beb2a7822289044"

        val id = NoiseIK.identityFromSeed(seed)
        assertEquals(expectedEdPub, bytesToHex(id.ed25519Pub))
        assertEquals(expectedXPriv, bytesToHex(id.x25519Priv))
        assertEquals(expectedXPub, bytesToHex(id.x25519Pub))

        val converted = NoiseIK.ed25519PubToX25519(hexToBytes(expectedEdPub))
        assertEquals(expectedXPub, bytesToHex(converted))
    }

    @Test
    fun noiseIKHandshakeRoundTripAndTamperRejection() {
        val srv = NoiseIK.generateIdentity()
        val cli = NoiseIK.generateIdentity()

        val init = NoiseIK.Initiator(cli.x25519Priv, cli.x25519Pub, srv.x25519Pub)
        val msg1 = init.writeMessage1("""{"device_name":"Pixel","pair_token":"tok"}""".toByteArray())

        val resp = NoiseIK.Responder(srv.x25519Priv, srv.x25519Pub)
        val (pt1, recovered) = resp.readMessage1(msg1)
        assertEquals("""{"device_name":"Pixel","pair_token":"tok"}""", String(pt1))
        assertArrayEquals(cli.x25519Pub, recovered)

        val (msg2, srvSess) = resp.writeMessage2("""{"ok":true,"device_id":"dev-1"}""".toByteArray())
        val (pt2, cliSess) = init.readMessage2(msg2)
        assertEquals("""{"ok":true,"device_id":"dev-1"}""", String(pt2))

        val ct = cliSess.encryptFrame("hello locus".toByteArray())
        assertEquals("hello locus", String(srvSess.decryptFrame(ct)))

        val badCt = ct.copyOf()
        badCt[badCt.lastIndex] = (badCt[badCt.lastIndex].toInt() xor 0xff).toByte()
        assertThrows(Exception::class.java) { srvSess.decryptFrame(badCt) }
    }

    @Test
    fun pairingQrParserValidatesSchema() {
        val qr = PairingQR.parse(
            """{"v":"locus.v1","transport":"wss://vm.tailnet.ts.net/v1/ws","vm_pubkey":"AAAA","pair_token":"BBBB"}"""
        )
        assertEquals("locus.v1", qr.v)
        assertEquals("wss://vm.tailnet.ts.net/v1/ws", qr.transport)

        assertThrows(IllegalArgumentException::class.java) {
            PairingQR.parse("""{"v":"wrong","transport":"wss://x/v1/ws","vm_pubkey":"A","pair_token":"B"}""")
        }
    }
}
