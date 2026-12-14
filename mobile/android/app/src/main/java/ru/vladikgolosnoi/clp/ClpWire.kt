package ru.vladikgolosnoi.clp

import java.nio.ByteBuffer
import java.nio.ByteOrder

/** CLP/10 wire constants and strict packet codec, kept byte-compatible with wire/frame.go. */
object ClpWire {
    const val HEADER_SIZE = 48
    const val MAX_PAYLOAD = 1200
    const val AUTH_TAG_SIZE = 16
    const val TYPE_HANDSHAKE = 1
    const val TYPE_AUDIO = 2
    const val TYPE_DATA = 3
    const val TYPE_ACK = 4
    const val TYPE_PING = 5
    const val TYPE_PONG = 6
    const val TYPE_CLOSE = 7
    const val FLAG_AUDIO_OPUS = 2

    data class Header(val type: Int, val flags: Int, val sessionId: ByteArray, val sequence: Long,
                      val timestamp: Long, val length: Int, val keyEpoch: Long)

    fun header(type: Int, flags: Int, sid: ByteArray, seq: Long, timestampNanos: Long, payloadLength: Int): ByteArray {
        require(sid.size == 16 && seq > 0 && payloadLength in 0..MAX_PAYLOAD)
        require(type in TYPE_HANDSHAKE..13)
        require((type == TYPE_AUDIO && flags in 1..2) || (type == TYPE_PING && flags and 0xfffe == 0) ||
            (type != TYPE_AUDIO && type != TYPE_PING && flags == 0))
        val b = ByteBuffer.allocate(HEADER_SIZE).order(ByteOrder.BIG_ENDIAN)
        b.put("CL10".toByteArray(Charsets.US_ASCII)); b.put(10); b.put(type.toByte()); b.putShort(flags.toShort())
        b.put(sid); b.putLong(seq); b.putLong(timestampNanos); b.putShort(payloadLength.toShort())
        b.putInt(((seq - 1) / 1_048_576L).toInt()); b.putShort(0)
        return b.array()
    }

    fun parseHeader(bytes: ByteArray): Header {
        require(bytes.size >= HEADER_SIZE && bytes.copyOfRange(0, 4).contentEquals("CL10".toByteArray()))
        val b = ByteBuffer.wrap(bytes).order(ByteOrder.BIG_ENDIAN)
        b.position(4); require((b.get().toInt() and 255) == 10)
        val type = b.get().toInt() and 255; val flags = b.short.toInt() and 65535
        val sid = ByteArray(16); b.get(sid); val seq = b.long; val ts = b.long
        val len = b.short.toInt() and 65535; val epoch = b.int.toLong() and 0xffffffffL
        require(b.short.toInt() == 0 && seq > 0 && epoch == (seq - 1) / 1_048_576L)
        require(type in TYPE_HANDSHAKE..13 && len <= MAX_PAYLOAD)
        require((type == TYPE_AUDIO && flags in 1..2) || (type == TYPE_PING && flags and 0xfffe == 0) ||
            (type != TYPE_AUDIO && type != TYPE_PING && flags == 0))
        return Header(type, flags, sid, seq, ts, len, epoch)
    }

    fun hello(sampleRate: Int = 48_000): ByteArray {
        require(sampleRate == 16_000 || sampleRate == 48_000)
        return ByteBuffer.allocate(12).order(ByteOrder.BIG_ENDIAN).apply {
            put("CLPH".toByteArray(Charsets.US_ASCII)); put(10)
            put(if (sampleRate == 16_000) 2 else 3); putShort(sampleRate.toShort())
            put(1); put(20); put(if (sampleRate == 16_000) 11 else 3); put(0)
        }.array()
    }

    fun parseHello(bytes: ByteArray): Int {
        require(bytes.size == 12 && bytes.copyOfRange(0, 4).contentEquals("CLPH".toByteArray()))
        val b = ByteBuffer.wrap(bytes).order(ByteOrder.BIG_ENDIAN); b.position(4)
        require((b.get().toInt() and 255) == 10)
        val codec = b.get().toInt() and 255; val rate = b.short.toInt() and 65535
        require((codec == 2 && rate == 16_000) || (codec == 3 && rate == 48_000))
        require(b.get().toInt() == 1 && b.get().toInt() == 20)
        val flags = b.get().toInt() and 255
        require(flags and 3 == 3 && flags and 0xe0 == 0 && b.get().toInt() == 0)
        return rate
    }
}
