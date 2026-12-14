param([switch]$SelfCheck)

if (-not $PSScriptRoot -and $env:CLP_DESKTOP_DIR) { $PSScriptRoot = $env:CLP_DESKTOP_DIR }
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName PresentationFramework,PresentationCore,WindowsBase
Add-Type -TypeDefinition @'
using System;
using System.Collections.Concurrent;
using System.Diagnostics;
using System.Runtime.InteropServices;
using System.Text;
public sealed class CLPDesktopOutput {
    public readonly ConcurrentQueue<string> Lines = new ConcurrentQueue<string>();
    public readonly DataReceivedEventHandler Handler;
    public CLPDesktopOutput() { Handler = (sender, args) => { if (args.Data != null && Lines.Count < 4096) Lines.Enqueue(args.Data); }; }
    public static string Quote(string value) {
        var result = new StringBuilder("\"");
        int slashes = 0;
        foreach (char c in value) {
            if (c == '\\') { slashes++; continue; }
            if (c == '"') { result.Append('\\', slashes * 2 + 1).Append('"'); slashes = 0; continue; }
            result.Append('\\', slashes).Append(c); slashes = 0;
        }
        result.Append('\\', slashes * 2).Append('"');
        return result.ToString();
    }
    [DllImport("dwmapi.dll")]
    private static extern int DwmSetWindowAttribute(IntPtr hwnd, int attribute, ref int value, int size);
    public static void EnableDarkTitleBar(IntPtr hwnd) {
        int enabled = 1;
        try { if (DwmSetWindowAttribute(hwnd, 20, ref enabled, 4) != 0) DwmSetWindowAttribute(hwnd, 19, ref enabled, 4); }
        catch (DllNotFoundException) { }
    }
}
'@

$script:exe = @((Join-Path $PSScriptRoot 'clp.exe'), (Join-Path $PSScriptRoot 'dist\CLP10-Windows-x64\clp.exe'), (Join-Path $PSScriptRoot 'bin\clp.exe')) | Where-Object { Test-Path -LiteralPath $_ } | Select-Object -First 1
if (-not $script:exe) { [Windows.MessageBox]::Show('clp.exe не найден рядом с приложением.', 'CLP') | Out-Null; exit 1 }
$script:identityDir = Join-Path $env:APPDATA 'CLP'
if($env:CLP_DESKTOP_DATA_DIR){$script:identityDir=[IO.Path]::GetFullPath($env:CLP_DESKTOP_DATA_DIR)}
$script:identityFile = Join-Path $script:identityDir 'identity.key'
$script:settingsFile = Join-Path $script:identityDir 'desktop-settings.json'
$script:processes = [Collections.ArrayList]::new()
$script:callProcess = $null
$script:listenProcess = $null
$script:serverProcess = $null
$script:endingCall = $false
$script:microphoneMuted = $false
$script:identityVerified = $false
$script:callStartedAt = $null
$script:peerName = ''
$script:voiceTestActive = $false
$script:sessionReady = $false
$script:noticeUntil = $null
$script:chatRoom = ''

[xml]$markup = Get-Content -LiteralPath (Join-Path $PSScriptRoot 'CLP_DESKTOP.xaml') -Raw -Encoding UTF8
$reader = [Xml.XmlNodeReader]::new($markup)
$script:window = [Windows.Markup.XamlReader]::Load($reader)
try { $script:window.Icon = [Windows.Media.Imaging.BitmapFrame]::Create([Uri](Join-Path $PSScriptRoot 'CLP.ico')) } catch {}
$script:window.Add_SourceInitialized({ [CLPDesktopOutput]::EnableDarkTitleBar(([Windows.Interop.WindowInteropHelper]::new($script:window)).Handle) })
$script:ui = @{}
foreach ($node in $markup.SelectNodes('//*[@*[local-name()="Name"]]')) {
    $name = $node.GetAttribute('Name','http://schemas.microsoft.com/winfx/2006/xaml')
    if ($name) { $script:ui[$name] = $script:window.FindName($name) }
}
if (-not $script:ui.StartCall -or -not $script:ui.LogBox) { throw 'Не удалось загрузить элементы интерфейса.' }

