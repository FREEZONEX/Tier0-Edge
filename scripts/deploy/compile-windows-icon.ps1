param(
  [Parameter(Mandatory)][string]$IconPath,
  [Parameter(Mandatory)][string]$BuildDirectory,
  [switch]$AsInvoker
)
$ErrorActionPreference = 'Stop'
$windres = if ($IsLinux) { 'x86_64-w64-mingw32-windres' } else { 'windres' }
$compiler = (Get-Command $windres -ErrorAction Stop).Source
$icon = (Resolve-Path -LiteralPath $IconPath).Path.Replace('\','/').Replace('"','\"')
$BuildDirectory = [IO.Path]::GetFullPath($BuildDirectory)
New-Item -ItemType Directory -Force -Path $BuildDirectory | Out-Null
$source = Join-Path $BuildDirectory 'tier0-logo.rc'
$resource = Join-Path $BuildDirectory 'tier0_logo_windows_amd64.syso'
if ((Test-Path -LiteralPath $source) -or (Test-Path -LiteralPath $resource)) { throw 'Icon resource build paths already exist; use a new build directory.' }
# Resource 1 is shared by Explorer, the native windows and the tray.
$resourceLines = @("1 ICON `"$icon`"")
if ($AsInvoker) {
  $manifest = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot 'windows-native.manifest')).Path.Replace('\','/').Replace('"','\"')
  $resourceLines += "1 24 `"$manifest`""
}
[IO.File]::WriteAllLines($source, $resourceLines, [Text.UTF8Encoding]::new($false))
& $compiler --input-format=rc --output-format=coff --target=pe-x86-64 --input $source --output $resource
if ($LASTEXITCODE -ne 0) { throw 'Windows application icon compilation failed.' }
$resource
