package ru.vladikgolosnoi.clp

import android.content.Context
import android.media.AudioFocusRequest
import android.media.AudioManager
import android.media.AudioAttributes
import android.media.AudioFormat
import android.media.AudioRecord
import android.media.AudioTrack
import android.media.MediaRecorder
import android.media.audiofx.AcousticEchoCanceler
import android.media.audiofx.NoiseSuppressor
import io.github.jaredmdobson.concentus.OpusApplication
import io.github.jaredmdobson.concentus.OpusDecoder
import io.github.jaredmdobson.concentus.OpusEncoder
import io.github.jaredmdobson.concentus.OpusBandwidth
import java.io.Closeable
import java.util.concurrent.ArrayBlockingQueue
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean

/** 48 kHz mono, 20 ms Opus voice path; media packets are carried over CLP's encrypted WSS relay. */
internal class AudioPump(
    private val context: Context,
    private val sendOpus: (ByteArray) -> Unit,
    private val report: (String) -> Unit,
) : Closeable {
    private val running = AtomicBoolean(false)
    @Volatile private var muted = false
    private val received = ArrayBlockingQueue<ByteArray>(64)
    private var recorder: AudioRecord? = null
    private var player: AudioTrack? = null
    private var aec: AcousticEchoCanceler? = null
    private var ns: NoiseSuppressor? = null
    private var audioManager: AudioManager? = null
    private val audioFocusListener = AudioManager.OnAudioFocusChangeListener { }
    private var originalAudioMode = AudioManager.MODE_NORMAL
    private var originalCommunicationDeviceId: Int? = null
    @Volatile private var speakerSelected = false
    private var focusRequest: AudioFocusRequest? = null
    private var captureThread: Thread? = null
    private var playbackThread: Thread? = null

    fun receive(packet: ByteArray) {
        if (!received.offer(packet)) { received.poll(); received.offer(packet) }
    }

    fun toggleMuted(): Boolean { muted = !muted; return muted }

    @Synchronized fun toggleSpeaker(): Boolean {
        val manager = audioManager ?: return false
        if (speakerSelected) {
            manager.clearCommunicationDevice()
            speakerSelected = false
        } else {
            val speaker = manager.availableCommunicationDevices
                .firstOrNull { it.type == android.media.AudioDeviceInfo.TYPE_BUILTIN_SPEAKER }
            speakerSelected = speaker?.let { manager.setCommunicationDevice(it) } ?: false
        }
        return speakerSelected
    }

    fun start() {
        if (!running.compareAndSet(false, true)) return
        try {
            check(context.checkSelfPermission(android.Manifest.permission.RECORD_AUDIO) == android.content.pm.PackageManager.PERMISSION_GRANTED) {
                "Android не разрешил доступ к микрофону"
            }
            audioManager = context.getSystemService(Context.AUDIO_SERVICE) as AudioManager
            originalAudioMode = audioManager!!.mode
            originalCommunicationDeviceId = audioManager!!.communicationDevice?.id
            audioManager!!.mode = AudioManager.MODE_IN_COMMUNICATION
            speakerSelected = audioManager!!.availableCommunicationDevices
                .firstOrNull { it.type == android.media.AudioDeviceInfo.TYPE_BUILTIN_SPEAKER }
                ?.let { audioManager!!.setCommunicationDevice(it) } ?: false
            focusRequest = AudioFocusRequest.Builder(AudioManager.AUDIOFOCUS_GAIN_TRANSIENT_EXCLUSIVE)
                .setAudioAttributes(AudioAttributes.Builder().setUsage(AudioAttributes.USAGE_VOICE_COMMUNICATION)
                    .setContentType(AudioAttributes.CONTENT_TYPE_SPEECH).build())
                .setOnAudioFocusChangeListener(audioFocusListener).build()
            audioManager!!.requestAudioFocus(focusRequest!!)
            val minIn = AudioRecord.getMinBufferSize(RATE, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT)
            val minOut = AudioTrack.getMinBufferSize(RATE, AudioFormat.CHANNEL_OUT_MONO, AudioFormat.ENCODING_PCM_16BIT)
            require(minIn > 0 && minOut > 0) { "Устройство не поддерживает аудио 48 кГц" }
            val rec = AudioRecord.Builder().setAudioSource(MediaRecorder.AudioSource.VOICE_COMMUNICATION)
                .setAudioFormat(AudioFormat.Builder().setSampleRate(RATE).setChannelMask(AudioFormat.CHANNEL_IN_MONO)
                    .setEncoding(AudioFormat.ENCODING_PCM_16BIT).build())
                .setBufferSizeInBytes(maxOf(minIn * 2, FRAME_BYTES * 4)).build()
            val out = AudioTrack.Builder().setAudioAttributes(AudioAttributes.Builder()
                .setUsage(AudioAttributes.USAGE_VOICE_COMMUNICATION).setContentType(AudioAttributes.CONTENT_TYPE_SPEECH).build())
                .setAudioFormat(AudioFormat.Builder().setSampleRate(RATE).setChannelMask(AudioFormat.CHANNEL_OUT_MONO)
                    .setEncoding(AudioFormat.ENCODING_PCM_16BIT).build())
                .setBufferSizeInBytes(maxOf(minOut * 2, FRAME_BYTES * 4)).setTransferMode(AudioTrack.MODE_STREAM).build()
            recorder = rec; player = out
            if (AcousticEchoCanceler.isAvailable()) aec = AcousticEchoCanceler.create(rec.audioSessionId)?.apply { enabled = true }
            if (NoiseSuppressor.isAvailable()) ns = NoiseSuppressor.create(rec.audioSessionId)?.apply { enabled = true }
            rec.startRecording(); out.play()
            captureThread = Thread(::captureLoop, "clp-android-capture").also { it.start() }
            playbackThread = Thread(::playbackLoop, "clp-android-playback").also { it.start() }
            report("Микрофон и звук подключены · Opus 48 кГц")
        } catch (e: Exception) {
            running.set(false); releaseAudio()
            throw e
        }
    }

    private fun captureLoop() {
        val enc = try { OpusEncoder(RATE, 1, OpusApplication.OPUS_APPLICATION_VOIP).apply {
            setBitrate(64_000); setBandwidth(OpusBandwidth.OPUS_BANDWIDTH_FULLBAND); setComplexity(5)
            setUseVBR(true); setUseConstrainedVBR(true)
        } } catch (e: Exception) { report("Не удалось запустить кодек Opus: ${e.message}"); running.set(false); return }
        val pcm = ShortArray(FRAME_SAMPLES)
        val encoded = ByteArray(ClpWire.MAX_PAYLOAD)
        while (running.get()) {
            var read = 0
            while (read < pcm.size && running.get()) {
                val n = recorder?.read(pcm, read, pcm.size - read, AudioRecord.READ_BLOCKING) ?: -1
                if (n <= 0) { report("Не удалось прочитать аудиопоток микрофона"); running.set(false); break }
                read += n
            }
            if (!running.get()) break
            try {
                if (muted) pcm.fill(0)
                val n = enc.encode(pcm, 0, FRAME_SAMPLES, encoded, 0, encoded.size)
                if (n > 0) sendOpus(encoded.copyOf(n))
            } catch (e: Exception) { report("Ошибка кодирования Opus: ${e.message}"); running.set(false) }
        }
    }

    private fun playbackLoop() {
        val dec = try { OpusDecoder(RATE, 1) } catch (e: Exception) { report("Не удалось запустить декодер Opus: ${e.message}"); running.set(false); return }
        val pcm = ShortArray(FRAME_SAMPLES)
        // Hold one extra 20 ms packet before playout. This absorbs small WSS arrival jitter.
        var pending: ByteArray? = null
        var prefetched: ByteArray? = null
        var primed = false
        var nextFrameAt = 0L
        val emptyPacket = ByteArray(0)
        while (running.get()) {
            if (!primed) {
                pending = try { received.poll(200, TimeUnit.MILLISECONDS) } catch (_: InterruptedException) { return }
                if (pending == null) continue
                prefetched = try { received.poll(20, TimeUnit.MILLISECONDS) } catch (_: InterruptedException) { return }
                nextFrameAt = System.nanoTime()
                primed = true
            }
            val packet = pending
            pending = prefetched ?: try { received.poll() } catch (_: InterruptedException) { return }
            prefetched = null
            try {
                // Empty Opus input asks the decoder to conceal one lost/delayed frame (PLC).
                val encoded = packet ?: emptyPacket
                val n = dec.decode(encoded, 0, encoded.size, pcm, 0, FRAME_SAMPLES, false)
                if (n > 0) player?.write(pcm, 0, n, AudioTrack.WRITE_BLOCKING)
            } catch (_: Exception) {
                // Preserve the playout cadence and mask a damaged frame when possible.
                try {
                    val n = dec.decode(emptyPacket, 0, 0, pcm, 0, FRAME_SAMPLES, false)
                    if (n > 0) player?.write(pcm, 0, n, AudioTrack.WRITE_BLOCKING)
                } catch (_: Exception) { /* The next valid Opus frame can recover. */ }
            }

            nextFrameAt += FRAME_NANOS
            val remaining = nextFrameAt - System.nanoTime()
            if (remaining > 0) {
                try { TimeUnit.NANOSECONDS.sleep(remaining) } catch (_: InterruptedException) { return }
            } else if (-remaining > FRAME_NANOS * 2) {
                // Don't let a stalled consumer build seconds of latency after the audio thread resumes.
                nextFrameAt = System.nanoTime()
            }
        }
    }

    override fun close() {
        running.set(false)
        try { recorder?.stop() } catch (_: Exception) { }
        playbackThread?.interrupt()
        captureThread?.join(500); playbackThread?.join(500)
        releaseAudio()
    }

    private fun releaseAudio() {
        try { recorder?.stop() } catch (_: Exception) { }
        try { player?.pause(); player?.flush(); player?.stop() } catch (_: Exception) { }
        aec?.release(); ns?.release(); recorder?.release(); player?.release()
        try {
            focusRequest?.let { audioManager?.abandonAudioFocusRequest(it) }
            val original = originalCommunicationDeviceId?.let { id ->
                audioManager?.availableCommunicationDevices?.firstOrNull { it.id == id }
            }
            if (original != null) audioManager?.setCommunicationDevice(original)
            else audioManager?.clearCommunicationDevice()
            audioManager?.mode = originalAudioMode
        } catch (_: Exception) { }
        aec = null; ns = null; recorder = null; player = null
        audioManager = null; focusRequest = null; originalCommunicationDeviceId = null; speakerSelected = false
    }

    companion object { private const val RATE = 48_000; private const val FRAME_SAMPLES = 960; private const val FRAME_BYTES = FRAME_SAMPLES * 2; private const val FRAME_NANOS = 20_000_000L }
}
