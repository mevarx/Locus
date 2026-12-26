package dev.locus.crypto

import android.content.Context
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.util.Base64
import java.security.KeyStore
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec

/**
 * Generates and persists the device Ed25519 identity seed sealed under a hardware-backed
 * Android Keystore AES-256-GCM master key (works across API 26+).
 */
class KeyStoreManager(context: Context) {
    private val prefs = context.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE)

    fun loadOrCreateIdentity(): NoiseIK.DeviceIdentity {
        val encSeed = prefs.getString(KEY_SEED_CT, null)
        val encIv = prefs.getString(KEY_SEED_IV, null)
        if (encSeed != null && encIv != null) {
            val seed = decryptWithKeystore(
                Base64.decode(encSeed, Base64.NO_WRAP),
                Base64.decode(encIv, Base64.NO_WRAP),
            )
            return NoiseIK.identityFromSeed(seed)
        }
        val id = NoiseIK.generateIdentity()
        val (ct, iv) = encryptWithKeystore(id.ed25519Seed)
        prefs.edit()
            .putString(KEY_SEED_CT, Base64.encodeToString(ct, Base64.NO_WRAP))
            .putString(KEY_SEED_IV, Base64.encodeToString(iv, Base64.NO_WRAP))
            .apply()
        return id
    }

    fun savePairedVm(transportUrl: String, vmPubkey: String, deviceId: String) {
        prefs.edit()
            .putString(KEY_VM_URL, transportUrl)
            .putString(KEY_VM_PUB, vmPubkey)
            .putString(KEY_DEVICE_ID, deviceId)
            .apply()
    }

    fun loadPairedVm(): Triple<String, String, String>? {
        val url = prefs.getString(KEY_VM_URL, null) ?: return null
        val pub = prefs.getString(KEY_VM_PUB, null) ?: return null
        val dev = prefs.getString(KEY_DEVICE_ID, "") ?: ""
        return Triple(url, pub, dev)
    }

    fun loadLastSeenSeq(): Long = prefs.getLong(KEY_LAST_SEQ, 0L)

    fun saveLastSeenSeq(seq: Long) {
        prefs.edit().putLong(KEY_LAST_SEQ, seq).apply()
    }

    private fun getOrCreateMasterKey(): SecretKey {
        val ks = KeyStore.getInstance(ANDROID_KEYSTORE).apply { load(null) }
        val existing = ks.getKey(MASTER_ALIAS, null)
        if (existing is SecretKey) return existing

        val kg = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, ANDROID_KEYSTORE)
        kg.init(
            KeyGenParameterSpec.Builder(
                MASTER_ALIAS,
                KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT,
            )
                .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                .setKeySize(256)
                .build()
        )
        return kg.generateKey()
    }

    private fun encryptWithKeystore(plain: ByteArray): Pair<ByteArray, ByteArray> {
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.ENCRYPT_MODE, getOrCreateMasterKey())
        return cipher.doFinal(plain) to cipher.iv
    }

    private fun decryptWithKeystore(ct: ByteArray, iv: ByteArray): ByteArray {
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.DECRYPT_MODE, getOrCreateMasterKey(), GCMParameterSpec(128, iv))
        return cipher.doFinal(ct)
    }

    companion object {
        private const val ANDROID_KEYSTORE = "AndroidKeyStore"
        private const val MASTER_ALIAS = "locus_device_master_key"
        private const val PREFS_NAME = "locus_identity_store"
        private const val KEY_SEED_CT = "seed_ct"
        private const val KEY_SEED_IV = "seed_iv"
        private const val KEY_VM_URL = "vm_url"
        private const val KEY_VM_PUB = "vm_pub"
        private const val KEY_DEVICE_ID = "device_id"
        private const val KEY_LAST_SEQ = "last_seen_seq"
    }
}
