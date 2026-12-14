param([switch]$SelfCheck)

Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing
Add-Type -TypeDefinition @'
using System;
using System.Collections.Concurrent;
using System.Diagnostics;
using System.Text;
public sealed class CLPLineSink {
    public readonly ConcurrentQueue<string> Lines = new ConcurrentQueue<string>();
    public readonly DataReceivedEventHandler Handler;
    public CLPLineSink() {
        Handler = (sender, args) => { if (args.Data != null) Lines.Enqueue(args.Data); };
    }
    public static string Quote(string value) {
        var result = new StringBuilder("\"");
        int slashes = 0;
        foreach (char c in value) {
            if (c == '\\') { slashes++; continue; }
            if (c == '"') {
                result.Append('\\', slashes * 2 + 1).Append('"');
                slashes = 0;
                continue;
            }
            result.Append('\\', slashes).Append(c);
            slashes = 0;
        }
        result.Append('\\', slashes * 2).Append('"');
        return result.ToString();
    }
}
'@

$ErrorActionPreference = 'Stop'
$script:exe = @((Join-Path $PSScriptRoot 'clp.exe'), (Join-Path $PSScriptRoot 'dist\CLP10-Windows-x64\clp.exe'), (Join-Path $PSScriptRoot 'bin\clp.exe')) | Where-Object { Test-Path -LiteralPath $_ } | Select-Object -First 1
if (-not $script:exe) { [Windows.Forms.MessageBox]::Show('clp.exe не найден рядом с приложением.', 'CLP') | Out-Null; exit 1 }
$script:identityDir = Join-Path $env:APPDATA 'CLP'
$script:identityFile = Join-Path $script:identityDir 'identity.key'
$script:settingsFile = Join-Path $script:identityDir 'settings.json'
$script:processes = [Collections.ArrayList]::new()
$script:callProcess = $null
$script:listenProcess = $null
$script:serverProcess = $null
$script:dark = [Drawing.Color]::FromArgb(19, 25, 38)
$script:panel = [Drawing.Color]::FromArgb(28, 37, 54)
$script:field = [Drawing.Color]::FromArgb(37, 48, 67)
$script:light = [Drawing.Color]::FromArgb(238, 243, 249)
$script:muted = [Drawing.Color]::FromArgb(163, 178, 199)
$script:accent = [Drawing.Color]::FromArgb(52, 211, 153)

