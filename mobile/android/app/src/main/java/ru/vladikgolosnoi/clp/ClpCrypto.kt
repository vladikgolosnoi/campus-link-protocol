package ru.vladikgolosnoi.clp

import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.content.Context
import android.util.Base64
import org.bouncycastle.jce.provider.BouncyCastleProvider
import java.nio.ByteBuffer
import java.nio.ByteOrder
import java.security.KeyFactory
import java.security.KeyPair
import java.security.KeyPairGenerator
import java.security.Provider
import java.security.MessageDigest
import java.security.PrivateKey
import java.security.PublicKey
import java.security.Signature
import java.security.spec.PKCS8EncodedKeySpec
import java.security.spec.X509EncodedKeySpec
import javax.crypto.KeyAgreement
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.Mac
import javax.crypto.spec.GCMParameterSpec
import javax.crypto.spec.SecretKeySpec
import javax.crypto.AEADBadTagException

/** CLP/10 identity transcript, key schedule, and AEAD framing. */
internal class ClpCrypto internal constructor(
    private val ephemeral: KeyPair,
    private val identity: KeyPair,
    private val registration: KeyPair,
    val peerId: String,
    val room: String,
) {
    private var sid = ByteArray(16)
    private var remoteId = ""
    private var sequence = 0L
    private var txChain = ByteArray(32)
    private var rxChain = ByteArray(32)
    private var txEpoch = -1L
    private var rxEpoch = -1L
    private var txKey: ByteArray? = null
    private var rxKey: ByteArray? = null
    private var rxPreviousEpoch = -1L
    private var rxPreviousKey: ByteArray? = null
    private val rxWindow = ReplayWindow()

    val publicKey: ByteArray get() = raw(ephemeral.public.encoded)
    val identityKey: ByteArray get() = raw(identity.public.encoded)
    val registrationKey: ByteArray get() = raw(registration.public.encoded)
    val identitySignature: ByteArray get() = sign(identity.private, transcript("CLP/10 ephemeral identity\u0000", room, peerId, publicKey))
    val registrationSignature: ByteArray get() {
        val ctx = "CLP/10 UDP registration key\u0000".toByteArray() + room.toByteArray() + byteArrayOf(0) + peerId.toByteArray() + byteArrayOf(0) + identityKey + publicKey + registrationKey
        return sign(identity.private, ctx)
    }

    fun initPeer(remote: Map<String, String>): String {
        val peer = remote.getValue("peerId")
        val remoteEphemeral = remote.getValue("publicKey").hex()
        val remoteIdentity = remote.getValue("identityKey").hex()
        val signature = remote.getValue("identitySignature").hex()
        val verifier = Signature.getInstance("Ed25519", edProvider)
        verifier.initVerify(edPublic(remoteIdentity))
        verifier.update(transcript("CLP/10 ephemeral identity\u0000", room, peer, remoteEphemeral))
        require(verifier.verify(signature)) { "Подпись ключа собеседника не прошла проверку" }
        val ordered = listOf(identityKey, remoteIdentity).sortedWith { a, b -> compareUnsigned(a, b) }
        val identityContext = ordered[0] + ordered[1]
        sid = remote.getValue("sessionId").hex().also { require(it.size == 16) }
        remoteId = peer
        val agreement = KeyAgreement.getInstance("X25519")
        agreement.init(ephemeral.private)
        agreement.doPhase(xPublic(remoteEphemeral), true)
        val secret = agreement.generateSecret()
        val ids = listOf(peerId, remoteId).sorted()
        val context = "campus-link-v10\u0000".toByteArray() + sid + (ids[0] + "\u0000" + ids[1]).toByteArray() + identityContext
        val material = hkdf(secret, sid, context, 64)
        val localIsLo = peerId == ids[0]
        txChain = material.copyOfRange(if (localIsLo) 0 else 32, if (localIsLo) 32 else 64)
        rxChain = material.copyOfRange(if (localIsLo) 32 else 0, if (localIsLo) 64 else 32)
        secret.fill(0); material.fill(0)
        return MessageDigest.getInstance("SHA-256").digest(remoteIdentity).copyOf(12).joinToString("") { "%02x".format(it) }
    }

    @Synchronized fun seal(type: Int, flags: Int, payload: ByteArray, timestampNanos: Long): ByteArray {
        val seq = ++sequence
        require(payload.size <= ClpWire.MAX_PAYLOAD)
        val epoch = (seq - 1) / 1_048_576L
        if (epoch != txEpoch) {
            val newKey = ratchetKey(txChain, sid, epoch)
            val newChain = ratchetNext(txChain, sid, epoch)
            txChain.fill(0); txKey?.fill(0)
            txChain = newChain; txKey = newKey; txEpoch = epoch
        }
        val aad = ClpWire.header(type, flags, sid, seq, timestampNanos, payload.size)
        val nonce = sid.copyOfRange(0, 4) + ByteBuffer.allocate(8).order(ByteOrder.BIG_ENDIAN).putLong(seq).array()
        val cipher = javax.crypto.Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(javax.crypto.Cipher.ENCRYPT_MODE, SecretKeySpec(txKey, "AES"), GCMParameterSpec(128, nonce))
        cipher.updateAAD(aad)
        return aad + cipher.doFinal(payload)
    }

    @Synchronized fun open(datagram: ByteArray): Pair<ClpWire.Header, ByteArray> {
        require(datagram.size >= ClpWire.HEADER_SIZE + ClpWire.AUTH_TAG_SIZE)
        val h = ClpWire.parseHeader(datagram)
        require(datagram.size == ClpWire.HEADER_SIZE + h.length + ClpWire.AUTH_TAG_SIZE && h.sessionId.contentEquals(sid))
        require(rxWindow.wouldAccept(h.sequence)) { "Повторный или устаревший пакет" }
        require(h.keyEpoch == rxEpoch || h.keyEpoch == rxPreviousEpoch ||
            (h.keyEpoch > rxEpoch && h.keyEpoch - rxEpoch <= 64)) { "Пакет CLP слишком далеко опережает ключ" }
        var nextChain = rxChain
        var nextKey = rxKey
        var nextEpoch = rxEpoch
        val isPreviousEpoch = h.keyEpoch == rxPreviousEpoch
        if (h.keyEpoch > rxEpoch) {
            nextChain = rxChain.copyOf()
            for (epoch in (rxEpoch + 1)..h.keyEpoch) {
                nextKey = ratchetKey(nextChain, sid, epoch)
                val chained = ratchetNext(nextChain, sid, epoch)
                nextChain.fill(0)
                nextChain = chained
                nextEpoch = epoch
            }
        }
        val decryptKey = if (isPreviousEpoch) rxPreviousKey else nextKey
        val nonce = sid.copyOfRange(0, 4) + ByteBuffer.allocate(8).order(ByteOrder.BIG_ENDIAN).putLong(h.sequence).array()
        val cipher = javax.crypto.Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(javax.crypto.Cipher.DECRYPT_MODE, SecretKeySpec(requireNotNull(decryptKey), "AES"), GCMParameterSpec(128, nonce))
        cipher.updateAAD(datagram.copyOfRange(0, ClpWire.HEADER_SIZE))
        val clear = try { cipher.doFinal(datagram, ClpWire.HEADER_SIZE, datagram.size - ClpWire.HEADER_SIZE) }
        catch (e: Exception) {
            if (h.keyEpoch > rxEpoch) { nextChain.fill(0); nextKey?.fill(0) }
            throw e
        }
        if (h.keyEpoch > rxEpoch) {
            rxChain.fill(0); rxPreviousKey?.fill(0)
            rxPreviousKey = rxKey; rxPreviousEpoch = rxEpoch
            rxChain = nextChain; rxKey = nextKey; rxEpoch = nextEpoch
        }
        rxWindow.accept(h.sequence)
        return h to clear
    }

    companion object {
        fun create(room: String, stableIdentity: KeyPair = keyPair("Ed25519")): ClpCrypto {
            val normalized = room.trim().uppercase()
            val decoded = decodeRoom(normalized)
            require(decoded.size == 16 && encodeRoom(decoded) == normalized) { "Код комнаты CLP должен содержать 26 символов Base32" }
            return ClpCrypto(keyPair("X25519"), stableIdentity, keyPair("Ed25519"), randomHex(16), normalized)
        }

        @Synchronized fun stableIdentity(context: Context): KeyPair {
            val preferences = context.getSharedPreferences(IDENTITY_PREFERENCES, Context.MODE_PRIVATE)
            val storedPublic = preferences.getString(IDENTITY_PUBLIC, null)
            val storedPrivate = preferences.getString(IDENTITY_PRIVATE, null)
            if (storedPublic != null && storedPrivate != null) {
                try {
                    val packed = Base64.decode(storedPrivate, Base64.NO_WRAP)
                    require(packed.size > GCM_NONCE_BYTES + 16) { "Повреждён сохранённый ключ CLP" }
                    val cipher = Cipher.getInstance("AES/GCM/NoPadding")
                    cipher.init(Cipher.DECRYPT_MODE, identityWrappingKey(context), GCMParameterSpec(128, packed.copyOfRange(0, GCM_NONCE_BYTES)))
                    cipher.updateAAD(IDENTITY_AAD)
                    val privateBytes = cipher.doFinal(packed, GCM_NONCE_BYTES, packed.size - GCM_NONCE_BYTES)
                    return try {
                        val factory = KeyFactory.getInstance("Ed25519", edProvider)
                        KeyPair(factory.generatePublic(X509EncodedKeySpec(Base64.decode(storedPublic, Base64.NO_WRAP))),
                            factory.generatePrivate(PKCS8EncodedKeySpec(privateBytes)))
                    } finally { privateBytes.fill(0) }
                } catch (_: AEADBadTagException) {
                    // The wrapping key was invalidated or the encrypted record was copied from elsewhere.
                    preferences.edit().remove(IDENTITY_PUBLIC).remove(IDENTITY_PRIVATE).commit()
                }
            }

            val pair = keyPair("Ed25519")
            val cipher = Cipher.getInstance("AES/GCM/NoPadding")
            cipher.init(Cipher.ENCRYPT_MODE, identityWrappingKey(context))
            cipher.updateAAD(IDENTITY_AAD)
            val encryptedPrivate = cipher.iv + cipher.doFinal(pair.private.encoded)
            check(preferences.edit()
                .putString(IDENTITY_PUBLIC, Base64.encodeToString(pair.public.encoded, Base64.NO_WRAP))
                .putString(IDENTITY_PRIVATE, Base64.encodeToString(encryptedPrivate, Base64.NO_WRAP))
                .commit()) { "Не удалось сохранить ключ личности CLP на устройстве" }
            return pair
        }

        fun newRoom(): String = encodeRoom(ByteArray(16).also { java.security.SecureRandom().nextBytes(it) })

        private val edProvider: Provider by lazy { BouncyCastleProvider() }
        private const val IDENTITY_PREFERENCES = "clp_identity"
        private const val IDENTITY_PUBLIC = "ed25519_public_v1"
        private const val IDENTITY_PRIVATE = "ed25519_private_gcm_v1"
        private const val IDENTITY_AES_ALIAS = "CLP-identity-wrap-v1"
        private const val GCM_NONCE_BYTES = 12
        private val IDENTITY_AAD = "CLP Android identity key v1".toByteArray(Charsets.US_ASCII)

        private fun identityWrappingKey(context: Context): java.security.Key {
            val store = java.security.KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
            if (store.containsAlias(IDENTITY_AES_ALIAS)) return store.getKey(IDENTITY_AES_ALIAS, null)
            val generator = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore")
            generator.init(KeyGenParameterSpec.Builder(IDENTITY_AES_ALIAS,
                KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT)
                .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                .setRandomizedEncryptionRequired(true)
                .build())
            return generator.generateKey()
        }

        private fun keyPair(algorithm: String): KeyPair = if (algorithm == "Ed25519") {
            KeyPairGenerator.getInstance(algorithm, edProvider).generateKeyPair()
        } else KeyPairGenerator.getInstance(algorithm).generateKeyPair()
        private fun raw(encoded: ByteArray): ByteArray = encoded.takeLast(32).toByteArray()
        private fun xPublic(raw: ByteArray): PublicKey = KeyFactory.getInstance("X25519").generatePublic(X509EncodedKeySpec(byteArrayOf(0x30,0x2a,0x30,0x05,0x06,0x03,0x2b,0x65,0x6e,0x03,0x21,0x00) + raw))
        private fun edPublic(raw: ByteArray): PublicKey = KeyFactory.getInstance("Ed25519", edProvider).generatePublic(X509EncodedKeySpec(byteArrayOf(0x30,0x2a,0x30,0x05,0x06,0x03,0x2b,0x65,0x70,0x03,0x21,0x00) + raw))
        private fun sign(key: PrivateKey, message: ByteArray): ByteArray = Signature.getInstance("Ed25519", edProvider).run { initSign(key); update(message); sign() }
        private fun transcript(prefix: String, room: String, id: String, key: ByteArray) = prefix.toByteArray() + room.toByteArray() + byteArrayOf(0) + id.toByteArray() + byteArrayOf(0) + key
        private fun compareUnsigned(a: ByteArray, b: ByteArray): Int { for (i in a.indices) { val d = (a[i].toInt() and 255) - (b[i].toInt() and 255); if (d != 0) return d }; return 0 }
        private fun randomHex(size: Int) = ByteArray(size).also { java.security.SecureRandom().nextBytes(it) }.joinToString("") { "%02x".format(it) }
        private fun String.hex() = chunked(2).map { it.toInt(16).toByte() }.toByteArray()
        private fun hmac(key: ByteArray, data: ByteArray): ByteArray = Mac.getInstance("HmacSHA256").run { init(SecretKeySpec(key, "HmacSHA256")); doFinal(data) }
        private fun hkdf(secret: ByteArray, salt: ByteArray, info: ByteArray, length: Int): ByteArray {
            val prk = hmac(salt, secret); var previous = byteArrayOf(); val result = ByteArray(length); var pos = 0; var counter = 1
            while (pos < length) { previous = hmac(prk, previous + info + byteArrayOf(counter.toByte())); val n = minOf(previous.size, length - pos); previous.copyInto(result, pos, 0, n); pos += n; counter++ }
            return result
        }
        private fun ratchetKey(chain: ByteArray, sid: ByteArray, epoch: Long) = hkdf(chain, sid, "campus-link-v10 traffic epoch key\u0000".toByteArray() + ByteBuffer.allocate(4).order(ByteOrder.BIG_ENDIAN).putInt(epoch.toInt()).array(), 32)
        private fun ratchetNext(chain: ByteArray, sid: ByteArray, epoch: Long) = hkdf(chain, sid, "campus-link-v10 traffic epoch ratchet\u0000".toByteArray() + ByteBuffer.allocate(4).order(ByteOrder.BIG_ENDIAN).putInt(epoch.toInt()).array(), 32)

        private val base32 = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
        private fun encodeRoom(bytes: ByteArray): String {
            var acc = 0; var bits = 0; val out = StringBuilder()
            for (byte in bytes) { acc = (acc shl 8) or (byte.toInt() and 255); bits += 8; while (bits >= 5) { bits -= 5; out.append(base32[(acc shr bits) and 31]) } }
            if (bits > 0) out.append(base32[(acc shl (5 - bits)) and 31])
            return out.toString()
        }
        private fun decodeRoom(value: String): ByteArray {
            var acc = 0; var bits = 0; val out = ArrayList<Byte>()
            for (c in value) { val n = base32.indexOf(c); if (n < 0) return byteArrayOf(); acc = (acc shl 5) or n; bits += 5; if (bits >= 8) { bits -= 8; out.add((acc shr bits).toByte()) } }
            return out.toByteArray()
        }
    }

    private class ReplayWindow {
        private var max = 0L; private var bits = 0L
        fun wouldAccept(seq: Long): Boolean { if (seq <= 0) return false; if (seq > max) return true; val d = max - seq; return d < 64 && bits and (1L shl d.toInt()) == 0L }
        fun accept(seq: Long) { if (seq > max) { val d = seq - max; bits = if (d >= 64) 1 else (bits shl d.toInt()) or 1; max = seq } else bits = bits or (1L shl (max - seq).toInt()) }
    }
}
