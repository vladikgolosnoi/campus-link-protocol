param([string]$Executable = "$PSScriptRoot\dist\CLP-0.10.0-rc.4-Windows-x64\CLP-Desktop.exe",[switch]$Voice)
$ErrorActionPreference='Stop'
Add-Type -AssemblyName UIAutomationClient,UIAutomationTypes
$dataPath=Join-Path $PSScriptRoot ('.desktop-check\'+[Guid]::NewGuid().ToString('N'))
[void](New-Item -ItemType Directory -Path $dataPath -Force)
[IO.File]::WriteAllText((Join-Path $dataPath 'desktop-settings.json'),'{broken')
[IO.File]::WriteAllText((Join-Path $dataPath 'desktop-settings.json.bak'),'{"name":"Проверка","signal":"ws://127.0.0.1:28787/signal","profile":0}',[Text.UTF8Encoding]::new($false))
$info=[Diagnostics.ProcessStartInfo]::new()
$info.FileName=(Resolve-Path $Executable).Path
$info.WorkingDirectory=Split-Path $info.FileName
$info.UseShellExecute=$false
$info.EnvironmentVariables['CLP_DESKTOP_DATA_DIR']=$dataPath
$process=[Diagnostics.Process]::Start($info)
function Until([scriptblock]$condition,[string]$failure,[int]$seconds=10){
    $deadline=[DateTime]::Now.AddSeconds($seconds)
    do {if(& $condition){return};Start-Sleep -Milliseconds 100}while([DateTime]::Now -lt $deadline)
    throw $failure
}
function Control([string]$id){$script:root.FindFirst([Windows.Automation.TreeScope]::Descendants,[Windows.Automation.PropertyCondition]::new([Windows.Automation.AutomationElement]::AutomationIdProperty,$id))}
function Click([string]$id){(Control $id).GetCurrentPattern([Windows.Automation.InvokePattern]::Pattern).Invoke()}
function Value([string]$id){(Control $id).GetCurrentPattern([Windows.Automation.ValuePattern]::Pattern).Current.Value}
function Set-Value([string]$id,[string]$value){(Control $id).GetCurrentPattern([Windows.Automation.ValuePattern]::Pattern).SetValue($value)}
try {
    Until {$process.Refresh();$process.MainWindowHandle -ne 0} 'Не открылось окно приложения.'
    $script:root=[Windows.Automation.AutomationElement]::FromHandle($process.MainWindowHandle)
    Until {(Control 'SelfName') -and (Control 'SelfName').Current.Name -eq 'Проверка' } 'Не восстановились резервные настройки или общий адрес сервера.'
    Click 'NavSettings'; Click 'SaveSettings'
    Until {(Control 'NoticeText').Current.Name -match '^Настройки сохранены'} 'Не удалось сохранить восстановленные настройки.'
    $saved=Get-Content (Join-Path $dataPath 'desktop-settings.json') -Raw -Encoding UTF8 | ConvertFrom-Json
    if($saved.name -ne 'Проверка'){throw 'Неверное имя в сохранённых настройках.'}
    Click 'DismissNotice'; Click 'HomeCreate'
    Set-Value 'RoomBox' 'INVALID'; Click 'StartCall'
    Until {(Control 'NoticeText').Current.Name -match 'Нужен код комнаты'} 'Не показана ошибка кода комнаты.'
    Click 'DismissNotice'
    if($Voice){
        foreach($cycle in 1,2){
            Click 'HomeVoiceTest'
            Until {(Control 'SendMessage').Current.IsEnabled} 'Не установилась локальная голосовая сессия.' 20
            Set-Value 'MessageBox' '/quit'; Click 'SendMessage'
            Until {(Value 'ChatHistory') -match 'Ваш микрофон: /quit'} 'Команда не пришла как обычный текст.'
            Set-Value 'MessageBox' "Русский текст, цикл $cycle"; Click 'SendMessage'
            Until {(Value 'ChatHistory') -match "Ваш микрофон: Русский текст, цикл $cycle"} 'Не прошла проверка кириллицы.'
            if($cycle -eq 1){
                # Сбой только дочернего клиента, запущенного этим тестовым окном.
                $listener=Get-CimInstance Win32_Process -Filter "ParentProcessId = $($process.Id)" | Where-Object {$_.Name -eq 'clp.exe' -and $_.CommandLine -match '"-mute"'} | Select-Object -First 1
                if(-not $listener){throw 'Не найден тестовый клиент прослушивания.'}
                Stop-Process -Id $listener.ProcessId -Force
                Until {-not (Control 'ReconnectCall').Current.IsOffscreen} 'Не появилась кнопка повторного подключения.'
                if((Control 'SendMessage').Current.IsEnabled){throw 'Отправка осталась доступной после сбоя.'}
                Click 'ReconnectCall'
                Until {(Control 'SendMessage').Current.IsEnabled} 'Не удалось повторно подключиться после сбоя.' 20
            }
            Click 'ActiveEnd'
            Until {(Control 'HomeVoiceTest').Current.IsEnabled -and -not (Control 'SendMessage').Current.IsEnabled} 'Не завершился звонок.'
            Start-Sleep -Seconds 1
            if((Control 'SendMessage').Current.IsEnabled){throw 'Старые события снова включили отправку.'}
            $calls=@(Get-CimInstance Win32_Process -Filter "ParentProcessId = $($process.Id)" | Where-Object {$_.Name -eq 'clp.exe' -and $_.CommandLine -match '"call"'})
            if($calls.Count){throw 'После завершения остались клиенты звонка.'}
        }
    }
    $script:root.GetCurrentPattern([Windows.Automation.WindowPattern]::Pattern).Close()
    if(-not $process.WaitForExit(6000) -or $process.ExitCode -ne 0){throw 'Приложение завершилось неправильно.'}
    $children=@(Get-CimInstance Win32_Process -Filter "ParentProcessId = $($process.Id)" | Where-Object Name -eq 'clp.exe')
    if($children.Count){throw 'После закрытия остались дочерние процессы.'}
    Write-Output 'CLP_DESKTOP_REGRESSION_OK'
} finally {
    if(-not $process.HasExited -and $script:root){try{$script:root.GetCurrentPattern([Windows.Automation.WindowPattern]::Pattern).Close()}catch{}}
}