function Make-Label($parent, [string]$text, [int]$x, [int]$y, [int]$w, [int]$h = 25, [int]$size = 10) {
    $item = [Windows.Forms.Label]::new()
    $item.Text = $text; $item.Location = [Drawing.Point]::new($x,$y); $item.Size = [Drawing.Size]::new($w,$h)
    $item.ForeColor = $script:muted; $item.Font = [Drawing.Font]::new('Segoe UI',$size)
    $parent.Controls.Add($item); return $item
}
function Make-Text($parent, [int]$x, [int]$y, [int]$w, [string]$value = '') {
    $item = [Windows.Forms.TextBox]::new()
    $item.Location = [Drawing.Point]::new($x,$y); $item.Size = [Drawing.Size]::new($w,31)
    $item.Text = $value; $item.BackColor = $script:field; $item.ForeColor = $script:light
    $item.BorderStyle = 'FixedSingle'; $item.Font = [Drawing.Font]::new('Segoe UI',11)
    $parent.Controls.Add($item); return $item
}
function Make-Button($parent, [string]$text, [int]$x, [int]$y, [int]$w, [bool]$primary = $false) {
    $item = [Windows.Forms.Button]::new()
    $item.Text = $text; $item.Location = [Drawing.Point]::new($x,$y); $item.Size = [Drawing.Size]::new($w,37)
    $item.FlatStyle = 'Flat'; $item.FlatAppearance.BorderSize = 0
    $item.BackColor = $(if ($primary) { $script:accent } else { $script:field })
    $item.ForeColor = $(if ($primary) { $script:dark } else { $script:light })
    $item.Font = [Drawing.Font]::new('Segoe UI',10,[Drawing.FontStyle]::Bold)
    $parent.Controls.Add($item); return $item
}
function Make-Combo($parent, [int]$x, [int]$y, [int]$w) {
    $item = [Windows.Forms.ComboBox]::new(); $item.DropDownStyle = 'DropDownList'
    $item.Location = [Drawing.Point]::new($x,$y); $item.Size = [Drawing.Size]::new($w,30)
    $item.BackColor = $script:field; $item.ForeColor = $script:light; $item.Font = [Drawing.Font]::new('Segoe UI',10)
    $parent.Controls.Add($item); return $item
}
function Make-Check($parent, [string]$text, [int]$x, [int]$y, [int]$w) {
    $item = [Windows.Forms.CheckBox]::new(); $item.Text = $text
    $item.Location = [Drawing.Point]::new($x,$y); $item.Size = [Drawing.Size]::new($w,28)
    $item.ForeColor = $script:light; $item.Font = [Drawing.Font]::new('Segoe UI',10)
    $parent.Controls.Add($item); return $item
}
function Add-Event([string]$message) {
    $script:events.Items.Add(([DateTime]::Now.ToString('HH:mm:ss') + '  ' + $message)) | Out-Null
    $script:events.TopIndex = $script:events.Items.Count - 1
}
function Set-Status([string]$message) { $script:status.Text = $message; Add-Event $message }
function Start-CLP([string[]]$arguments, [string]$kind) {
    $info = [Diagnostics.ProcessStartInfo]::new()
    $info.FileName = $script:exe; $info.WorkingDirectory = Split-Path $script:exe
    $info.Arguments = [string]::Join(' ', [string[]]@($arguments | ForEach-Object { [CLPLineSink]::Quote($_) }))
    $info.UseShellExecute = $false; $info.CreateNoWindow = $true
    $info.RedirectStandardInput = $true; $info.RedirectStandardOutput = $true; $info.RedirectStandardError = $true
    $info.StandardOutputEncoding = [Text.Encoding]::UTF8; $info.StandardErrorEncoding = [Text.Encoding]::UTF8
    $process = [Diagnostics.Process]::new(); $process.StartInfo = $info
    $sink = [CLPLineSink]::new()
    $process.add_OutputDataReceived($sink.Handler); $process.add_ErrorDataReceived($sink.Handler)
    if (-not $process.Start()) { throw 'Не удалось запустить CLP.' }
    $process.BeginOutputReadLine(); $process.BeginErrorReadLine()
    $entry = [pscustomobject]@{ Process=$process; Sink=$sink; Kind=$kind; Exited=$false }
    [void]$script:processes.Add($entry)
    return $entry
}
function Stop-CLP($entry) {
    if (-not $entry -or $entry.Process.HasExited) { return }
    try { $entry.Process.StandardInput.WriteLine('/quit'); $entry.Process.StandardInput.Flush() } catch {}
    if (-not $entry.Process.WaitForExit(1500)) { try { $entry.Process.Kill() } catch {} }
}
function Ensure-Server {
    if ($script:serverProcess -and -not $script:serverProcess.Process.HasExited) { return }
    $socket = [Net.Sockets.TcpClient]::new()
    try { $socket.Connect('127.0.0.1',28787); return } catch {} finally { $socket.Close() }
    $script:serverProcess = Start-CLP @('server','-signal','127.0.0.1:28787','-udp','127.0.0.1:28788') 'server'
    Start-Sleep -Milliseconds 500
    if ($script:serverProcess.Process.HasExited) { throw 'Локальный сервер не запустился. Откройте вкладку «Журнал».' }
    Add-Event 'Локальный сервер запущен.'
}
function Refresh-Devices {
    $script:inputDevice.Items.Clear(); $script:outputDevice.Items.Clear()
    $script:inputDevice.Items.Add('По умолчанию (-1)') | Out-Null
    $script:outputDevice.Items.Add('По умолчанию (-1)') | Out-Null
    foreach ($line in (& $script:exe devices)) {
        if ($line -match '^Микрофон (\d+): (.+)$') { $script:inputDevice.Items.Add("$($matches[1]) — $($matches[2])") | Out-Null }
        if ($line -match '^Динамики (\d+): (.+)$') { $script:outputDevice.Items.Add("$($matches[1]) — $($matches[2])") | Out-Null }
    }
    $script:inputDevice.SelectedIndex = 0; $script:outputDevice.SelectedIndex = 0
}
function Device-ID($combo) {
    if ($combo.SelectedIndex -lt 1) { return '-1' }
    return ([string]$combo.SelectedItem).Split(' ')[0]
}
function Select-Device($combo, [string]$id) {
    if ($id -eq '-1') { $combo.SelectedIndex=0; return }
    for ($i=1; $i -lt $combo.Items.Count; $i++) {
        if (([string]$combo.Items[$i]).StartsWith("$id —")) { $combo.SelectedIndex=$i; return }
    }
}

