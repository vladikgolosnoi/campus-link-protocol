$ErrorActionPreference = 'Stop'
Set-Location $PSScriptRoot
[void](New-Item -ItemType Directory -Force -Path '.\bin')

Add-Type -AssemblyName System.Drawing
$bitmap = [Drawing.Bitmap]::new(64,64)
$graphics = [Drawing.Graphics]::FromImage($bitmap)
$graphics.SmoothingMode = [Drawing.Drawing2D.SmoothingMode]::AntiAlias
$graphics.Clear([Drawing.Color]::Transparent)
$green = [Drawing.SolidBrush]::new([Drawing.Color]::FromArgb(88,101,242))
$dark = [Drawing.Pen]::new([Drawing.Color]::White,4)
$graphics.FillEllipse($green,4,4,56,56)
$graphics.DrawLines($dark,[Drawing.Point[]]@([Drawing.Point]::new(18,19),[Drawing.Point]::new(46,19),[Drawing.Point]::new(46,39),[Drawing.Point]::new(29,39),[Drawing.Point]::new(18,47),[Drawing.Point]::new(18,19)))
$graphics.Dispose(); $green.Dispose(); $dark.Dispose()
$memory = [IO.MemoryStream]::new()
$bitmap.Save($memory,[Drawing.Imaging.ImageFormat]::Png)
$bitmap.Dispose()
$image = $memory.ToArray(); $memory.Dispose()
$path = Join-Path $PSScriptRoot 'CLP.ico'
$stream = [IO.File]::Create($path)
$writer = [IO.BinaryWriter]::new($stream)
$writer.Write([uint16]0); $writer.Write([uint16]1); $writer.Write([uint16]1)
$writer.Write([byte]64); $writer.Write([byte]64); $writer.Write([byte]0); $writer.Write([byte]0)
$writer.Write([uint16]1); $writer.Write([uint16]32)
$writer.Write([uint32]$image.Length); $writer.Write([uint32]22)
$writer.Write($image)
$writer.Dispose()

$compiler = 'C:\Windows\Microsoft.NET\Framework64\v4.0.30319\csc.exe'
$automation = (Get-ChildItem 'C:\Windows\Microsoft.NET\assembly\GAC_MSIL\System.Management.Automation' -Recurse -Filter System.Management.Automation.dll | Select-Object -First 1).FullName
if (-not (Test-Path $compiler) -or -not $automation) { throw 'Для сборки окна нужна стандартная среда .NET Framework и Windows PowerShell.' }
& $compiler /nologo /target:winexe /platform:anycpu /out:'.\bin\CLP-Desktop.exe' /win32icon:'.\CLP.ico' /reference:$automation /reference:System.Windows.Forms.dll '.\desktop\Program.cs'
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
Write-Host 'Собрано bin\CLP-Desktop.exe'
