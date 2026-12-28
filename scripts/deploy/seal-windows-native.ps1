param([Parameter(Mandatory)][string]$PayloadRoot,[Parameter(Mandatory)][string]$OutputDirectory)
$ErrorActionPreference = 'Stop'
if ($IsLinux) {
  $env:GOOS = 'windows'
  $env:GOARCH = 'amd64'
  $env:CGO_ENABLED = '0'
}
$goTarget = (& go env -json GOOS GOARCH | ConvertFrom-Json)
if ($LASTEXITCODE -ne 0 -or $goTarget.GOOS -ne 'windows' -or $goTarget.GOARCH -ne 'amd64') { throw 'Native Windows installer sealing requires the windows/amd64 Go target.' }
$PayloadRoot = (Resolve-Path $PayloadRoot).Path
$defenderCheck = Join-Path $PSScriptRoot 'test-windows-native-defender.ps1'
foreach ($forbidden in @('data','state','logs','.installing','stop.request')) {
  if (Test-Path -LiteralPath (Join-Path $PayloadRoot $forbidden)) { throw "Runtime state must never enter installer: $forbidden" }
}
$manifest = Get-Content -LiteralPath (Join-Path $PayloadRoot 'package.json') -Raw | ConvertFrom-Json
if ($manifest.productEdition -ne 'edge') { throw 'Payload productEdition must be edge.' }
if ($manifest.packageVersion -cne $manifest.productVersion -or $manifest.productVersion -cnotmatch '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$' -or
    $null -eq $manifest.revision -or $manifest.revision -isnot [long] -or $manifest.revision -lt 0 -or $manifest.revision -gt [uint32]::MaxValue) {
  throw 'Invalid package version or revision; rebuild using the current packager.'
}
if (!$manifest.distribution -or $manifest.distribution.edition -ne $manifest.productEdition -or $manifest.distribution.platform -ne 'windows/amd64' -or $manifest.distribution.deployment -ne 'native') { throw 'Shared product manifest is missing or inconsistent.' }
if ($manifest.schemaVersion -ge 2 -and $manifest.sourceDirty) { throw 'Validation payload was built from uncommitted source. Commit and rebuild before sealing the deliverable.' }
if (!(Test-Path -LiteralPath (Join-Path $PayloadRoot 'Start.exe'))) { throw 'Start.exe is missing; refuse to publish an incomplete payload.' }
# SIZE-REPORT.json describes the common program and belongs to its digest
# inventory. Recheck that inventory below instead of regenerating the report.
if (!$env:TIER0_NATIVE_ZIP_CACHE -or !(Test-Path -LiteralPath $env:TIER0_NATIVE_ZIP_CACHE)) {
  & (Join-Path $PSScriptRoot 'assert-windows-native-payload.ps1') -PayloadRoot $PayloadRoot
}
& node (Join-Path $PSScriptRoot 'seal-windows-file-digests.mjs') $PayloadRoot
if ($LASTEXITCODE -ne 0) { throw 'Cannot seal the Windows program file SHA-256 manifest.' }
$manifest = Get-Content -LiteralPath (Join-Path $PayloadRoot 'package.json') -Raw | ConvertFrom-Json
if ($IsWindows) { & $defenderCheck -ScanPath $PayloadRoot }
$OutputDirectory = [IO.Path]::GetFullPath($OutputDirectory)
New-Item -ItemType Directory -Force -Path $OutputDirectory | Out-Null
$repoRoot = (Resolve-Path (Join-Path $PSScriptRoot '../..')).Path
$buildDir = Join-Path $repoRoot ('backend/.build/native-installer-'+[Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $buildDir | Out-Null
$inventory = [Collections.Generic.Dictionary[string,long]]::new([StringComparer]::OrdinalIgnoreCase)
$entries = @(Get-ChildItem -LiteralPath $PayloadRoot -Force -File -Recurse | ForEach-Object {
  $relative = [IO.Path]::GetRelativePath($PayloadRoot,$_.FullName).Replace('\','/')
  if ($relative -ne 'FILES.txt') {
    $inventory.Add($relative,$_.Length)
    '{0}  {1}' -f $_.Length,$relative
  }
})
$inventoryPath = Join-Path $PayloadRoot 'FILES.txt'
[IO.File]::WriteAllLines($inventoryPath,$entries)
$inventory.Add('FILES.txt',(Get-Item -LiteralPath $inventoryPath).Length)
# The ZIP's CRC validates each extracted entry; the final EXE SHA-256 covers
# the complete embedded payload. Avoid reading thousands of files twice.
Write-Host "Compressing $($entries.Count) payload files..."
$sevenZip = (Get-Command 7z -ErrorAction Stop).Source
$archivePath = Join-Path $buildDir 'payload.zip'
Push-Location $PayloadRoot
try {
  # Reuse only immutable ZIP members from this build. The manifest and
  # length inventory are always regenerated for the selected site.
  $cache = $env:TIER0_NATIVE_ZIP_CACHE
  if ($cache) {
    $identity = $manifest.files | ConvertTo-Json -Compress -Depth 4
    if (Test-Path -LiteralPath $cache) {
      if ([IO.File]::ReadAllText("$cache.files") -cne $identity) { throw 'Shared payload changed before resealing' }
    } else {
      & $sevenZip a -tzip -mx=5 -mmt=on -y -bso0 -bsp0 $cache . '-x!package.json' '-x!FILES.txt'
      if ($LASTEXITCODE -ne 0) { throw 'Shared payload compression failed' }
      [IO.File]::WriteAllText("$cache.files",$identity)
    }
    Copy-Item -LiteralPath $cache -Destination $archivePath
    & $sevenZip a -tzip -mx=5 -y -bso0 -bsp0 $archivePath package.json FILES.txt
  } else {
    & $sevenZip a -tzip -mx=9 -mmt=on -y -bso0 -bsp0 $archivePath .
  }
  if ($LASTEXITCODE -ne 0) { throw 'Payload compression failed' }
} finally { Pop-Location }
# Refuse to seal a package if compression and enumeration disagree.
$archive = [IO.Compression.ZipFile]::OpenRead($archivePath)
try {
  foreach ($entry in $archive.Entries) {
    if ($entry.FullName.EndsWith('/')) { continue }
    $size = 0L
    if (!$inventory.TryGetValue($entry.FullName,[ref]$size) -or $size -ne $entry.Length) {
      throw "ZIP entry missing from or inconsistent with FILES.txt: $($entry.FullName)"
    }
    [void]$inventory.Remove($entry.FullName)
  }
  if ($inventory.Count -ne 0) { throw "FILES.txt entries missing from ZIP: $($inventory.Keys -join ', ')" }
} finally { $archive.Dispose() }
foreach ($pair in @(@('windows-native-installer.go','main.go'),@('windows-native-upgrade.go','upgrade.go'))) {
  $source = Get-Content -LiteralPath (Join-Path $PSScriptRoot $pair[0]) -Raw
  # Package-mode builds include the icon .syso; the repository-only entry files
  # use ignore tags so ordinary backend builds do not discover these tools.
  $source = $source -replace '(?m)^//go:build ignore\r?\n', ''
  [IO.File]::WriteAllText((Join-Path $buildDir $pair[1]), $source, [Text.UTF8Encoding]::new($false))
}
& (Join-Path $PSScriptRoot 'compile-windows-icon.ps1') -IconPath (Join-Path $repoRoot 'frontend/apps/web/public/favicon.ico') -BuildDirectory $buildDir -AsInvoker | Out-Null
$installer = Join-Path $OutputDirectory "Tier0-$($manifest.productEdition)-v$($manifest.packageVersion)-Windows-x64-Setup.exe"
if (Test-Path -LiteralPath $installer) { throw 'Installer identity already exists; use a new build instead of overwriting it.' }
Push-Location $buildDir
try {
  Write-Host 'Building the self-contained installer...'
  & go build -buildvcs=false -trimpath -ldflags "-s -w -H=windowsgui -X backend/internal/runtimeenv.BuildDeployment=native -X backend/internal/runtimeenv.BuildVersion=$($manifest.productVersion) -X backend/internal/runtimeenv.BuildPackageVersion=$($manifest.packageVersion) -X backend/internal/runtimeenv.BuildRevision=$($manifest.sourceRevision) -X backend/internal/nativedesktop.SitePins=$env:TIER0_NATIVE_SITE_PINS -X backend/internal/runtimeenv.BuildNativeSiteProfile=$($manifest.siteProfile)" -o $installer .
  if ($LASTEXITCODE -ne 0) { throw 'Installer compilation failed' }
} finally { Pop-Location }
if ($IsWindows) { & $defenderCheck -ScanPath $installer }
$hash = (Get-FileHash -LiteralPath $installer).Hash.ToLowerInvariant()
[IO.File]::WriteAllText(($installer+'.sha256'),($hash+'  '+[IO.Path]::GetFileName($installer)+[Environment]::NewLine))
if ($IsWindows) {
  $status = Get-MpComputerStatus -ErrorAction Stop
  $scanRecord = @{ scannedAt=[DateTime]::UtcNow.ToString('o'); sha256=$hash; payloadScan='passed'; installerScan='passed'; engineVersion=$status.AMEngineVersion; signatureVersion=$status.AntivirusSignatureVersion; realTimeProtectionEnabled=$status.RealTimeProtectionEnabled }
  [IO.File]::WriteAllText(($installer+'.defender.json'),($scanRecord | ConvertTo-Json))
} else {
  Write-Host 'Cross-built candidate: Defender scanning and installation validation are pending on Windows.'
}
Write-Host "Installer ready: $installer"
Write-Host "SHA-256: $hash"

Remove-Item -LiteralPath $buildDir -Recurse -Force
