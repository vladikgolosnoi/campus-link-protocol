param(
  [ValidateSet('ipv4', 'ipv6')]
  [string]$Family = 'ipv4',
  [switch]$NatOnly,
  [ValidateRange(15, 120)]
  [int]$TimeoutSeconds = 45,
  [string]$Executable = 'bin\clp.exe',
  [string]$SignalURLOverride = '',
  [ValidateSet('all','direct-udp','udp-relay','websocket-relay','websocket-fallback','two-reflexive-nats')]
  [string]$RouteFilter = 'all'
)

$ErrorActionPreference = 'Stop'
Set-Location $PSScriptRoot
if ($NatOnly) { $Family = 'ipv4' }
$exe = $(if ([IO.Path]::IsPathRooted($Executable)) { $Executable } else { Join-Path $PSScriptRoot $Executable })
if (-not (Test-Path -LiteralPath $exe)) {
  throw 'Файл CLP не найден. Соберите проект командой .\RUN_CLP.ps1 build.'
}
if (-not ('CLPProcessOutput' -as [type])) {
  Add-Type -TypeDefinition @'
using System;
using System.Collections.Concurrent;
using System.Diagnostics;
using System.Text;

public sealed class CLPProcessOutput {
    public readonly ConcurrentQueue<string> Lines = new ConcurrentQueue<string>();
    public readonly DataReceivedEventHandler Handler;

    public CLPProcessOutput() {
        Handler = new DataReceivedEventHandler((sender, args) => {
            if (args.Data != null) Lines.Enqueue(args.Data);
        });
    }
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
}
'@
}

if ($Family -eq 'ipv6') {
  $ip = [System.Net.IPAddress]::IPv6Loopback
  $hostAddress = '[::1]'
} else {
  $ip = [System.Net.IPAddress]::Loopback
  $hostAddress = '127.0.0.1'
}

function Get-FreeTcpPort {
  $listener = [System.Net.Sockets.TcpListener]::new($ip, 0)
  try {
    $listener.Start()
    return ([System.Net.IPEndPoint]$listener.LocalEndpoint).Port
  } finally {
    $listener.Stop()
  }
}

function Get-FreeUdpPort {
  $socket = [System.Net.Sockets.UdpClient]::new([System.Net.IPEndPoint]::new($ip, 0))
  try {
    return ([System.Net.IPEndPoint]$socket.Client.LocalEndPoint).Port
  } finally {
    $socket.Dispose()
  }
}

function Start-CLPProcess([string]$Name, [string[]]$Arguments, [string]$Executable = $exe) {
  $info = [System.Diagnostics.ProcessStartInfo]::new()
  $info.FileName = $Executable
  $info.WorkingDirectory = $PSScriptRoot
  $info.UseShellExecute = $false
  $info.CreateNoWindow = $true
  $info.RedirectStandardInput = $true
  $info.RedirectStandardOutput = $true
  $info.RedirectStandardError = $true
  $info.StandardOutputEncoding = [Text.Encoding]::UTF8
  $info.StandardErrorEncoding = [Text.Encoding]::UTF8
  $info.Arguments = [string]::Join(' ',[string[]]@($Arguments | ForEach-Object { [CLPProcessOutput]::Quote($_) }))

  $process = [System.Diagnostics.Process]::new()
  $process.StartInfo = $info
  $output = [CLPProcessOutput]::new()
  $process.add_OutputDataReceived($output.Handler)
  $process.add_ErrorDataReceived($output.Handler)
  $state = [pscustomobject]@{
    Name = $Name
    Process = $process
    Lines = $output.Lines
    Output = $output
  }
  if (-not $process.Start()) {
    throw "Не удалось запустить $Name."
  }
  $process.BeginOutputReadLine()
  $process.BeginErrorReadLine()
  return $state
}

function Get-CLPLog($State) {
  return [string]::Join("`n", $State.Lines.ToArray())
}