$form = [Windows.Forms.Form]::new()
$form.Text = 'CLP — защищённые звонки'; $form.Size = [Drawing.Size]::new(980,720)
$form.MinimumSize = [Drawing.Size]::new(980,720); $form.MaximumSize = $form.MinimumSize
$form.StartPosition = 'CenterScreen'; $form.BackColor = $script:dark
$form.ForeColor = $script:light; $form.Font = [Drawing.Font]::new('Segoe UI',10)
$form.AutoScaleMode = 'Dpi'
$brand = Make-Label $form 'CLP  /  ЗАЩИЩЁННЫЕ ЗВОНКИ' 25 16 600 38 18
$brand.ForeColor = $script:light
$script:status = Make-Label $form 'Готов к звонку' 28 59 900 29 11
$script:status.ForeColor = $script:accent
$tabs = [Windows.Forms.TabControl]::new(); $tabs.Location = [Drawing.Point]::new(20,99); $tabs.Size = [Drawing.Size]::new(925,555)
$tabs.Font = [Drawing.Font]::new('Segoe UI',10,[Drawing.FontStyle]::Bold)
$form.Controls.Add($tabs)
foreach ($title in @('Звонок','Чат и данные','Настройки','Журнал')) {
    $page = [Windows.Forms.TabPage]::new(); $page.Text=$title; $page.BackColor=$script:panel; $page.ForeColor=$script:light; $tabs.TabPages.Add($page) | Out-Null
}
$callPage=$tabs.TabPages[0]; $chatPage=$tabs.TabPages[1]; $settingsPage=$tabs.TabPages[2]; $logPage=$tabs.TabPages[3]

Make-Label $callPage 'Адрес сервера звонка' 24 20 430 | Out-Null
$signal = Make-Text $callPage 24 47 600 'ws://127.0.0.1:28787/signal'
Make-Label $callPage 'Код комнаты' 24 96 400 | Out-Null
$room = Make-Text $callPage 24 122 410
$newRoom = Make-Button $callPage 'Создать код' 446 120 178
$copyRoom = Make-Button $callPage 'Скопировать код' 637 120 190
Make-Label $callPage 'Ваше имя' 24 173 350 | Out-Null
$name = Make-Text $callPage 24 200 410 'Участник'
Make-Label $callPage 'Отпечаток собеседника (если известен)' 24 251 560 | Out-Null
$fingerprint = Make-Text $callPage 24 278 600
Make-Label $callPage 'Для проверки личности попросите собеседника открыть «Настройки» и показать отпечаток.' 24 314 830 36 9 | Out-Null
$connect = Make-Button $callPage 'Начать звонок' 24 365 225 $true
$hangup = Make-Button $callPage 'Завершить' 264 365 160
$selfTest = Make-Button $callPage 'Проверить свой голос' 440 365 250
Make-Label $callPage 'Что происходит' 24 420 450 28 11 | Out-Null
$script:events = [Windows.Forms.ListBox]::new(); $script:events.Location=[Drawing.Point]::new(24,449); $script:events.Size=[Drawing.Size]::new(850,72)
$script:events.BackColor=$script:field; $script:events.ForeColor=$script:light; $script:events.BorderStyle='None'; $callPage.Controls.Add($script:events)

