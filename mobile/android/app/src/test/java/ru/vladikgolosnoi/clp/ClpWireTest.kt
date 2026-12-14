package ru.vladikgolosnoi.clp

import org.junit.Assert.assertEquals
import org.junit.Assert.assertThrows
import org.junit.Test
import java.io.File
import java.io.InputStreamReader
import java.security.KeyFactory
import java.security.KeyPair
import java.security.spec.PKCS8EncodedKeySpec
import java.security.spec.X509EncodedKeySpec

class ClpWireTest {
    @Test fun bundledEd25519ProviderProducesGoCompatibleIdentitySignatures() {
        val room = ClpCrypto.newRoom()
        val identity = ClpCrypto.create(room)
        fun ByteArray.hex() = joinToString("") { "%02x".format(it) }
        val fixture = """
            {"room":"$room","peerId":"${identity.peerId}","publicKey":"${identity.publicKey.hex()}","identityKey":"${identity.identityKey.hex()}","identitySignature":"${identity.identitySignature.hex()}","registrationKey":"${identity.registrationKey.hex()}","registrationSignature":"${identity.registrationSignature.hex()}"}
        """.trimIndent()
        File("build/interop").mkdirs()
        File("build/interop/android-identity.json").writeText(fixture, Charsets.US_ASCII)
    }

    @Test fun helloMatchesClp10Profile() {
        assertEquals(48_000, ClpWire.parseHello(ClpWire.hello()))
        assertEquals(16_000, ClpWire.parseHello(ClpWire.hello(16_000)))
    }

    @Test fun packetHeaderRoundTripsAtEpochBoundary() {
        val sid = ByteArray(16) { it.toByte() }
        val encoded = ClpWire.header(ClpWire.TYPE_AUDIO, ClpWire.FLAG_AUDIO_OPUS, sid, 1_048_577, 123, 32)
        val parsed = ClpWire.parseHeader(encoded)
        assertEquals(1_048_577L, parsed.sequence)
        assertEquals(1L, parsed.keyEpoch)
        assertEquals(32, parsed.length)
    }

    @Test fun rejectsNonZeroReservedBits() {
        val encoded = ClpWire.header(ClpWire.TYPE_ACK, 0, ByteArray(16), 1, 0, 0)
        encoded[47] = 1
        assertThrows(IllegalArgumentException::class.java) { ClpWire.parseHeader(encoded) }
    }

    @Test fun androidPeersAuthenticateAndShareTheSameCallCipher() {
        val room = ClpCrypto.newRoom()
        val alice = ClpCrypto.create(room)
        val bob = ClpCrypto.create(room)
        val session = ByteArray(16) { (0xa0 + it).toByte() }.joinToString("") { "%02x".format(it) }
        fun peer(source: ClpCrypto) = mapOf(
            "peerId" to source.peerId,
            "publicKey" to source.publicKey.joinToString("") { "%02x".format(it) },
            "identityKey" to source.identityKey.joinToString("") { "%02x".format(it) },
            "identitySignature" to source.identitySignature.joinToString("") { "%02x".format(it) },
            "sessionId" to session,
        )
        alice.initPeer(peer(bob)); bob.initPeer(peer(alice))
        val packet = alice.seal(ClpWire.TYPE_PING, 0, byteArrayOf(7, 8, 9), 1234)
        val (header, clear) = bob.open(packet)
        assertEquals(ClpWire.TYPE_PING, header.type)
        assertEquals(listOf<Byte>(7, 8, 9), clear.toList())
    }

