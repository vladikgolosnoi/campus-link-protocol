package ru.vladikgolosnoi.clp

import android.content.Context
import android.os.SystemClock
import android.util.Base64
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okio.ByteString
import org.json.JSONObject
import java.nio.ByteBuffer
import java.nio.ByteOrder
import java.security.SecureRandom
import java.util.concurrent.TimeUnit
import java.util.concurrent.Executors
import java.util.concurrent.atomic.AtomicBoolean

internal class CallController(private val context: Context, private val status: (String) -> Unit, private val state: (Boolean) -> Unit) {
    private val http = OkHttpClient.Builder().pingInterval(20, TimeUnit.SECONDS).build()
    private val closed = AtomicBoolean(false)
    private var socket: WebSocket? = null
    private var crypto: ClpCrypto? = null
    private var audio: AudioPump? = null
    private var helloSequence = 0L
    @Volatile private var helloReceived = false
    @Volatile private var helloAcked = false
    private var remoteHelloSequence = 0L
    private var remoteHelloPacket: ByteArray? = null
    private var fingerprint = ""
    private val startedAt = SystemClock.elapsedRealtimeNanos()
    private var lastHelloSent = 0L
    private val keepAlive = Executors.newSingleThreadScheduledExecutor()

    fun connect(signalUrl: String, room: String, name: String) {
        require(signalUrl.startsWith("wss://")) { "Адрес сервера должен начинаться с wss://" }
        val local = ClpCrypto.create(room, ClpCrypto.stableIdentity(context))
        crypto = local
        val salt = ByteArray(28).also { SecureRandom().nextBytes(it) }
        val ufrag = Base64.encodeToString(salt.copyOfRange(0, 7), Base64.NO_PADDING or Base64.NO_WRAP or Base64.URL_SAFE)
        val pwd = Base64.encodeToString(salt.copyOfRange(7, 28), Base64.NO_PADDING or Base64.NO_WRAP or Base64.URL_SAFE)
        val join = JSONObject().apply {
            put("type", "join"); put("id", local.peerId); put("room", local.room); put("name", name.take(32).ifBlank { "Участник" })
            put("publicKey", local.publicKey.hex()); put("identityKey", local.identityKey.hex()); put("identitySignature", local.identitySignature.hex())
            put("registrationKey", local.registrationKey.hex()); put("registrationSignature", local.registrationSignature.hex())
            put("candidates", org.json.JSONArray()); put("candidateInfo", org.json.JSONArray())
            put("iceUfrag", ufrag); put("icePwd", pwd)
        }
        val request = Request.Builder().url(signalUrl).header("User-Agent", "CLP-Mobile/0.1.1").build()
        socket = http.newWebSocket(request, object : WebSocketListener() {
            override fun onOpen(webSocket: WebSocket, response: Response) {
                webSocket.send(join.toString())
                status("Подключились к серверу · ждём собеседника")
            }
            override fun onMessage(webSocket: WebSocket, text: String) = handleSignal(text)
            override fun onMessage(webSocket: WebSocket, bytes: ByteString) = handlePacket(bytes.toByteArray())
            override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                if (!closed.get()) { status("Ошибка соединения: ${t.message ?: "проверьте сервер и интернет"}"); stop() }
            }
            override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                if (!closed.get()) { status("Соединение закрыто: ${reason.ifBlank { "собеседник отключился" }}"); stop() }
            }
        })
        keepAlive.scheduleWithFixedDelay({
            if (closed.get()) return@scheduleWithFixedDelay
            try {
                socket?.send(JSONObject().put("type", "ping").toString())
                if (!helloAcked && crypto != null) sendHello()
            } catch (_: Exception) { }
        }, 10, 10, TimeUnit.SECONDS)
    }

    private fun handleSignal(text: String) {
        try {
            val msg = JSONObject(text)
            when (msg.optString("type")) {
                "waiting" -> status("Комната создана · ожидаем второго участника")
                "error" -> { status("Сервер отклонил запрос: ${msg.optString("error")}"); stop() }
                "peer-left" -> { status("Собеседник отключился"); stop() }
                "peer" -> {
                    val fields = mapOf("peerId" to msg.getString("peerId"), "publicKey" to msg.getString("publicKey"),
                        "identityKey" to msg.getString("identityKey"), "identitySignature" to msg.getString("identitySignature"), "sessionId" to msg.getString("sessionId"))
                    fingerprint = crypto!!.initPeer(fields)
                    status("Проверка личности: отпечаток $fingerprint · сверьте его с собеседником")
                    sendHello()
                }
                "pong" -> Unit
            }
        } catch (e: Exception) { status("Ошибка сигнализации CLP: ${e.message ?: "неверный ответ сервера"}") }
    }

    private fun sendHello() {
        if (closed.get() || helloAcked || SystemClock.elapsedRealtime() - lastHelloSent < 450) return
        try {
            val packet = crypto!!.seal(ClpWire.TYPE_HANDSHAKE, 0, ClpWire.hello(48_000), SystemClock.elapsedRealtimeNanos() - startedAt)
            helloSequence = ByteBuffer.wrap(packet, 24, 8).order(ByteOrder.BIG_ENDIAN).long
            socket?.send(ByteString.of(*packet)); lastHelloSent = SystemClock.elapsedRealtime()
        } catch (e: Exception) { status("Не удалось согласовать профиль CLP: ${e.message}"); stop() }
    }

    private fun handlePacket(packet: ByteArray) {
        if (closed.get()) return
        try {
            if (remoteHelloPacket?.contentEquals(packet) == true) {
                sendAck(remoteHelloSequence)
                return
            }
            val (header, payload) = crypto?.open(packet) ?: return
            when (header.type) {
                ClpWire.TYPE_HANDSHAKE -> {
                    require(ClpWire.parseHello(payload) == 48_000) { "Собеседник не поддерживает аудио Opus 48 кГц" }
                    helloReceived = true
                    remoteHelloSequence = header.sequence
                    remoteHelloPacket = packet.copyOf()
                    sendAck(remoteHelloSequence)
                    startAudioIfReady()
                }
                ClpWire.TYPE_ACK -> {
                    if (payload.size == 8 && ByteBuffer.wrap(payload).order(ByteOrder.BIG_ENDIAN).long == helloSequence) {
                        helloAcked = true; startAudioIfReady()
                    }
                }
                ClpWire.TYPE_AUDIO -> if (header.flags == ClpWire.FLAG_AUDIO_OPUS) audio?.receive(payload)
                ClpWire.TYPE_CLOSE -> stop()
            }
        } catch (e: Exception) {
            status("Защищённый пакет отклонён: ${e.message ?: "проверка целостности не пройдена"}")
        }
        if (!helloAcked && crypto != null) sendHello()
    }

    private fun startAudioIfReady() {
        if (!helloReceived || !helloAcked || audio != null || closed.get()) return
        try {
            audio = AudioPump(context, ::sendAudio) { status(it) }.also { it.start() }
            status("Звонок защищён · $fingerprint · Opus 48 кГц")
            state(true)
        } catch (e: Exception) { status("Не удалось включить звук: ${e.message}"); stop() }
    }

    private fun sendAudio(opus: ByteArray) {
        if (closed.get()) return
        try {
            val packet = crypto!!.seal(ClpWire.TYPE_AUDIO, ClpWire.FLAG_AUDIO_OPUS, opus, SystemClock.elapsedRealtimeNanos() - startedAt)
            val ws = socket ?: return
            if (ws.queueSize() < 96 * 1024) ws.send(ByteString.of(*packet))
        } catch (e: Exception) { status("Потеряно аудио: ${e.message}") }
    }

    private fun sendAck(sequence: Long) {
        val ack = ByteBuffer.allocate(8).order(ByteOrder.BIG_ENDIAN).putLong(sequence).array()
        val packet = crypto?.seal(ClpWire.TYPE_ACK, 0, ack, SystemClock.elapsedRealtimeNanos() - startedAt) ?: return
        socket?.send(ByteString.of(*packet))
    }

    fun toggleMute(): Boolean = audio?.toggleMuted() ?: false
    fun toggleSpeaker(): Boolean = audio?.toggleSpeaker() ?: false

    fun stop() {
        if (!closed.compareAndSet(false, true)) return
        try { audio?.close() } catch (_: Exception) { }
        audio = null
        try { socket?.send(JSONObject().put("type", "leave").toString()); socket?.close(1000, "Пользователь отключился") } catch (_: Exception) { }
        socket = null; state(false); keepAlive.shutdownNow(); http.dispatcher.executorService.shutdown()
    }

    private fun ByteArray.hex() = joinToString("") { "%02x".format(it) }
}