Make-Label $chatPage 'Сообщения' 24 18 500 30 12 | Out-Null
$chatHistory=[Windows.Forms.TextBox]::new(); $chatHistory.Multiline=$true; $chatHistory.ReadOnly=$true
$chatHistory.ScrollBars='Vertical'; $chatHistory.Location=[Drawing.Point]::new(24,55); $chatHistory.Size=[Drawing.Size]::new(850,320)
$chatHistory.BackColor=$script:field; $chatHistory.ForeColor=$script:light; $chatHistory.Font=[Drawing.Font]::new('Segoe UI',10); $chatPage.Controls.Add($chatHistory)
$chatInput=Make-Text $chatPage 24 393 670
$sendButton=Make-Button $chatPage 'Отправить' 709 390 165 $true
Make-Label $chatPage 'Канал данных' 24 455 150 | Out-Null
$channelID=Make-Text $chatPage 167 454 80 '42'
$openChannel=Make-Button $chatPage 'Открыть канал' 264 452 240
$closeChannel=Make-Button $chatPage 'Закрыть канал' 519 452 180
$channelMode=Make-Combo $chatPage 710 456 164
@('Надёжный по порядку','Надёжный без порядка','Без гарантии по порядку','Без гарантии и порядка') | ForEach-Object { $channelMode.Items.Add($_) | Out-Null }
$channelMode.SelectedIndex=0
$sendViaChannel=Make-Check $chatPage 'Отправлять через выбранный канал' 24 492 350

Make-Label $settingsPage 'Звук' 24 18 500 30 12 | Out-Null
Make-Label $settingsPage 'Микрофон' 24 62 350 | Out-Null
$script:inputDevice=Make-Combo $settingsPage 24 88 405
Make-Label $settingsPage 'Динамики / наушники' 450 62 350 | Out-Null
$script:outputDevice=Make-Combo $settingsPage 450 88 405
$refresh=Make-Button $settingsPage 'Обновить устройства' 24 132 220
Make-Label $settingsPage 'Качество звука' 24 188 360 | Out-Null
$profile=Make-Combo $settingsPage 24 214 405
$profile.Items.Add('Максимальное — 48 кГц') | Out-Null; $profile.Items.Add('Экономное — 16 кГц') | Out-Null; $profile.SelectedIndex=0
Make-Label $settingsPage 'Дополнительные возможности' 24 264 450 30 12 | Out-Null
$screen=Make-Check $settingsPage 'Показывать экран' 24 301 260
$camera=Make-Check $settingsPage 'Включить камеру' 290 301 260
$viewVideo=Make-Check $settingsPage 'Показывать видео собеседника' 550 301 310
Make-Label $settingsPage 'UDP адрес сервера (если известен)' 24 357 460 | Out-Null
$udp=Make-Text $settingsPage 24 384 405
$localServer=Make-Button $settingsPage 'Запустить локальный сервер' 450 382 265
$identityButton=Make-Button $settingsPage 'Показать мой отпечаток' 24 446 260
$ownFingerprint=Make-Text $settingsPage 300 448 420
$ownFingerprint.ReadOnly=$true

Make-Label $logPage 'Технический журнал' 24 16 500 30 12 | Out-Null
$log=[Windows.Forms.TextBox]::new(); $log.Multiline=$true; $log.ReadOnly=$true; $log.ScrollBars='Both'; $log.WordWrap=$false
$log.Location=[Drawing.Point]::new(24,53); $log.Size=[Drawing.Size]::new(850,400)
$log.BackColor=[Drawing.Color]::FromArgb(13,19,30); $log.ForeColor=$script:light; $log.Font=[Drawing.Font]::new('Consolas',9)
$logPage.Controls.Add($log)
$saveLog=Make-Button $logPage 'Сохранить журнал' 24 468 220
$copyLog=Make-Button $logPage 'Скопировать' 257 468 175

