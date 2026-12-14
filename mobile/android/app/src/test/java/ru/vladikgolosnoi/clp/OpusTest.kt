package ru.vladikgolosnoi.clp

import io.github.jaredmdobson.concentus.OpusApplication
import io.github.jaredmdobson.concentus.OpusBandwidth
import io.github.jaredmdobson.concentus.OpusDecoder
import io.github.jaredmdobson.concentus.OpusEncoder
import org.junit.Assert.assertTrue
import org.junit.Assert.assertEquals
import org.junit.Test
import java.io.File
import kotlin.math.PI
import kotlin.math.sin

class OpusTest {
    @Test fun encodesAndDecodesTwentyMillisecondFullbandFrame() {
        val encoder = OpusEncoder(48_000, 1, OpusApplication.OPUS_APPLICATION_VOIP).apply {
            setBitrate(64_000); setBandwidth(OpusBandwidth.OPUS_BANDWIDTH_FULLBAND)
            setComplexity(5); setUseVBR(true); setUseConstrainedVBR(true)
        }
        val input = ShortArray(960) { i -> (sin(2.0 * PI * 440.0 * i / 48_000) * 9_000).toInt().toShort() }
        val encoded = ByteArray(ClpWire.MAX_PAYLOAD)
        val bytes = encoder.encode(input, 0, input.size, encoded, 0, encoded.size)
        assertTrue(bytes in 1..ClpWire.MAX_PAYLOAD)
        val output = ShortArray(960)
        assertTrue(OpusDecoder(48_000, 1).decode(encoded, 0, bytes, output, 0, output.size, false) == 960)
        assertTrue(output.any { it != 0.toShort() })

        // Save an Android-produced packet; BUILD_ANDROID.ps1 verifies it with Go's decoder.
        val interopDir = File("build/interop").apply { mkdirs() }
        File(interopDir, "android-opus-packet.bin").writeBytes(encoded.copyOf(bytes))
    }

    @Test fun decodesGoGeneratedTwentyMillisecondFrame() {
        val hex = javaClass.getResourceAsStream("/go-opus-48k.hex")!!.bufferedReader().use { it.readText().trim() }
        val packet = hex.chunked(2).map { it.toInt(16).toByte() }.toByteArray()
        val output = ShortArray(960)
        assertEquals(960, OpusDecoder(48_000, 1).decode(packet, 0, packet.size, output, 0, output.size, false))
        assertTrue("Go Opus packet decoded as silence", output.any { it != 0.toShort() })
    }

    @Test fun concealsOneMissingTwentyMillisecondFrame() {
        val decoder = OpusDecoder(48_000, 1)
        val output = ShortArray(960)
        assertEquals(960, decoder.decode(ByteArray(0), 0, 0, output, 0, output.size, false))
    }
}
