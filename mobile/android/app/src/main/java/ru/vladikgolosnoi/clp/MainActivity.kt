package ru.vladikgolosnoi.clp

import android.Manifest
import android.app.Activity
import android.content.pm.PackageManager
import android.graphics.Color
import android.graphics.Typeface
import android.os.Bundle
import android.view.Gravity
import android.view.View
import android.view.WindowInsets
import android.view.inputmethod.InputMethodManager
import android.content.Context
import android.content.BroadcastReceiver
import android.content.Intent
import android.content.IntentFilter
import android.net.Uri
import android.widget.Button
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast

class MainActivity : Activity() {
    private lateinit var room: EditText
    private lateinit var server: EditText
    private lateinit var name: EditText
    private lateinit var status: TextView
    private lateinit var connect: Button
    private lateinit var mute: Button
    private lateinit var route: Button
    private lateinit var end: Button
    private val callReceiver = object : BroadcastReceiver() {
        override fun onReceive(context: Context?, intent: Intent?) {
            when (intent?.action) {
                CallForegroundService.ACTION_STATUS -> status.text = intent.getStringExtra(CallForegroundService.EXTRA_STATUS).orEmpty()
                CallForegroundService.ACTION_STATE -> {
                    val active = intent.getBooleanExtra(CallForegroundService.EXTRA_ACTIVE, false)
                    connect.isEnabled = !active; connect.text = if (active) "Вы подключены" else "Подключиться к звонку"
                    findViewWithTag("call-controls")?.visibility = if (active) View.VISIBLE else View.GONE
                }
            }
        }
    }
    private val preferences by lazy { getSharedPreferences("clp_mobile", MODE_PRIVATE) }
    private val purple = Color.rgb(115, 92, 250)
    private val dark = Color.rgb(24, 26, 34)
    private val surface = Color.rgb(37, 40, 51)
    private val light = Color.rgb(242, 243, 247)

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        window.statusBarColor = Color.TRANSPARENT; window.navigationBarColor = Color.TRANSPARENT
        window.isStatusBarContrastEnforced = false; window.isNavigationBarContrastEnforced = false
        window.setSoftInputMode(android.view.WindowManager.LayoutParams.SOFT_INPUT_ADJUST_RESIZE)
        buildScreen()
        applyInvite(intent)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        applyInvite(intent)
    }

    private fun applyInvite(source: Intent?) {
        if (source?.action == Intent.ACTION_VIEW) {
            val uri = source.data ?: return
            if (uri.scheme != "clp" || uri.host != "join") return
            uri.getQueryParameter("room")?.let { room.setText(it) }
            uri.getQueryParameter("signal")?.let { server.setText(it) }
            status.text = "Приглашение открыто · проверьте комнату и подключитесь"
        } else if (source?.action == "ru.vladikgolosnoi.clp.JOIN") {
            source.getStringExtra("room")?.let { room.setText(it) }
            source.getStringExtra("signal")?.let { server.setText(it) }
        }
    }

    override fun onStart() {
        super.onStart()
        val filter = IntentFilter().apply { addAction(CallForegroundService.ACTION_STATUS); addAction(CallForegroundService.ACTION_STATE) }
        registerReceiver(callReceiver, filter, Context.RECEIVER_NOT_EXPORTED)
    }

    override fun onStop() { unregisterReceiver(callReceiver); super.onStop() }

    private fun buildScreen() {
        val scroll = ScrollView(this).apply { setBackgroundColor(dark); isFillViewport = true }
        val page = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL; setPadding(dp(22), dp(28), dp(22), dp(28)); gravity = Gravity.CENTER_HORIZONTAL
        }
        scroll.addView(page)
        page.addView(label("CLP", 13, purple, true, top = 8))
        page.addView(label("Голосовой звонок", 28, light, true, top = 8))
        page.addView(label("Защищённое соединение · протокол CLP/10", 14, 0xffaeb2c0.toInt(), false, top = 8, bottom = 24))
        room = field("Код комнаты", preferences.getString("room", ClpCrypto.newRoom())!!, false)
        page.addView(room)
        val roomActions = row()
        roomActions.addView(button("Новый код") { room.setText(ClpCrypto.newRoom()) }, weight = 1f)
        roomActions.addView(button("Копировать") {
            val clipboard = getSystemService(CLIPBOARD_SERVICE) as android.content.ClipboardManager
            clipboard.setPrimaryClip(android.content.ClipData.newPlainText("Код комнаты CLP", room.text.toString()))
            Toast.makeText(this, "Код скопирован", Toast.LENGTH_SHORT).show()
        }, weight = 1f, marginStart = 8)
        roomActions.addView(button("Пригласить") {
            val link = Uri.Builder().scheme("clp").authority("join")
                .appendQueryParameter("room", room.text.toString())
                .appendQueryParameter("signal", server.text.toString()).build()
            val invitation = "CLP — защищённый звонок\nКомната: ${room.text}\nСервер: ${server.text}\nОткрыть приглашение: $link"
            val share = Intent(Intent.ACTION_SEND).setType("text/plain").putExtra(Intent.EXTRA_TEXT, invitation)
            startActivity(Intent.createChooser(share, "Пригласить в звонок CLP"))
        }, weight = 1f, marginStart = 8)
        page.addView(roomActions)
        server = field("wss://ваш-сервер/signal", preferences.getString("server", "")!!, false)
        page.addView(server)
        name = field("Ваше имя", preferences.getString("name", "Участник")!!, false)
        page.addView(name)
        status = label("Введите общий код комнаты и подключитесь к серверу.", 14, 0xffb7bbc8.toInt(), false, top = 18, bottom = 14)
        status.gravity = Gravity.CENTER
        status.setPadding(dp(12), dp(12), dp(12), dp(12)); status.setBackgroundColor(surface)
        page.addView(status)
        connect = button("Подключиться к звонку", purple) { connectCall() }
        page.addView(connect)
        val controls = row().apply { visibility = View.GONE }
        mute = button("Заглушить") {
            startService(Intent(this, CallForegroundService::class.java).setAction(CallForegroundService.ACTION_MUTE))
            this@MainActivity.mute.text = if (this@MainActivity.mute.text == "Заглушить") "Включить" else "Заглушить"
        }
        route = button("Вывод звука") {
            startService(Intent(this, CallForegroundService::class.java).setAction(CallForegroundService.ACTION_ROUTE))
        }
        end = button("Завершить", 0xff9f404d.toInt()) { finishCall() }
        controls.addView(mute, weight = 1f)
        controls.addView(route, weight = 1f, marginStart = 6)
        controls.addView(end, weight = 1f, marginStart = 6)
        page.addView(controls)
        page.addView(label("Оба участника используют одинаковый код комнаты и адрес WSS. Для звонка нужен интернет и доступ к микрофону.", 12, 0xff868b9c.toInt(), false, top = 28))
        setContentView(scroll)
        scroll.setOnApplyWindowInsetsListener { view, insets ->
            val bars = insets.getInsets(WindowInsets.Type.systemBars())
            view.setPadding(bars.left, bars.top, bars.right, bars.bottom)
            insets
        }
        scroll.requestApplyInsets()
        controls.tag = "call-controls"
    }

    private fun connectCall() {
        val endpoint = server.text.toString().trim(); val token = room.text.toString().trim(); val displayName = name.text.toString().trim()
        if (!endpoint.startsWith("wss://")) { status.text = "Адрес сервера должен начинаться с wss://"; return }
        if (token.length !in 26..32) { status.text = "Проверьте код комнаты CLP"; return }
        saveSettings(); hideKeyboard()
        val needed = arrayOf(Manifest.permission.RECORD_AUDIO, Manifest.permission.POST_NOTIFICATIONS)
        if (needed.any { checkSelfPermission(it) != PackageManager.PERMISSION_GRANTED }) {
            requestPermissions(needed, REQUEST_AUDIO)
            pendingConnect = true
            status.text = "Разрешите микрофон и, если хотите, уведомления о звонке."
            return
        }
        beginCall(endpoint, token, displayName)
    }

    private var pendingConnect = false
    override fun onRequestPermissionsResult(requestCode: Int, permissions: Array<out String>, results: IntArray) {
        super.onRequestPermissionsResult(requestCode, permissions, results)
        if (requestCode == REQUEST_AUDIO && pendingConnect) {
            pendingConnect = false
            if (checkSelfPermission(Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED) {
                beginCall(server.text.toString().trim(), room.text.toString().trim(), name.text.toString().trim())
            }
            else status.text = "Без разрешения микрофона голосовой звонок невозможен. Разрешите его в настройках Android."
        }
    }

    private fun beginCall(endpoint: String, token: String, displayName: String) {
        connect.isEnabled = false; connect.text = "Подключаемся…"
        val start = Intent(this, CallForegroundService::class.java).setAction(CallForegroundService.ACTION_START)
            .putExtra(CallForegroundService.EXTRA_SIGNAL, endpoint).putExtra(CallForegroundService.EXTRA_ROOM, token)
            .putExtra(CallForegroundService.EXTRA_NAME, displayName)
        try { startForegroundService(start) }
        catch (e: Exception) { status.text = e.message ?: "Не удалось начать звонок"; connect.isEnabled = true; connect.text = "Подключиться к звонку" }
    }

    private fun finishCall() {
        startService(Intent(this, CallForegroundService::class.java).setAction(CallForegroundService.ACTION_END))
        status.text = "Звонок завершён"
    }

    private fun saveSettings() { preferences.edit().putString("room", room.text.toString()).putString("server", server.text.toString()).putString("name", name.text.toString()).apply() }
    private fun hideKeyboard() { (getSystemService(Context.INPUT_METHOD_SERVICE) as InputMethodManager).hideSoftInputFromWindow(currentFocus?.windowToken, 0) }
    private fun label(text: String, size: Int, color: Int, bold: Boolean, top: Int = 0, bottom: Int = 0) = TextView(this).apply {
        this.text = text; textSize = size.toFloat(); setTextColor(color); if (bold) setTypeface(typeface, Typeface.BOLD)
        setPadding(0, dp(top), 0, dp(bottom)); gravity = Gravity.CENTER_VERTICAL
    }
    private fun field(hint: String, value: String, secret: Boolean): EditText = EditText(this).apply {
        this.hint = hint; setText(value); textSize = 15f; setTextColor(light); setHintTextColor(0xff898e9e.toInt())
        setPadding(dp(14), dp(8), dp(14), dp(8)); setSingleLine(true); setBackgroundColor(surface)
        inputType = if (secret) 1 else android.text.InputType.TYPE_CLASS_TEXT or android.text.InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS
        layoutParams = LinearLayout.LayoutParams(-1, dp(54)).apply { topMargin = dp(10) }
    }
    private fun row() = LinearLayout(this).apply { orientation = LinearLayout.HORIZONTAL; layoutParams = LinearLayout.LayoutParams(-1, -2).apply { topMargin = dp(8) } }
    private fun button(text: String, color: Int = surface, action: () -> Unit) = Button(this).apply {
        this.text = text; isAllCaps = false; setTextColor(light); setBackgroundColor(color); textSize = 14f; setPadding(dp(6), 0, dp(6), 0)
        setOnClickListener { action() }
    }
    private fun LinearLayout.addView(view: View, weight: Float, marginStart: Int = 0) {
        addView(view, LinearLayout.LayoutParams(0, dp(48), weight).apply { if (marginStart > 0) leftMargin = dp(marginStart) })
    }
    private fun findViewWithTag(tag: String): View? = (findViewById<View>(android.R.id.content) as? android.view.ViewGroup)?.let { root ->
        fun search(view: View): View? { if (view.tag == tag) return view; if (view is android.view.ViewGroup) for (i in 0 until view.childCount) search(view.getChildAt(i))?.let { return it }; return null }
        search(root)
    }
    private fun dp(value: Int) = (value * resources.displayMetrics.density).toInt()
    companion object { private const val REQUEST_AUDIO = 10 }
}