$newRoom.Add_Click({ $room.Text = (& $script:exe room | Out-String).Trim(); Set-Status 'Код комнаты создан. Передайте его собеседнику.' })
$copyRoom.Add_Click({ if ($room.Text.Trim() -match '^[A-Z2-7]{26}$') { [Windows.Forms.Clipboard]::SetText($room.Text.Trim()); Set-Status 'Код комнаты скопирован.' } else { Set-Status 'Сначала создайте или введите код комнаты.' } })
$refresh.Add_Click({ try { Refresh-Devices; Set-Status 'Список устройств обновлён.' } catch { Set-Status "Ошибка устройств: $_" } })
$localServer.Add_Click({ try { Ensure-Server; Set-Status 'Локальный сервер готов.' } catch { Set-Status "Ошибка сервера: $_" } })
$identityButton.Add_Click({
    try {
        [void](New-Item -ItemType Directory -Force -Path $script:identityDir)
        $result=(& $script:exe identity -file $script:identityFile | Out-String)
        if ($result -match 'отпечаток личности: ([0-9a-f]{24})') { $ownFingerprint.Text=$matches[1]; Set-Status 'Ваш отпечаток показан. Передайте его собеседнику отдельно от кода комнаты.' }
        else { throw 'Не удалось прочитать отпечаток.' }
    } catch { Set-Status "Ошибка личности: $_" }
})
$connect.Add_Click({
    try {
        if ($script:callProcess -and -not $script:callProcess.Process.HasExited) { throw 'Звонок уже запущен.' }
        $uri=$null
        if (-not [Uri]::TryCreate($signal.Text.Trim(),[UriKind]::Absolute,[ref]$uri) -or $uri.Scheme -notin @('ws','wss') -or $uri.AbsolutePath -ne '/signal') { throw 'Введите адрес ws:// или wss:// с окончанием /signal.' }
        if ($room.Text.Trim() -notmatch '^[A-Z2-7]{26}$') { throw 'Создайте или введите код комнаты из 26 символов.' }
        if (-not $name.Text.Trim()) { throw 'Введите имя.' }
        $pin=($fingerprint.Text.Trim() -replace '[:\s-]','')
        if ($pin -and $pin -notmatch '^[0-9a-fA-F]{24}$') { throw 'Отпечаток должен содержать 24 шестнадцатеричных символа.' }
        $relay=$udp.Text.Trim(); if (-not $relay) { $relay='127.0.0.1:9' }
        $codec=$(if ($profile.SelectedIndex -eq 1) {'wideband16k'} else {'fullband48k'})
        [void](New-Item -ItemType Directory -Force -Path $script:identityDir)
        $args=@('call','-signal',$signal.Text.Trim(),'-udp',$relay,'-room',$room.Text.Trim(),'-name',$name.Text.Trim(),'-identity-file',$script:identityFile,'-audio-profile',$codec,'-input-device',(Device-ID $script:inputDevice),'-output-device',(Device-ID $script:outputDevice))
        if ($pin) { $args += @('-verify-fingerprint',$pin) }
        if ($screen.Checked) { $args += '-share-screen' }
        if ($camera.Checked) { $args += '-share-camera' }
        if ($viewVideo.Checked) { $args += '-view-video' }
        $script:callProcess=Start-CLP $args 'call'
        Set-Status 'Соединяемся с комнатой…'
    } catch { Set-Status "Не удалось начать звонок: $_" }
})
$hangup.Add_Click({ Stop-CLP $script:callProcess; Stop-CLP $script:listenProcess; $script:callProcess=$null; $script:listenProcess=$null; Set-Status 'Звонок завершён.' })
$selfTest.Add_Click({
    try {
        if ($script:callProcess -and -not $script:callProcess.Process.HasExited) { throw 'Сначала завершите текущий звонок.' }
        if ($script:listenProcess -and -not $script:listenProcess.Process.HasExited) { throw 'Сначала завершите предыдущую проверку.' }
        Ensure-Server
        $testRoom=(& $script:exe room | Out-String).Trim()
        $codec=$(if ($profile.SelectedIndex -eq 1) {'wideband16k'} else {'fullband48k'})
        $base=@('call','-signal','ws://127.0.0.1:28787/signal','-udp','127.0.0.1:28788','-stun=','-room',$testRoom,'-audio-profile',$codec)
        $script:callProcess=Start-CLP ($base+@('-name','Микрофон','-input-device',(Device-ID $script:inputDevice),'-no-playback')) 'call'
        Start-Sleep -Milliseconds 250
        $script:listenProcess=Start-CLP ($base+@('-name','Прослушивание','-output-device',(Device-ID $script:outputDevice),'-mute')) 'listen'
        Set-Status 'Проверка звука запущена. Скажите фразу в микрофон; слушайте в наушниках.'
    } catch { Set-Status "Не удалось проверить звук: $_" }
})
$sendButton.Add_Click({
    if (-not $script:callProcess -or $script:callProcess.Process.HasExited) { Set-Status 'Сначала подключитесь к звонку.'; return }
    $text=$chatInput.Text.Trim(); if (-not $text) { return }
    try { $line=$(if ($sendViaChannel.Checked) { "/send $($channelID.Text) $text" } else { $text }); $script:callProcess.Process.StandardInput.WriteLine($line); $script:callProcess.Process.StandardInput.Flush(); $chatHistory.AppendText("Вы: $text`r`n"); $chatInput.Clear() } catch { Set-Status "Не удалось отправить сообщение: $_" }
})
$chatInput.Add_KeyDown({ if ($_.KeyCode -eq 'Enter') { $sendButton.PerformClick(); $_.SuppressKeyPress=$true } })
$openChannel.Add_Click({
    if (-not $script:callProcess -or $script:callProcess.Process.HasExited) { Set-Status 'Сначала подключитесь к звонку.'; return }
    if ($channelID.Text -notmatch '^\d{1,5}$' -or [int]$channelID.Text -lt 1 -or [int]$channelID.Text -gt 65535) { Set-Status 'Номер канала: от 1 до 65535.'; return }
    $mode=@('reliable-ordered','reliable-unordered','unreliable-ordered','unreliable-unordered')[$channelMode.SelectedIndex]
    $script:callProcess.Process.StandardInput.WriteLine("/channel $($channelID.Text) $mode gui")
    $script:callProcess.Process.StandardInput.Flush()
    Set-Status 'Запрос на открытие канала отправлен.'
})
$closeChannel.Add_Click({
    if ($script:callProcess -and -not $script:callProcess.Process.HasExited) { $script:callProcess.Process.StandardInput.WriteLine("/close $($channelID.Text)"); $script:callProcess.Process.StandardInput.Flush() }
})
$saveLog.Add_Click({ $dialog=[Windows.Forms.SaveFileDialog]::new(); $dialog.Filter='Текстовый журнал (*.txt)|*.txt'; $dialog.FileName='clp-журнал.txt'; if ($dialog.ShowDialog() -eq 'OK') { [IO.File]::WriteAllText($dialog.FileName,$log.Text,[Text.Encoding]::UTF8); Set-Status 'Журнал сохранён.' } })
$copyLog.Add_Click({ if ($log.Text) { [Windows.Forms.Clipboard]::SetText($log.Text); Set-Status 'Журнал скопирован.' } })