function Set-Status([string]$message, [string]$detail = '') {
    if($message -match 'сохранены|сохранён|скопирован|загружен') {
        $script:ui.NoticeText.Text=$message + $(if($detail){". $detail"}else{''})
        $script:ui.NoticeBar.Visibility='Visible'; $script:noticeUntil=[DateTime]::Now.AddSeconds(8)
        return
    }
    $script:ui.CallStatus.Text = $message
    $script:ui.TopStatus.Text = $message
    $script:ui.SideStatus.Text = '●  ' + $message
    $script:ui.SideStatus.Foreground=[Windows.Media.BrushConverter]::new().ConvertFromString($(if($message -match 'не удалось|не запуст|недоступ|прервал|ошиб'){'#F08084'}else{'#43B581'}))
    if ($detail) { $script:ui.CallDetail.Text = $detail }
    $script:ui.ActiveEyebrow.Text = $message.ToUpperInvariant()
    if ($detail) { $script:ui.ActiveSubstatus.Text = $detail }
    if($message -match 'не удалось|не запуст|не отправлено|недоступ|прервал|ошиб|нет активного|сохранены|сохранён|скопирован|загружен') {
        $script:ui.NoticeText.Text=$message + $(if($detail){". $detail"}else{''})
        $script:ui.NoticeBar.Visibility='Visible'
        $script:noticeUntil=[DateTime]::Now.AddSeconds(12)
    }
}
function Set-CallButtons([bool]$active) {
    $script:ui.ReconnectCall.Visibility='Collapsed'
    $script:sessionReady=$false
    $script:ui.SendMessage.IsEnabled=$false
    $script:ui.MessagePlaceholder.Text=$(if($active){'Ожидаем подключения собеседника…'}else{'Подключитесь к звонку, чтобы написать сообщение'})
    foreach ($name in @('HomeCreate','HomeJoin','WelcomeCreate','WelcomeJoin','RailCreate','HomeVoiceTest')) { $script:ui[$name].IsEnabled = -not $active }
    $script:ui.ConversationWelcome.Visibility=$(if ($active -or $script:ui.ChatHistory.Text) {'Collapsed'} else {'Visible'})
    $script:ui.StartCall.IsEnabled = -not $active
    $script:ui.TestVoice.IsEnabled = -not $active
    $script:ui.EndCall.IsEnabled = $active
    $script:ui.MuteCall.IsEnabled = $false
    $script:ui.ActiveMute.IsEnabled = $false; $script:ui.SidebarMute.IsEnabled = $false
    if (-not $active) { $script:microphoneMuted=$false; $script:ui.MuteCall.Content='Микрофон вкл.'; $script:ui.MuteCall.ToolTip='Нажмите, чтобы выключить микрофон'; $script:ui.ActiveMute.ToolTip='Микрофон включён' }
    foreach($control in @($script:ui.ActiveMute,$script:ui.SidebarMute)){$control.Background=[Windows.Media.BrushConverter]::new().ConvertFromString('#383A40')}
}
function Update-ServerHint {
    $address=$script:ui.SignalBox.Text.Trim(); $uri=$null
    if (-not [Uri]::TryCreate($address,[UriKind]::Absolute,[ref]$uri) -or $uri.Scheme -notin @('ws','wss') -or $uri.AbsolutePath -ne '/signal') {
        $script:ui.ServerHint.Text='Нужен адрес вида wss://домен/signal. Для этого ПК: ws://127.0.0.1:28787/signal.'
    } elseif ($uri.IsLoopback) {
        $script:ui.ServerHint.Text='Локальный адрес работает только на этом ПК. Для звонка через Интернет нужен общий сервер wss://…/signal.'
    } elseif ($uri.Scheme -eq 'ws') {
        $script:ui.ServerHint.Text='Для другого компьютера нужен защищённый адрес wss://…/signal.'
    } else {
        $script:ui.ServerHint.Text='Оба участника должны использовать этот адрес сервера и один код комнаты.'
    }
}
function Get-FriendlyError([string]$detail) {
    if ($detail -match 'currently supports two peers|two peers per call|комната занята|два участника') { return 'В этой комнате уже есть два участника. Создайте новый код и отправьте его собеседнику.' }
    if ($detail -match 'fingerprint|отпечаток') { return 'Отпечаток собеседника не совпал. Проверьте его и повторите звонок.' }
    if ($detail -match 'unencrypted ws|незашифрованный ws') { return 'Для другого компьютера используйте адрес wss://…/signal.' }
    if ($detail -match 'timed out waiting|время ожидания|ожидани|signal.*offline|refused|Сигнализация пока недоступна') { return 'Не удалось связаться с сервером или дождаться собеседника. Проверьте адрес и код комнаты.' }
    if ($detail -match 'microphone|speaker|Микрофон:|Динамики:|audio device|аудиоустройств') { return 'Проверьте выбранные микрофон и наушники в настройках.' }
    return 'Причина записана в журнале. Проверьте адрес сервера, код комнаты и настройки звука.'
}
function Add-Log([string]$kind, [string]$line) {
    $script:ui.LogBox.AppendText(('{0:HH:mm:ss} [{1}] {2}' -f [DateTime]::Now,$kind,$line) + "`r`n")
    if ($script:ui.LogBox.Text.Length -gt 500000) { $script:ui.LogBox.Text = $script:ui.LogBox.Text.Substring(100000) }
    $script:ui.LogBox.ScrollToEnd()
}
function Add-ChatMessage([string]$author,[string]$message,[bool]$own) {
    $script:ui.ConversationWelcome.Visibility='Collapsed'
    $script:ui.ChatHistory.AppendText("${author}: $message`r`n")
    if($script:ui.ChatHistory.Text.Length -gt 200000){$script:ui.ChatHistory.Text=$script:ui.ChatHistory.Text.Substring(100000)}
    $row=[Windows.Controls.Grid]::new(); $row.Margin=[Windows.Thickness]::new(0,0,0,20)
    $avatarColumn=[Windows.Controls.ColumnDefinition]::new(); $avatarColumn.Width=[Windows.GridLength]::new(48)
    [void]$row.ColumnDefinitions.Add($avatarColumn); [void]$row.ColumnDefinitions.Add([Windows.Controls.ColumnDefinition]::new())
    $avatar=[Windows.Controls.Border]::new(); $avatar.Width=36; $avatar.Height=36; $avatar.CornerRadius=[Windows.CornerRadius]::new(18); $avatar.VerticalAlignment='Top'; $avatar.HorizontalAlignment='Left'
    $avatar.Background=[Windows.Media.BrushConverter]::new().ConvertFromString($(if($own){'#5865F2'}else{'#3D4562'}))
    $letter=[Windows.Controls.TextBlock]::new(); $letter.Text=$author.Substring(0,1).ToUpperInvariant(); $letter.FontSize=16; $letter.FontWeight='SemiBold'; $letter.VerticalAlignment='Center'; $letter.HorizontalAlignment='Center'; $letter.Foreground=[Windows.Media.Brushes]::White; $avatar.Child=$letter
    [void]$row.Children.Add($avatar)
    $body=[Windows.Controls.StackPanel]::new(); [Windows.Controls.Grid]::SetColumn($body,1)
    $heading=[Windows.Controls.StackPanel]::new(); $heading.Orientation='Horizontal'
    $name=[Windows.Controls.TextBlock]::new(); $name.Text=$author; $name.FontWeight='SemiBold'; $name.FontSize=14
    $stamp=[Windows.Controls.TextBlock]::new(); $stamp.Text=[DateTime]::Now.ToString('HH:mm'); $stamp.FontSize=11; $stamp.Margin=[Windows.Thickness]::new(10,3,0,0); $stamp.Foreground=[Windows.Media.BrushConverter]::new().ConvertFromString('#949BA4')
    [void]$heading.Children.Add($name); [void]$heading.Children.Add($stamp); [void]$body.Children.Add($heading)
    $text=[Windows.Controls.TextBox]::new(); $text.Text=$message; $text.IsReadOnly=$true; $text.TextWrapping='Wrap'; $text.Background=[Windows.Media.Brushes]::Transparent; $text.BorderThickness=[Windows.Thickness]::new(0); $text.Padding=[Windows.Thickness]::new(0); $text.Margin=[Windows.Thickness]::new(0,4,0,0); $text.FontSize=15
    [void]$body.Children.Add($text); [void]$row.Children.Add($body); [void]$script:ui.MessageFeed.Children.Add($row)
    if($script:ui.MessageFeed.Children.Count -gt 300){$script:ui.MessageFeed.Children.RemoveAt(0)}
    $script:ui.FeedScroll.ScrollToEnd()
}
function Start-CLP([string[]]$arguments, [string]$kind) {
    $info = [Diagnostics.ProcessStartInfo]::new()
    $info.FileName = $script:exe
    $info.WorkingDirectory = Split-Path $script:exe
    $info.Arguments = [string]::Join(' ',[string[]]@($arguments | ForEach-Object { [CLPDesktopOutput]::Quote($_) }))
    $info.UseShellExecute = $false; $info.CreateNoWindow = $true
    $info.RedirectStandardInput = $true; $info.RedirectStandardOutput = $true; $info.RedirectStandardError = $true
    $info.StandardOutputEncoding = [Text.Encoding]::UTF8; $info.StandardErrorEncoding = [Text.Encoding]::UTF8
    $process = [Diagnostics.Process]::new(); $process.StartInfo = $info
    $sink = [CLPDesktopOutput]::new()
    $process.add_OutputDataReceived($sink.Handler); $process.add_ErrorDataReceived($sink.Handler)
    if (-not $process.Start()) { throw 'Не удалось запустить CLP.' }
    $process.BeginOutputReadLine(); $process.BeginErrorReadLine()
    $inputWriter=[IO.StreamWriter]::new($process.StandardInput.BaseStream,[Text.UTF8Encoding]::new($false))
    $inputWriter.AutoFlush=$true
    $entry = [pscustomobject]@{ Process=$process; InputWriter=$inputWriter; Sink=$sink; Kind=$kind; Exited=$false; LastError='' }
    [void]$script:processes.Add($entry)
    return $entry
}
function Stop-CLP($entry) {
    if (-not $entry -or $entry.Process.HasExited) { return }
    try { $entry.InputWriter.WriteLine('/quit'); $entry.InputWriter.Flush() } catch {}
    if (-not $entry.Process.WaitForExit(900)) { try { $entry.Process.Kill() } catch {} }
}
function Server-Available {
    $socket = [Net.Sockets.TcpClient]::new()
    try {
        $async = $socket.BeginConnect('127.0.0.1',28787,$null,$null)
        if (-not $async.AsyncWaitHandle.WaitOne(250)) { return $false }
        $socket.EndConnect($async); return $true
    } catch { return $false } finally { $socket.Close() }
}
function Ensure-Server {
    if (Server-Available) { return }
    $script:serverProcess = Start-CLP @('server','-signal','127.0.0.1:28787','-udp','127.0.0.1:28788') 'сервер'
    for ($i=0; $i -lt 12; $i++) {
        Start-Sleep -Milliseconds 100
        if (Server-Available) { return }
        if ($script:serverProcess.Process.HasExited) { break }
    }
    throw 'Локальный сервер не открыл порт. Подробности находятся в журнале.'
}
function Refresh-Devices {
    $script:ui.InputDevice.Items.Clear(); $script:ui.OutputDevice.Items.Clear()
    [void]$script:ui.InputDevice.Items.Add('Системный микрофон')
    [void]$script:ui.OutputDevice.Items.Add('Системные наушники или динамики')
    foreach ($line in (& $script:exe devices)) {
        if ($line -match '^Микрофон (\d+): (.+)$') { [void]$script:ui.InputDevice.Items.Add("$($matches[1]) — $($matches[2])") }
        elseif ($line -match '^Динамики (\d+): (.+)$') { [void]$script:ui.OutputDevice.Items.Add("$($matches[1]) — $($matches[2])") }
    }
    $script:ui.InputDevice.SelectedIndex=0; $script:ui.OutputDevice.SelectedIndex=0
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
function Save-Settings {
    [void](New-Item -ItemType Directory -Force -Path $script:identityDir)
    $settings = [ordered]@{
        signal = $script:ui.SignalBox.Text.Trim(); name = $script:ui.NameBox.Text.Trim()
        udp = $script:ui.UdpBox.Text.Trim(); inputDevice = (Device-ID $script:ui.InputDevice)
        outputDevice = (Device-ID $script:ui.OutputDevice); profile = [int]$script:ui.AudioProfile.SelectedIndex
        screen = [bool]$script:ui.ShareScreen.IsChecked; camera = [bool]$script:ui.ShareCamera.IsChecked
        viewVideo = [bool]$script:ui.ViewVideo.IsChecked
    }
    $pendingSettings=$script:settingsFile+'.'+[Guid]::NewGuid().ToString('N')+'.tmp'
    try {
        [IO.File]::WriteAllText($pendingSettings,($settings | ConvertTo-Json),[Text.UTF8Encoding]::new($false))
        if([IO.File]::Exists($script:settingsFile)){[IO.File]::Replace($pendingSettings,$script:settingsFile,$script:settingsFile+'.bak')}else{[IO.File]::Move($pendingSettings,$script:settingsFile)}
    } finally { if([IO.File]::Exists($pendingSettings)){[IO.File]::Delete($pendingSettings)} }
}
function Load-Settings {
    if (-not (Test-Path -LiteralPath $script:settingsFile)) { return }
    try { $settings = Get-Content -LiteralPath $script:settingsFile -Raw -Encoding UTF8 | ConvertFrom-Json }
    catch {
        $settings = Get-Content -LiteralPath ($script:settingsFile+'.bak') -Raw -Encoding UTF8 | ConvertFrom-Json
        Add-Log 'настройки' 'Основной файл повреждён. Загружена резервная копия.'
        Set-Status 'Настройки загружены из резервной копии' 'Нажмите «Сохранить» в настройках, чтобы восстановить основной файл.'
    }
    if ($settings.signal) {
        $savedSignal=[string]$settings.signal
        $script:ui.SignalBox.Text=$savedSignal
    }
    if ($settings.name) { $script:ui.NameBox.Text=[string]$settings.name }
    if ($settings.udp) { $script:ui.UdpBox.Text=[string]$settings.udp }
    Select-Device $script:ui.InputDevice ([string]$settings.inputDevice)
    Select-Device $script:ui.OutputDevice ([string]$settings.outputDevice)
    if ($settings.profile -in @(0,1)) { $script:ui.AudioProfile.SelectedIndex=[int]$settings.profile }
    $script:ui.ShareScreen.IsChecked=[bool]$settings.screen
    $script:ui.ShareCamera.IsChecked=[bool]$settings.camera
    $script:ui.ViewVideo.IsChecked=[bool]$settings.viewVideo
}
function Show-Page([string]$page) {
    $showCall = $page -eq 'ActivePage'
    if ($showCall) { $page='HomePage' }
    $names=@('HomePage','CallPage','ChatPage','SettingsPage','LogPage','AboutPage')
    foreach ($name in $names) { $script:ui[$name].Visibility = $(if ($name -eq $page) { 'Visible' } else { 'Collapsed' }) }
    $hasCall=$showCall -or ($script:callProcess -and -not $script:callProcess.Process.HasExited)
    $script:ui.ActivePage.Visibility=$(if ($hasCall) {'Visible'} else {'Collapsed'})
    $script:ui.ConnectionDetails.Visibility=$(if ($hasCall) {'Visible'} else {'Collapsed'})
    $titles=@{HomePage=@('Личный разговор','');CallPage=@('Новый звонок','Код комнаты и подключение');ActivePage=@('Разговор','Соединение CLP/10');ChatPage=@('Каналы данных','');SettingsPage=@('Настройки','Звук, видео, сеть и безопасность');LogPage=@('Журнал','Технические события соединения')}
    $titles.AboutPage=@('О приложении','Версия 0.10.0 RC2'); $script:ui.PageTitle.Text=$titles[$page][0]; $script:ui.PageSubtitle.Text=$titles[$page][1]
    foreach ($pair in @(@('NavHome','HomePage'),@('NavCall','CallPage'),@('NavChat','ChatPage'),@('NavSettings','SettingsPage'),@('NavLog','LogPage'))) {
        $selected = $pair[1] -eq $page -or ($page -eq 'HomePage' -and $pair[0] -eq 'NavCall')
        $script:ui[$pair[0]].Background=[Windows.Media.BrushConverter]::new().ConvertFromString($(if ($selected) {'#404249'} else {'Transparent'}))
    }
}
function End-Call {
    $script:endingCall=$true
    Stop-CLP $script:callProcess; Stop-CLP $script:listenProcess
    $script:callProcess=$null; $script:listenProcess=$null
    $script:callStartedAt=$null; $script:voiceTestActive=$false; $script:peerName=''
    Set-CallButtons $false
    $script:ui.SecurityStatus.Text='Личность собеседника ещё не проверена'
    Set-Status 'Звонок завершён' 'Можно создать новую комнату или снова подключиться по коду.'
    Show-Page 'HomePage'
    $script:endingCall=$false
}
function Send-Command([string]$command) {
    if (-not $script:callProcess -or $script:callProcess.Process.HasExited) { Set-Status 'Нет активного звонка' 'Сначала подключитесь к собеседнику.'; return $false }
    $script:callProcess.InputWriter.WriteLine($command)
    $script:callProcess.InputWriter.Flush()
    return $true
}

try { Refresh-Devices } catch { Add-Log 'приложение' "Не удалось получить аудиоустройства: $_"; $script:ui.InputDevice.Items.Add('Системный микрофон') | Out-Null; $script:ui.OutputDevice.Items.Add('Системные наушники или динамики') | Out-Null; $script:ui.InputDevice.SelectedIndex=0; $script:ui.OutputDevice.SelectedIndex=0 }
$script:ui.AudioProfile.SelectedIndex=0; $script:ui.ChannelMode.SelectedIndex=0
try { Load-Settings } catch { Add-Log 'приложение' "Настройки не загрузились: $_"; Set-Status 'Не удалось загрузить настройки' 'Используются стандартные параметры. Проверьте устройства и адрес сервера.' }
Update-ServerHint
$script:ui.SignalBox.Add_TextChanged({ Update-ServerHint })

$script:ui.NavHome.Add_Click({ Show-Page 'HomePage' })
$script:ui.NavCall.Add_Click({ Show-Page 'HomePage' })
$script:ui.NavChat.Add_Click({ Show-Page 'ChatPage' })
$script:ui.NavSettings.Add_Click({ Show-Page 'SettingsPage' })
$script:ui.NavLog.Add_Click({ Show-Page 'LogPage' })
$script:ui.HomeCreate.Add_Click({
    $script:ui.CreateRoom.RaiseEvent([Windows.RoutedEventArgs]::new([Windows.Controls.Button]::ClickEvent))
    Show-Page 'CallPage'
    [void]$script:ui.NameBox.Focus()
})
$script:ui.HomeJoin.Add_Click({
    Show-Page 'CallPage'
    [void]$script:ui.RoomBox.Focus()
})
$script:ui.HomeVoiceTest.Add_Click({ $script:ui.TestVoice.RaiseEvent([Windows.RoutedEventArgs]::new([Windows.Controls.Button]::ClickEvent)) })
$script:ui.HomeHow.Add_Click({ Show-Page 'AboutPage' })
$script:ui.ActiveMute.Add_Click({ $script:ui.MuteCall.RaiseEvent([Windows.RoutedEventArgs]::new([Windows.Controls.Button]::ClickEvent)) })
$script:ui.ActiveEnd.Add_Click({ End-Call })
$script:ui.ReconnectCall.Add_Click({
    if ($script:voiceTestActive) {
        $script:ui.TestVoice.RaiseEvent([Windows.RoutedEventArgs]::new([Windows.Controls.Button]::ClickEvent))
        return
    }
    try {
        $script:ui.RoomBox.Text=(& $script:exe room | Out-String).Trim()
        Set-Status 'Создана новая комната' 'Отправьте новый код собеседнику, затем нажмите «Начать звонок».'
        Show-Page 'CallPage'
        [void]$script:ui.RoomBox.Focus()
    } catch { Set-Status 'Не удалось создать комнату' "$_" }
})
$script:ui.ActiveChat.Add_Click({ [void]$script:ui.MessageBox.Focus() })
$script:ui.RailCreate.Add_Click({ $script:ui.HomeCreate.RaiseEvent([Windows.RoutedEventArgs]::new([Windows.Controls.Button]::ClickEvent)) })
$script:ui.WelcomeCreate.Add_Click({ $script:ui.HomeCreate.RaiseEvent([Windows.RoutedEventArgs]::new([Windows.Controls.Button]::ClickEvent)) })
$script:ui.WelcomeJoin.Add_Click({ $script:ui.HomeJoin.RaiseEvent([Windows.RoutedEventArgs]::new([Windows.Controls.Button]::ClickEvent)) })
$script:ui.SidebarMute.Add_Click({ $script:ui.MuteCall.RaiseEvent([Windows.RoutedEventArgs]::new([Windows.Controls.Button]::ClickEvent)) })
$script:ui.DismissNotice.Add_Click({ $script:ui.NoticeBar.Visibility='Collapsed' })
$script:ui.SaveSettings.Add_Click({ try { Save-Settings; Set-Status 'Настройки сохранены' 'Изменения звука и видео применятся при следующем звонке.' } catch { Set-Status 'Не удалось сохранить настройки' "$_" } })
$script:ui.CloseConnect.Add_Click({ Show-Page 'HomePage' })
$script:ui.MessageBox.Add_TextChanged({ $script:ui.MessagePlaceholder.Visibility=$(if($script:ui.MessageBox.Text){'Collapsed'}else{'Visible'}) })
$script:ui.SelfName.Text=$script:ui.NameBox.Text
$script:ui.NameBox.Add_TextChanged({ $script:ui.SelfName.Text=$script:ui.NameBox.Text })
$script:ui.ActiveCopyInvite.Add_Click({ $script:ui.CopyInvite.RaiseEvent([Windows.RoutedEventArgs]::new([Windows.Controls.Button]::ClickEvent)) })
$script:ui.CreateRoom.Add_Click({
    try { $script:ui.RoomBox.Text=(& $script:exe room | Out-String).Trim(); Set-Status 'Код комнаты создан' 'Передайте код собеседнику. Он должен ввести тот же код и адрес сервера.' }
    catch { Set-Status 'Не удалось создать код' "$_" }
})
$script:ui.CopyRoom.Add_Click({
    try {
        if ($script:ui.RoomBox.Text.Trim() -notmatch '^[A-Z2-7]{26}$') { throw 'Сначала создайте или введите код комнаты.' }
        [Windows.Clipboard]::SetText($script:ui.RoomBox.Text.Trim()); Set-Status 'Код скопирован' 'Отправьте его собеседнику удобным способом.'
    } catch { Set-Status 'Код не скопирован' "$_" }
})
$script:ui.CopyInvite.Add_Click({
    try {
        $code=$script:ui.RoomBox.Text.Trim(); $address=$script:ui.SignalBox.Text.Trim(); $uri=$null
        if ($code -notmatch '^[A-Z2-7]{26}$') { throw 'Сначала создайте или введите код комнаты.' }
        if (-not [Uri]::TryCreate($address,[UriKind]::Absolute,[ref]$uri) -or $uri.Scheme -notin @('ws','wss') -or $uri.AbsolutePath -ne '/signal') { throw 'Проверьте адрес сервера.' }
        if (-not $uri.IsLoopback -and $uri.Scheme -ne 'wss') { throw 'Для другого компьютера нужен адрес wss://…/signal.' }
        [Windows.Clipboard]::SetText("CLP/10 — приглашение`r`nКод: $code`r`nСервер: $address")
        Set-Status 'Приглашение скопировано' $(if ($uri.IsLoopback) {'Этот локальный адрес подходит только для второго окна на том же ПК.'} else {'Отправьте приглашение собеседнику. Он вставит его одной кнопкой.'})
    } catch { Set-Status 'Приглашение не скопировано' "$_" }
})
$script:ui.PasteInvite.Add_Click({
    try {
        $invite=[Windows.Clipboard]::GetText()
        $plainCode=($invite -replace '[\s-]','').ToUpperInvariant()
        if($plainCode -match '^[A-Z2-7]{26}$') {
            $script:ui.RoomBox.Text=$plainCode
            Set-Status 'Код комнаты загружен' 'Проверьте адрес общего сервера и нажмите «Начать звонок».'
            return
        }
        $code=[regex]::Match($invite,'(?im)^[ \t]*Код:[ \t]*([A-Z2-7]{26})[ \t]*\r?$')
        $address=[regex]::Match($invite,'(?im)^[ \t]*Сервер:[ \t]*(\S+)[ \t]*\r?$')
        $uri=$null
        if (-not $code.Success -or -not $address.Success -or -not [Uri]::TryCreate($address.Groups[1].Value,[UriKind]::Absolute,[ref]$uri) -or $uri.Scheme -notin @('ws','wss') -or $uri.AbsolutePath -ne '/signal') { throw 'Буфер обмена не содержит приглашения CLP. Попросите собеседника нажать «Скопировать приглашение».' }
        $script:ui.RoomBox.Text=$code.Groups[1].Value; $script:ui.SignalBox.Text=$address.Groups[1].Value
        Set-Status 'Приглашение загружено' 'Проверьте своё имя и нажмите «Начать звонок».'
    } catch { Set-Status 'Не удалось вставить приглашение' "$_" }
})
$script:ui.StartCall.Add_Click({
    try {
        if ($script:callProcess -and -not $script:callProcess.Process.HasExited) { throw 'Сначала завершите текущий звонок.' }
        $signal=$script:ui.SignalBox.Text.Trim(); $uri=$null
        if (-not [Uri]::TryCreate($signal,[UriKind]::Absolute,[ref]$uri) -or $uri.Scheme -notin @('ws','wss') -or $uri.AbsolutePath -ne '/signal') { throw 'Адрес сервера должен выглядеть как wss://домен/signal.' }
        if (-not $uri.IsLoopback -and $uri.Scheme -ne 'wss') { throw 'Для другого компьютера нужен защищённый адрес wss://домен/signal.' }
        $room=$script:ui.RoomBox.Text.Trim()
        if ($room -notmatch '^[A-Z2-7]{26}$') { throw 'Нужен код комнаты из 26 символов. Нажмите «Создать код» или введите полученный.' }
        $name=$script:ui.NameBox.Text.Trim(); if (-not $name) { throw 'Введите ваше имя.' }
        $pin=($script:ui.PeerFingerprint.Text.Trim() -replace '[:\s-]','')
        if ($pin -and $pin -notmatch '^[0-9a-fA-F]{24}$') { throw 'Отпечаток собеседника должен содержать 24 шестнадцатеричных символа.' }
        $udp=$script:ui.UdpBox.Text.Trim(); if (-not $udp) { $udp=$(if ($uri.IsLoopback) {'127.0.0.1:28788'} else {'127.0.0.1:9'}) }
        $profile=$(if ($script:ui.AudioProfile.SelectedIndex -eq 1) {'wideband16k'} else {'fullband48k'})
        [void](New-Item -ItemType Directory -Force -Path $script:identityDir)
        $args=@('call','-signal',$signal,'-udp',$udp,'-room',$room,'-name',$name,'-identity-file',$script:identityFile,'-audio-profile',$profile,'-input-device',(Device-ID $script:ui.InputDevice),'-output-device',(Device-ID $script:ui.OutputDevice))
        if ($pin) { $args+=@('-verify-fingerprint',$pin) }
        if ($script:ui.ShareScreen.IsChecked) { $args+='-share-screen' }
        if ($script:ui.ShareCamera.IsChecked) { $args+='-share-camera' }
        if ($script:ui.ViewVideo.IsChecked) { $args+='-view-video' }
        if ($uri.IsLoopback -and $uri.Port -eq 28787) { Ensure-Server }
        $script:callProcess=Start-CLP $args 'звонок'
        if($script:chatRoom -ne $room){$script:ui.ChatHistory.Clear();$script:ui.MessageFeed.Children.Clear();$script:chatRoom=$room}
        $script:voiceTestActive=$false; $script:callStartedAt=$null; $script:peerName=''
        $script:ui.ActiveTitle.Text='Ожидаем собеседника'
        $script:ui.ActivePeerName.Text='Ожидаем второго участника'
        $script:ui.ActiveAvatar.Text='—'
        $script:ui.ActiveDuration.Text='00:00'
        $script:ui.ActiveRoomCode.Text=$room
        $script:ui.ActiveCopyInvite.IsEnabled=$true
        $script:ui.ActiveCopyInvite.Visibility='Visible'
        $script:ui.ActiveParticipantLabel.Text='УЧАСТНИК  /  02'
        $script:ui.ActiveRoute.Text='● Проверяем маршрут связи'
        $script:identityVerified=$false
        $script:ui.SecurityStatus.Text=$(if ($pin) {'Ожидаем проверки отпечатка собеседника'} else {'Шифрование активно после подключения; личность собеседника не проверена'})
        $script:ui.ActiveSecurity.Text=$(if ($pin) {'Ожидаем проверки отпечатка'} else {'Личность ещё не проверена'})
        Set-CallButtons $true
        Set-Status 'Подключаемся…' 'Ожидаем собеседника в этой комнате. Технические подробности находятся в журнале.'
        Show-Page 'ActivePage'
        try { Save-Settings } catch { Add-Log 'настройки' "Не удалось сохранить настройки: $_" }
    } catch { Set-Status 'Не удалось начать звонок' "$_"; Add-Log 'ошибка' "$_" }
})
$script:ui.EndCall.Add_Click({ End-Call })
$script:ui.MuteCall.Add_Click({
    try {
        $command=$(if ($script:microphoneMuted) {'/unmute'} else {'/mute'})
        if (Send-Command $command) {
            $script:microphoneMuted = -not $script:microphoneMuted
            $script:ui.MuteCall.Content=$(if ($script:microphoneMuted) {'Микрофон выкл.'} else {'Микрофон вкл.'})
            $script:ui.ActiveMute.ToolTip=$(if ($script:microphoneMuted) {'Микрофон выключен'} else {'Микрофон включён'})
            foreach($control in @($script:ui.ActiveMute,$script:ui.SidebarMute)) {
                $control.Background=[Windows.Media.BrushConverter]::new().ConvertFromString($(if($script:microphoneMuted){'#A12D35'}else{'#383A40'}))
                $control.ToolTip=$(if($script:microphoneMuted){'Включить микрофон'}else{'Выключить микрофон'})
            }
            $script:ui.MuteCall.ToolTip=$(if ($script:microphoneMuted) {'Нажмите, чтобы включить микрофон'} else {'Нажмите, чтобы выключить микрофон'})
            Set-Status $(if ($script:microphoneMuted) {'Микрофон выключен'} else {'Микрофон включён'}) $(if ($script:microphoneMuted) {'Собеседник не слышит ваш голос. Соединение остаётся активным.'} else {'Собеседник снова слышит ваш голос.'})
        }
    } catch { Set-Status 'Не удалось изменить микрофон' "$_" }
})
$script:ui.TestVoice.Add_Click({
    if ($script:callProcess -and -not $script:callProcess.Process.HasExited) { Show-Page 'ActivePage'; return }
    try {
        if ($script:callProcess -and -not $script:callProcess.Process.HasExited) { throw 'Сначала завершите текущий звонок.' }
        Ensure-Server
        $room=(& $script:exe room | Out-String).Trim()
        $profile=$(if ($script:ui.AudioProfile.SelectedIndex -eq 1) {'wideband16k'} else {'fullband48k'})
        $base=@('call','-signal','ws://127.0.0.1:28787/signal','-udp','127.0.0.1:28788','-stun=','-room',$room,'-audio-profile',$profile)
        $script:callProcess=Start-CLP ($base+@('-name','Микрофон','-input-device',(Device-ID $script:ui.InputDevice),'-no-playback')) 'микрофон'
        Start-Sleep -Milliseconds 220
        $script:listenProcess=Start-CLP ($base+@('-name','Прослушивание','-output-device',(Device-ID $script:ui.OutputDevice),'-mute')) 'прослушивание'
        $script:ui.ChatHistory.Clear();$script:ui.MessageFeed.Children.Clear();$script:chatRoom=$room
        $script:voiceTestActive=$true; $script:callStartedAt=$null; $script:peerName='Ваш микрофон'
        $script:ui.ActiveTitle.Text='Проверка звука'
        $script:ui.ActivePeerName.Text='Ваш микрофон'
        $script:ui.ActiveAvatar.Text='Я'
        $script:ui.ActiveDuration.Text='00:00'
        $script:ui.ActiveRoomCode.Text='Локальная проверка'
        $script:ui.ActiveCopyInvite.IsEnabled=$false
        $script:ui.ActiveCopyInvite.Visibility='Collapsed'
        $script:ui.ActiveParticipantLabel.Text='ПРОВЕРКА  /  МИКРОФОН'
        $script:ui.ActiveRoute.Text='● Локальное соединение'
        $script:ui.ActiveSecurity.Text='Проверка на этом компьютере'
        $script:ui.SecurityStatus.Text='Локальная проверка: второй клиент запущен на этом ПК'
        Set-CallButtons $true
        Set-Status 'Проверка микрофона' 'Скажите фразу и послушайте звук в наушниках. Нажмите «Завершить», когда проверка закончится.'
        Show-Page 'ActivePage'
    } catch { End-Call; Set-Status 'Проверка не запустилась' "$_"; Add-Log 'ошибка' "$_" }
})
$script:ui.RefreshDevices.Add_Click({ try { Refresh-Devices; Set-Status 'Устройства обновлены' 'Выберите нужный микрофон и наушники.' } catch { Set-Status 'Не удалось найти устройства' "$_" } })
$script:ui.StartServer.Add_Click({ try { Ensure-Server; $script:ui.SignalBox.Text='ws://127.0.0.1:28787/signal'; Set-Status 'Локальный сервер работает' 'Адрес звонка переключён на этот компьютер. Для Интернета нужен публичный сервер.' } catch { Set-Status 'Сервер не запустился' "$_" } })
$script:ui.ShowFingerprint.Add_Click({
    try {
        [void](New-Item -ItemType Directory -Force -Path $script:identityDir)
        $result=(& $script:exe identity -file $script:identityFile | Out-String)
        if ($result -match 'отпечаток личности: ([0-9a-f]{24})') { $script:ui.OwnFingerprint.Text=$matches[1]; Set-Status 'Ваш отпечаток показан' 'Передайте его собеседнику отдельно от кода комнаты.' }
        else { throw 'Не удалось прочитать отпечаток.' }
    } catch { Set-Status 'Не удалось показать отпечаток' "$_" }
})
$script:ui.SendMessage.Add_Click({
    try {
        $message=$script:ui.MessageBox.Text.Trim().Replace("`r"," ").Replace("`n"," "); if (-not $message) { return }; if ([Text.Encoding]::UTF8.GetByteCount($message) -gt 60000) { throw 'Сообщение слишком длинное. Разделите его на несколько частей.' }
        $line=$(if ($script:ui.SendViaChannel.IsChecked) { "/send $($script:ui.ChannelBox.Text.Trim()) $message" } else { "/send 0 $message" })
        if ($script:sessionReady -and (Send-Command $line)) { Add-ChatMessage 'Вы' $message $true; $script:ui.MessageBox.Clear() }
    } catch { Set-Status 'Сообщение не отправлено' "$_" }
})
$script:ui.MessageBox.Add_KeyDown({ if ($_.Key -eq 'Return') { $script:ui.SendMessage.RaiseEvent([Windows.RoutedEventArgs]::new([Windows.Controls.Button]::ClickEvent)); $_.Handled=$true } })
$script:ui.OpenChannel.Add_Click({
    try {
        $id=$script:ui.ChannelBox.Text.Trim()
        if ($id -notmatch '^\d{1,5}$' -or [int]$id -lt 1 -or [int]$id -gt 65535) { throw 'Номер канала должен быть от 1 до 65535.' }
        $mode=@('reliable-ordered','reliable-unordered','unreliable-ordered','unreliable-unordered')[$script:ui.ChannelMode.SelectedIndex]
        if (Send-Command "/channel $id $mode gui") { Set-Status 'Канал открывается' 'Теперь можно отправлять через него сообщения.' }
    } catch { Set-Status 'Канал не открылся' "$_" }
})
$script:ui.CloseChannel.Add_Click({
    try {
        $id=$script:ui.ChannelBox.Text.Trim()
        if ($id -notmatch '^\d{1,5}$' -or [int]$id -lt 1 -or [int]$id -gt 65535) { throw 'Номер канала должен быть от 1 до 65535.' }
        if (Send-Command "/close $id") { Set-Status 'Канал закрывается' 'Ожидаем подтверждения собеседника.' }
    } catch { Set-Status 'Канал не закрылся' "$_" }
})
$script:ui.SaveLog.Add_Click({
    try {
        $dialog=[Microsoft.Win32.SaveFileDialog]::new(); $dialog.Filter='Текстовый журнал (*.txt)|*.txt'; $dialog.FileName='clp-журнал.txt'
        if ($dialog.ShowDialog($script:window)) { [IO.File]::WriteAllText($dialog.FileName,$script:ui.LogBox.Text,[Text.Encoding]::UTF8); Set-Status 'Журнал сохранён' }
    } catch { Set-Status 'Не удалось сохранить журнал' "$_" }
})
$script:ui.CopyLog.Add_Click({ try { if ($script:ui.LogBox.Text) { [Windows.Clipboard]::SetText($script:ui.LogBox.Text); Set-Status 'Журнал скопирован' } } catch { Set-Status 'Не удалось скопировать журнал' "$_" } })

$script:timer=[Windows.Threading.DispatcherTimer]::new()
$script:timer.Interval=[TimeSpan]::FromMilliseconds(150)
$script:timer.Add_Tick({
    if($script:noticeUntil -and [DateTime]::Now -gt $script:noticeUntil){$script:ui.NoticeBar.Visibility='Collapsed'; $script:noticeUntil=$null}
    if ($script:callStartedAt) {
        $elapsed=[DateTime]::Now-$script:callStartedAt
        $script:ui.ActiveDuration.Text=('{0:00}:{1:00}' -f [int][Math]::Floor($elapsed.TotalMinutes),$elapsed.Seconds)
    }
    foreach ($entry in @($script:processes)) {
        $line=''
        $drained=0
        while ($drained -lt 150 -and $entry.Sink.Lines.TryDequeue([ref]$line)) {
            $drained++
            Add-Log $entry.Kind $line
            if($entry -ne $script:callProcess -and $entry -ne $script:listenProcess){continue}
            if ($line -match 'Звонок:|Ошибка|error|refused|timed out|время ожидания|Сигнализация пока недоступна|Микрофон:|Динамики:') { $entry.LastError=$line }
            if ($line -match 'Прямое UDP P2P соединение установлено') { $script:ui.ActiveRoute.Text='● Прямое соединение P2P'; Set-Status 'Прямое соединение' 'Голос и данные передаются напрямую между участниками.' }
            elseif ($line -match 'CLP_RELAY_FALLBACK|CLP_WEBSOCKET_RELAY_FALLBACK') { $script:ui.ActiveRoute.Text='● Защищённый путь через сервер'; Set-Status 'Соединение через сервер' 'Защищённые пакеты проходят через промежуточный сервер.' }
            elseif ($line -match 'CLP/10 защищённая сессия создана') { if (-not $script:callStartedAt) { $script:callStartedAt=[DateTime]::Now }; $script:sessionReady=$true; $script:ui.SendMessage.IsEnabled=$true; $script:ui.MessagePlaceholder.Text='Написать сообщение…'; $script:ui.MuteCall.IsEnabled=$true; $script:ui.ActiveMute.IsEnabled=$true; $script:ui.SidebarMute.IsEnabled=$true; if (-not $script:voiceTestActive) { $script:ui.ActiveTitle.Text=$(if ($script:peerName) { "Разговор с $($script:peerName)" } else { 'Разговор с собеседником' }); $script:ui.ActivePeerName.Text=$(if ($script:peerName) {$script:peerName} else {'Собеседник'}) }; Set-Status 'Собеседник подключился' 'Защищённое соединение установлено. Проверяем путь для звука.' }
            elseif ($line -match '^Имя собеседника: (.+)$') { if (-not $script:voiceTestActive) { $script:peerName=$matches[1]; $script:ui.ActiveTitle.Text="Разговор с $($script:peerName)"; $script:ui.ActivePeerName.Text=$script:peerName; $script:ui.ActiveAvatar.Text=$script:peerName.Substring(0,1).ToUpperInvariant() } }
            elseif ($line -match 'CLP_AUDIO_PLAYBACK_FIRST_FRAME') { Set-Status 'Разговор идёт' 'Звук собеседника воспроизводится.' }
            elseif ($line -match 'Собеседник(?: \[канал \d+\])?: (.+)$') { Add-ChatMessage $(if($script:peerName){$script:peerName}else{'Собеседник'}) $matches[1] $false }
            elseif ($line -match 'Приглашение принято|ждём второго участника') { Set-Status 'Ждём собеседника' 'Оба участника должны ввести один и тот же код и адрес сервера.' }
            elseif ($line -match 'Сигнализация пока недоступна') { Set-Status 'Сервер недоступен' 'Повторяем подключение. Проверьте адрес сервера и Интернет.' }
            elseif ($line -match 'CLP/10 currently supports two peers per call') { Set-Status 'Комната уже занята' 'Похоже, предыдущая сессия ещё завершается. Нажмите «Подключиться снова»: будет создан новый код комнаты.' }
            elseif ($line -match 'Отпечаток собеседника проверен') { $script:identityVerified=$true; $script:ui.SecurityStatus.Text='Личность собеседника подтверждена по отпечатку'; $script:ui.ActiveSecurity.Text='✓ Личность подтверждена'; Add-Log 'безопасность' 'Личность собеседника подтверждена по отпечатку.' }
        }
        if (-not $entry.Exited -and $entry.Process.HasExited) {
            $entry.Exited=$true
            if (-not $script:endingCall -and ($entry -eq $script:callProcess -or $entry -eq $script:listenProcess)) {
                $failed=$entry -eq $script:listenProcess -or $entry.Process.ExitCode -ne 0
                if($entry -ne $script:callProcess){Stop-CLP $script:callProcess}
                if($entry -ne $script:listenProcess){Stop-CLP $script:listenProcess}
                $script:callProcess=$null; $script:listenProcess=$null
                $script:callStartedAt=$null
                Set-CallButtons $false
                $script:ui.SecurityStatus.Text='Личность собеседника ещё не проверена'
                Set-Status $(if ($failed) {'Связь прервалась'} else {'Звонок завершён'}) $(if ($failed) {(Get-FriendlyError $entry.LastError)} else {'Можно начать новый звонок.'})
                $script:ui.ActiveTitle.Text=$(if ($failed) {'Связь прервалась'} else {'Звонок завершён'})
                $script:ui.ReconnectCall.Visibility='Visible'
            }
        }
        if($entry.Exited -and $entry.Sink.Lines.IsEmpty -and $entry -ne $script:callProcess -and $entry -ne $script:listenProcess){
            [void]$script:processes.Remove($entry)
            try{$entry.InputWriter.Dispose();$entry.Process.Dispose()}catch{}
        }
    }
})
$script:window.Add_Closing({
    try { Save-Settings } catch {}
    $script:timer.Stop()
    foreach ($entry in @($script:processes)) { Stop-CLP $entry }
})
$script:window.Add_KeyDown({ if($_.Key -eq 'Escape'){ $script:ui.NoticeBar.Visibility='Collapsed'; Show-Page 'HomePage'; $_.Handled=$true } })

if ($SelfCheck -or $env:CLP_DESKTOP_SELF_CHECK -eq '1') {
    $script:ui.CreateRoom.RaiseEvent([Windows.RoutedEventArgs]::new([Windows.Controls.Button]::ClickEvent))
    if ($script:ui.RoomBox.Text -notmatch '^[A-Z2-7]{26}$') { throw 'Не удалось создать комнату из интерфейса.' }
    foreach ($page in @('HomePage','CallPage','ActivePage','ChatPage','SettingsPage','LogPage','AboutPage')) { Show-Page $page; if ($script:ui[$page].Visibility -ne 'Visible') { throw "Не открылась страница $page" } }
    if ($script:ui.InputDevice.Items.Count -lt 1 -or $script:ui.OutputDevice.Items.Count -lt 1) { throw 'Не загрузились звуковые настройки.' }
    Write-Output 'CLP_DESKTOP_SELF_CHECK_OK'
    exit 0
}
$script:timer.Start()
[void]$script:window.ShowDialog()
