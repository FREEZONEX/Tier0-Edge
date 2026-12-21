param([Parameter(Mandatory)][string]$OutputDirectory)
$ErrorActionPreference = 'Stop'
$repoRoot = (Resolve-Path (Join-Path $PSScriptRoot '../..')).Path
$exampleRoot = Join-Path $repoRoot 'runtime/native-app-examples'
$OutputDirectory = [IO.Path]::GetFullPath($OutputDirectory)
New-Item -ItemType Directory -Force -Path $OutputDirectory | Out-Null
foreach ($name in @('hello', 'metadata', 'records')) {
  $destination = Join-Path $OutputDirectory ($name + '.zip')
  if (Test-Path -LiteralPath $destination) { throw "Refusing to overwrite existing App ZIP: $destination" }
  $archive = [IO.Compression.ZipFile]::Open($destination, [IO.Compression.ZipArchiveMode]::Create)
  try {
    $files = @(Get-ChildItem -LiteralPath (Join-Path $exampleRoot $name) -File | ForEach-Object { @{source=$_.FullName;entry=$_.Name} })
    if ($name -ne 'hello') {
      $files += @{source=(Join-Path $exampleRoot 'uns-server.mjs');entry='server.mjs'}
      $files += @{source=(Join-Path $exampleRoot 'uns-index.html');entry='index.html'}
    }
    foreach ($file in $files) {
      [IO.Compression.ZipFileExtensions]::CreateEntryFromFile($archive, $file.source, $file.entry, [IO.Compression.CompressionLevel]::SmallestSize) | Out-Null
    }
  } finally { $archive.Dispose() }
  Get-Item -LiteralPath $destination | Select-Object Name, Length
}