$timer=[Windows.Forms.Timer]::new(); $timer.Interval=180
$timer.Add_Tick({
    foreach ($entry in @($script:processes)) {
        $line=''
        while ($entry.Sink.Lines.TryDequeue([ref]$line)) {
            $log.AppendText("[$($entry.Kind)] $line`r`n")
            if ($line -match 'Прямое UDP P2P соединение установлено') { Set-Status 'Звонок подключён напрямую.' }
            elseif ($line -match 'CLP_RELAY_FALLBACK|CLP_WEBSOCKET_RELAY_FALLBACK') { Set-Status 'Звонок подключён через сервер.' }
            elseif ($line -match 'CLP/10 защищённая сессия создана') { Set-Status 'Защищённое соединение с собеседником установлено.' }
            elseif ($line -match 'CLP_AUDIO_PLAYBACK_FIRST_FRAME') { Set-Status 'Звук работает.' }
            elseif ($line -match 'Собеседник.*: (.+)$') { $chatHistory.AppendText("Собеседник: $($matches[1])`r`n") }
            elseif ($line -match 'Приглашение принято|ждём второго участника') { Set-Status 'Ждём собеседника…' }
            elseif ($line -match 'Отпечаток собеседника проверен') { Add-Event 'Личность собеседника подтверждена.' }
        }
        if (-not $entry.Exited -and $entry.Process.HasExited) {
            $entry.Exited=$true
            if ($entry.Kind -eq 'call' -and $script:callProcess -eq $entry) {
                Set-Status $(if ($entry.Process.ExitCode -eq 0) { 'Звонок завершён.' } else { 'Связь прервалась. Причина записана в «Журнале».' })
            }
            elseif ($entry.Kind -eq 'listen' -and $entry.Process.ExitCode -ne 0) { Add-Event 'Проверка звука остановилась с ошибкой. Откройте «Журнал».' }
            elseif ($entry.Kind -eq 'server' -and $entry.Process.ExitCode -ne 0) { Add-Event 'Локальный сервер остановился с ошибкой. Откройте «Журнал».' }
        }
    }
})
$form.Add_FormClosing({
    try {
        [void](New-Item -ItemType Directory -Force -Path $script:identityDir)
        $preferences = [ordered]@{
            signal = $signal.Text.Trim(); name = $name.Text.Trim(); udp = $udp.Text.Trim()
            inputDevice = (Device-ID $script:inputDevice); outputDevice = (Device-ID $script:outputDevice)
            profile = [int]$profile.SelectedIndex; screen = [bool]$screen.Checked
            camera = [bool]$camera.Checked; viewVideo = [bool]$viewVideo.Checked
        }
        [IO.File]::WriteAllText($script:settingsFile,($preferences | ConvertTo-Json),[Text.Encoding]::UTF8)
    } catch {}
    $timer.Stop(); foreach ($entry in @($script:processes)) { Stop-CLP $entry }
})
Refresh-Devices
if (Test-Path -LiteralPath $script:settingsFile) {
    try {
        $preferences = Get-Content -LiteralPath $script:settingsFile -Raw -Encoding UTF8 | ConvertFrom-Json
        if ($preferences.signal) { $signal.Text = [string]$preferences.signal }
        if ($preferences.name) { $name.Text = [string]$preferences.name }
        if ($preferences.udp) { $udp.Text = [string]$preferences.udp }
        Select-Device $script:inputDevice ([string]$preferences.inputDevice)
        Select-Device $script:outputDevice ([string]$preferences.outputDevice)
        if ($preferences.profile -in @(0,1)) { $profile.SelectedIndex = [int]$preferences.profile }
        $screen.Checked = [bool]$preferences.screen; $camera.Checked = [bool]$preferences.camera; $viewVideo.Checked = [bool]$preferences.viewVideo
    } catch { Add-Event 'Настройки не загрузились. Используются значения по умолчанию.' }
}
if ($SelfCheck) {
    $room.Text = (& $script:exe room | Out-String).Trim()
    if ($room.Text -notmatch '^[A-Z2-7]{26}$' -or $tabs.TabPages.Count -ne 4) { throw 'Проверка интерфейса не прошла.' }
    $probe = Start-CLP @('room') 'проверка'
    if (-not $probe.Process.WaitForExit(3000) -or $probe.Process.ExitCode -ne 0) { throw 'Не удалось запустить встроенный CLP.' }
    Write-Output 'CLP_GUI_SELF_CHECK_OK'
    exit 0
}
$timer.Start()
[Windows.Forms.Application]::EnableVisualStyles()
[void]$form.ShowDialog()