function Stop-CLPProcess($State) {
  if ($null -eq $State -or $State.Process.HasExited) {
    return
  }
  try {
    $State.Process.StandardInput.WriteLine('/quit')
    $State.Process.StandardInput.Flush()
    if (-not $State.Process.WaitForExit(2500)) {
      $State.Process.Kill()
      $State.Process.WaitForExit()
    }
  } catch {
    if (-not $State.Process.HasExited) {
      $State.Process.Kill()
      $State.Process.WaitForExit()
    }
  }
}

function Wait-ForMarkers($States, [string[]]$Markers, [int]$Seconds) {
  $deadline = [DateTime]::UtcNow.AddSeconds($Seconds)
  do {
    $combined = [string]::Join("`n", @($States | ForEach-Object { Get-CLPLog $_ }))
    $allFound = $true
    foreach ($marker in $Markers) {
      if (-not $combined.Contains($marker)) {
        $allFound = $false
        break
      }
    }
    if ($allFound) {
      return $combined
    }
    $exited = @($States | Where-Object { $_.Process.HasExited })
    if ($exited.Count -gt 0) {
      break
    }
    Start-Sleep -Milliseconds 150
  } while ([DateTime]::UtcNow -lt $deadline)

  $details = [string]::Join("`n---`n", @($States | ForEach-Object { "[$($_.Name)]`n$(Get-CLPLog $_)" }))
  throw "Timed out waiting for CLP markers: $($Markers -join ', ')`n$details"
}

$tempRoot = Join-Path ([System.IO.Path]::GetTempPath()) ('clp-smoke-' + [guid]::NewGuid().ToString())
[void](New-Item -ItemType Directory -Path $tempRoot)
$server = $null
$natLab = $null
$peers = @()

