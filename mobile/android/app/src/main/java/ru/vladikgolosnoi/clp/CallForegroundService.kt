package ru.vladikgolosnoi.clp

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.os.IBinder

internal class CallForegroundService : Service() {
    private var call: CallController? = null
    private val notifications by lazy { getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager }

    override fun onCreate() {
        super.onCreate()
        notifications.createNotificationChannel(
            NotificationChannel(CHANNEL_ID, "Звонок CLP", NotificationManager.IMPORTANCE_LOW).apply {
                description = "Состояние и управление текущим защищённым звонком"
                setSound(null, null); enableVibration(false)
            })
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        when (intent?.action) {
            ACTION_END -> endCall()
            ACTION_MUTE -> call?.toggleMute()?.let { update("Микрофон ${if (it) "выключен" else "включён"}") }
            ACTION_ROUTE -> call?.toggleSpeaker()?.let { update(if (it) "Звук идёт через динамик" else "Выбран маршрут звука Android") }
            ACTION_START -> {
                endCall(stopService = false)
                startForeground(NOTIFICATION_ID, notification("Подключение к серверу звонка…"))
                val endpoint = intent.getStringExtra(EXTRA_SIGNAL).orEmpty()
                val room = intent.getStringExtra(EXTRA_ROOM).orEmpty()
                val name = intent.getStringExtra(EXTRA_NAME).orEmpty()
                call = CallController(this, ::update) { active ->
                    sendBroadcast(Intent(ACTION_STATE).setPackage(packageName).putExtra(EXTRA_ACTIVE, active))
                    if (!active && call != null) endCall()
                }
                try { call?.connect(endpoint, room, name) }
                catch (e: Exception) { update(e.message ?: "Не удалось подключиться"); endCall() }
            }
        }
        return START_NOT_STICKY
    }

    private fun update(text: String) {
        if (checkSelfPermission(android.Manifest.permission.POST_NOTIFICATIONS) == android.content.pm.PackageManager.PERMISSION_GRANTED) {
            notifications.notify(NOTIFICATION_ID, notification(text))
        }
        sendBroadcast(Intent(ACTION_STATUS).setPackage(packageName).putExtra(EXTRA_STATUS, text))
    }

    private fun notification(text: String): Notification {
        val endIntent = Intent(this, CallForegroundService::class.java).setAction(ACTION_END)
        val endPending = PendingIntent.getService(this, 1, endIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE)
        val openIntent = Intent(this, MainActivity::class.java)
        val openPending = PendingIntent.getActivity(this, 2, openIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE)
        val builder = Notification.Builder(this, CHANNEL_ID)
        return builder.setSmallIcon(R.drawable.ic_clp_notification)
            .setContentTitle("CLP · звонок")
            .setContentText(text)
            .setContentIntent(openPending)
            .setOngoing(true)
            .addAction(Notification.Action.Builder(null, "Завершить", endPending).build())
            .build()
    }

    private fun endCall(stopService: Boolean = true) {
        val old = call; call = null
        old?.stop()
        stopForeground(STOP_FOREGROUND_REMOVE)
        sendBroadcast(Intent(ACTION_STATE).setPackage(packageName).putExtra(EXTRA_ACTIVE, false))
        if (stopService) stopSelf()
    }

    override fun onBind(intent: Intent?): IBinder? = null

    companion object {
        const val ACTION_START = "ru.vladikgolosnoi.clp.CALL_START"
        const val ACTION_END = "ru.vladikgolosnoi.clp.CALL_END"
        const val ACTION_MUTE = "ru.vladikgolosnoi.clp.CALL_MUTE"
        const val ACTION_ROUTE = "ru.vladikgolosnoi.clp.CALL_ROUTE"
        const val ACTION_STATUS = "ru.vladikgolosnoi.clp.CALL_STATUS"
        const val ACTION_STATE = "ru.vladikgolosnoi.clp.CALL_STATE"
        const val EXTRA_SIGNAL = "signal"
        const val EXTRA_ROOM = "room"
        const val EXTRA_NAME = "name"
        const val EXTRA_STATUS = "status"
        const val EXTRA_ACTIVE = "active"
        private const val CHANNEL_ID = "clp_call"
        private const val NOTIFICATION_ID = 101
    }
}