    @Test fun decryptsGoClp10AuthenticatedPacketVector() {
        val vector = java.util.Properties().apply {
            Thread.currentThread().contextClassLoader.getResourceAsStream("clp10-go-vector.properties")!!
                .use { load(InputStreamReader(it, Charsets.US_ASCII)) }
        }
        fun bytes(name: String) = vector.getProperty(name).chunked(2).map { it.toInt(16).toByte() }.toByteArray()
        fun prefixed(prefix: IntArray, raw: ByteArray) = prefix.map { it.toByte() }.toByteArray() + raw
        val xFactory = KeyFactory.getInstance("X25519")
        val edFactory = KeyFactory.getInstance("Ed25519")
        val xPrivate = xFactory.generatePrivate(PKCS8EncodedKeySpec(prefixed(
            intArrayOf(0x30,0x2e,0x02,0x01,0x00,0x30,0x05,0x06,0x03,0x2b,0x65,0x6e,0x04,0x22,0x04,0x20), bytes("xPrivateA"))))
        val xPublicA = xFactory.generatePublic(X509EncodedKeySpec(prefixed(
            intArrayOf(0x30,0x2a,0x30,0x05,0x06,0x03,0x2b,0x65,0x6e,0x03,0x21,0x00), bytes("xPublicA"))))
        val edPrivate = edFactory.generatePrivate(PKCS8EncodedKeySpec(prefixed(
            intArrayOf(0x30,0x2e,0x02,0x01,0x00,0x30,0x05,0x06,0x03,0x2b,0x65,0x70,0x04,0x22,0x04,0x20), bytes("edSeedA"))))
        val edPublicA = edFactory.generatePublic(X509EncodedKeySpec(prefixed(
            intArrayOf(0x30,0x2a,0x30,0x05,0x06,0x03,0x2b,0x65,0x70,0x03,0x21,0x00), bytes("edPublicA"))))
        val local = ClpCrypto(KeyPair(xPublicA, xPrivate), KeyPair(edPublicA, edPrivate), KeyPair(edPublicA, edPrivate), vector.getProperty("idA"), vector.getProperty("room"))
        val remote = mapOf("peerId" to vector.getProperty("idB"), "sessionId" to vector.getProperty("sid"),
            "publicKey" to vector.getProperty("xPublicB"), "identityKey" to vector.getProperty("edPublicB"), "identitySignature" to vector.getProperty("signatureB"))
        local.initPeer(remote)
        val knownPacket = bytes("packetB")
        val corrupted = knownPacket.copyOf().also { it[it.lastIndex] = (it.last().toInt() xor 1).toByte() }
        assertThrows(Exception::class.java) { local.open(corrupted) }
        val (header, payload) = local.open(knownPacket)
        assertEquals(ClpWire.TYPE_PING, header.type)
        assertEquals(vector.getProperty("clear"), String(payload, Charsets.US_ASCII))
    }

    @Test fun decryptsGoPacketAfterKeyEpochRatchet() {
        val vector = java.util.Properties().apply {
            Thread.currentThread().contextClassLoader!!.getResourceAsStream("clp10-go-vector.properties")!!
                .use { load(InputStreamReader(it, Charsets.US_ASCII)) }
        }
        fun bytes(name: String) = vector.getProperty(name).chunked(2).map { it.toInt(16).toByte() }.toByteArray()
        fun prefixed(prefix: IntArray, raw: ByteArray) = prefix.map { it.toByte() }.toByteArray() + raw
        val xFactory = KeyFactory.getInstance("X25519")
        val edFactory = KeyFactory.getInstance("Ed25519")
        val xPrivate = xFactory.generatePrivate(PKCS8EncodedKeySpec(prefixed(
            intArrayOf(0x30,0x2e,0x02,0x01,0x00,0x30,0x05,0x06,0x03,0x2b,0x65,0x6e,0x04,0x22,0x04,0x20), bytes("xPrivateA"))))
        val xPublicA = xFactory.generatePublic(X509EncodedKeySpec(prefixed(
            intArrayOf(0x30,0x2a,0x30,0x05,0x06,0x03,0x2b,0x65,0x6e,0x03,0x21,0x00), bytes("xPublicA"))))
        val edPrivate = edFactory.generatePrivate(PKCS8EncodedKeySpec(prefixed(
            intArrayOf(0x30,0x2e,0x02,0x01,0x00,0x30,0x05,0x06,0x03,0x2b,0x65,0x70,0x04,0x22,0x04,0x20), bytes("edSeedA"))))
        val edPublicA = edFactory.generatePublic(X509EncodedKeySpec(prefixed(
            intArrayOf(0x30,0x2a,0x30,0x05,0x06,0x03,0x2b,0x65,0x70,0x03,0x21,0x00), bytes("edPublicA"))))
        val local = ClpCrypto(KeyPair(xPublicA, xPrivate), KeyPair(edPublicA, edPrivate), KeyPair(edPublicA, edPrivate), vector.getProperty("idA"), vector.getProperty("room"))
        local.initPeer(mapOf("peerId" to vector.getProperty("idB"), "sessionId" to vector.getProperty("sid"),
            "publicKey" to vector.getProperty("xPublicB"), "identityKey" to vector.getProperty("edPublicB"), "identitySignature" to vector.getProperty("signatureB")))
        val packet = bytes("packetBEpoch1")
        val corrupted = packet.copyOf().also { it[it.lastIndex] = (it.last().toInt() xor 1).toByte() }
        assertThrows(Exception::class.java) { local.open(corrupted) }
        val (header, payload) = local.open(packet)
        assertEquals(1L, header.keyEpoch)
        assertEquals("CLP/10-Go-epoch-1", String(payload, Charsets.US_ASCII))
    }
}