try {
  $aliceKey = Join-Path $tempRoot 'alice.identity'
  $bobKey = Join-Path $tempRoot 'bob.identity'
  $aliceIdentity = (& $exe identity '-file' $aliceKey | Out-String)
  if ($LASTEXITCODE -ne 0) { throw 'Не удалось создать тестовую личность первого участника.' }
  $bobIdentity = (& $exe identity '-file' $bobKey | Out-String)
  if ($LASTEXITCODE -ne 0) { throw 'Не удалось создать тестовую личность второго участника.' }
  $aliceMatch = [regex]::Match($aliceIdentity, 'отпечаток личности: ([0-9a-f]{24})')
  $bobMatch = [regex]::Match($bobIdentity, 'отпечаток личности: ([0-9a-f]{24})')
  if (-not $aliceMatch.Success -or -not $bobMatch.Success) {
    throw 'Could not parse the generated smoke-test identity fingerprints.'
  }
  $aliceFingerprint = $aliceMatch.Groups[1].Value
  $bobFingerprint = $bobMatch.Groups[1].Value
  $signalPort = Get-FreeTcpPort
  $udpPort = Get-FreeUdpPort
  $signalURL = if ([string]::IsNullOrWhiteSpace($SignalURLOverride)) { "ws://$hostAddress`:$signalPort/signal" } else { $SignalURLOverride }
  $signalUri = $null
  if (-not [Uri]::TryCreate($signalURL, [UriKind]::Absolute, [ref]$signalUri) -or $signalUri.Scheme -notin @('ws','wss') -or $signalUri.AbsolutePath -ne '/signal') { throw 'SignalURLOverride должен быть адресом ws(s)://домен/signal.' }
  $udpServer = "$hostAddress`:$udpPort"

  $server = Start-CLPProcess 'server' @('server', '-signal', "$hostAddress`:$signalPort", '-udp', $udpServer)
  $serverMarker = 'CLP rendezvous signaling='
  [void](Wait-ForMarkers @($server) @($serverMarker) 5)

  $natPort = $null
  if ($Family -eq 'ipv4') {
    $natLabExe = Join-Path $PSScriptRoot 'bin\clp-natlab.exe'
    & go build -trimpath -o $natLabExe .\cmd\natlab
    if ($LASTEXITCODE -ne 0) { throw 'Не удалось собрать программную лабораторию UDP NAT.' }
    $natPort = Get-FreeUdpPort
    $natLab = Start-CLPProcess 'NATLab' @('-coordinator', $udpServer, '-port', [string]$natPort) $natLabExe
    [void](Wait-ForMarkers @($natLab) @('NATLAB_READY') 5)
  }

  $routeTests = @(
    @{ Key = 'direct-udp'; Name = 'прямой UDP'; Flags = @('-drop-audio-every', '5'); MustNominate = $true; RequiredMarker = 'CLP_TRANSPORT_PACING_ADAPTED' },
    @{ Key = 'udp-relay'; Name = 'UDP relay'; Flags = @('-relay-only'); MustNominate = $false; RequiredMarker = $null },
    @{ Key = 'websocket-relay'; Name = 'WebSocket relay'; Flags = @('-ws-relay-only'); MustNominate = $false; RequiredMarker = $null },
    @{ Key = 'websocket-fallback'; Name = 'автоматический переход на WebSocket relay'; Flags = @('-simulate-blocked-direct', '-simulate-udp-relay-unavailable'); MustNominate = $false; RequiredMarker = 'CLP_WEBSOCKET_RELAY_FALLBACK' }
  )
  if ($Family -eq 'ipv4' -and $NatOnly) {
    $routeTests += @{
      Key = 'two-reflexive-nats'
      Name = 'два NAT только с отображёнными адресами'
      Flags = @('-reflexive-only', '-stun=')
      MustNominate = $true
      RequiredMarker = $null
      ExpectDirect = $true
      UdpA = "127.0.0.2:$natPort"
      UdpB = "127.0.0.3:$natPort"
    }
  }
  if ($Family -eq 'ipv6') {
    foreach ($route in $routeTests) { $route.Flags += '-stun=' }
  }
  if ($NatOnly) {
    $routeTests = @($routeTests | Where-Object { $_.Key -eq 'two-reflexive-nats' })
  } elseif ($RouteFilter -ne 'all') {
    $routeTests = @($routeTests | Where-Object { $_.Key -eq $RouteFilter })
  }
  foreach ($route in $routeTests) {
    $room = (& $exe room | Out-String).Trim()
    if ($LASTEXITCODE -ne 0 -or [string]::IsNullOrWhiteSpace($room)) {
      throw 'Не удалось создать код тестовой комнаты.'
    }
    $routeUdpA = $udpServer
    $routeUdpB = $udpServer
    if ($route.UdpA) { $routeUdpA = $route.UdpA }
    if ($route.UdpB) { $routeUdpB = $route.UdpB }
    $baseA = @('call', '-signal', $signalURL, '-udp', $routeUdpA, '-room', $room, '-test-tone', '-no-playback')
    $baseB = @('call', '-signal', $signalURL, '-udp', $routeUdpB, '-room', $room, '-test-tone', '-no-playback')
    $aliceArgs = @($baseA + @('-name', 'Alice', '-identity-file', $aliceKey, '-verify-fingerprint', $bobFingerprint))
    $bobArgs = @($baseB + @('-name', 'Bob', '-identity-file', $bobKey, '-verify-fingerprint', $aliceFingerprint))
    foreach ($flag in $route.Flags) {
      $aliceArgs += $flag
      $bobArgs += $flag
    }
    $aliceArgs += @('-drop-data-first', '1')
    $bobArgs += @('-drop-data-first', '1')
    $peers = @()
    $peers += Start-CLPProcess 'Alice' $aliceArgs
    Start-Sleep -Milliseconds 200
    $peers += Start-CLPProcess 'Bob' $bobArgs
    $markers = @('CLP_AUDIO_DECODE_FIRST_FRAME', $aliceFingerprint, $bobFingerprint)
    if ($route.MustNominate) { $markers += 'ICE USE-CANDIDATE' }
    if ($route.RequiredMarker) { $markers += $route.RequiredMarker }
    [void](Wait-ForMarkers $peers $markers $TimeoutSeconds)
    if ($route.ExpectDirect) {
      foreach ($peer in $peers) {
        [void](Wait-ForMarkers @($peer) @('Прямое UDP P2P соединение установлено') $TimeoutSeconds)
        if ((Get-CLPLog $peer) -match 'CLP_RELAY_FALLBACK|CLP_WEBSOCKET_RELAY_FALLBACK') {
          throw "Маршрут $($route.Name) перешёл на relay вместо прямого P2P.`n[$($peer.Name)]`n$(Get-CLPLog $peer)"
        }
      }
    }
    foreach ($peer in $peers) {
      [void](Wait-ForMarkers @($peer) @('CLP_TRANSPORT_FEEDBACK_ACTIVE') 8)
    }
    if ($route.RequiredMarker -eq 'CLP_TRANSPORT_PACING_ADAPTED') {
      foreach ($peer in $peers) {
        [void](Wait-ForMarkers @($peer) @($route.RequiredMarker) 15)
      }
    }

    $peers[0].Process.StandardInput.WriteLine('/channel 42 reliable-ordered smoke')
    $peers[0].Process.StandardInput.Flush()
    [void](Wait-ForMarkers @($peers[1]) @('Открыт канал данных 42') 8)
    [void](Wait-ForMarkers @($peers[0]) @('Канал данных 42 открыт') 8)
    $channelMessage = 'CLP-DATA-SMOKE-' + $route.Key
    $peers[0].Process.StandardInput.WriteLine("/send 42 $channelMessage")
    $peers[0].Process.StandardInput.Flush()
    [void](Wait-ForMarkers @($peers[1]) @("Собеседник [канал 42]: $channelMessage") 8)
    [void](Wait-ForMarkers @($peers[0]) @('Симуляция потерь: отброшено пакетов данных — 1') 8)

    $message = 'CLP-SMOKE-' + $route.Key
    $peers[0].Process.StandardInput.WriteLine($message)
    $peers[0].Process.StandardInput.Flush()
    [void](Wait-ForMarkers @($peers[1]) @($message) 8)

    $peers[0].Process.StandardInput.WriteLine('/close 42')
    $peers[0].Process.StandardInput.Flush()
    [void](Wait-ForMarkers @($peers[0]) @('Канал данных 42 закрыт') 8)
    [void](Wait-ForMarkers @($peers[1]) @('Собеседник закрыл канал данных 42') 8)

    Write-Host "ПРОЙДЕНО: $($route.Name); проверка личности, звук Opus, чат и надёжный канал данных."
    foreach ($peer in $peers) { Stop-CLPProcess $peer }
    $peers = @()
  }
  Write-Host "Проверка CLP успешно пройдена ($Family)."
} catch {
  if ($server) { Write-Host "--- Rendezvous diagnostics ---`n$(Get-CLPLog $server)" }
  if ($natLab) {
    Write-Host "--- NATLab diagnostics ---`n$(Get-CLPLog $natLab)"
  }
  throw
} finally {
  foreach ($peer in $peers) { Stop-CLPProcess $peer }
  Stop-CLPProcess $natLab
  Stop-CLPProcess $server
  $tempPrefix = [System.IO.Path]::GetFullPath([System.IO.Path]::GetTempPath())
  $target = [System.IO.Path]::GetFullPath($tempRoot)
  if ($target.StartsWith($tempPrefix, [System.StringComparison]::OrdinalIgnoreCase) -and $target -match '\\clp-smoke-[0-9a-f-]{36}$') {
    Remove-Item -LiteralPath $target -Recurse -Force -ErrorAction SilentlyContinue
  }
}
