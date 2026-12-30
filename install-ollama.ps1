param([switch]$ROCm)

$ErrorActionPreference = 'Stop'
$version = '0.40.26'
$base = "https://github.com/ollama/ollama/releases/download/v$version"
$archives = [ordered]@{
    'ollama-windows-amd64.zip' = '29af00634c3e9122d0c48bc4973b96b5a1fd62ce359b0a25043c36c522bfc891'
}
if ($ROCm) {
    $archives['ollama-windows-amd64-rocm.zip'] = '8a02edbdb748f02c37d19e489bc9d2f014ef67a8461f40952a4076be0599ade6'
}

$root = Join-Path $env:LOCALAPPDATA 'llmgw'
$target = Join-Path $root 'ollama'
if (Test-Path -LiteralPath $target) {
    throw "Refusing to replace existing runtime: $target"
}

$stage = Join-Path $root ([guid]::NewGuid().ToString())
$runtime = Join-Path $stage 'runtime'
New-Item -ItemType Directory -Path $runtime -Force | Out-Null
try {
    $ProgressPreference = 'SilentlyContinue'
    foreach ($archive in $archives.Keys) {
        $path = Join-Path $stage $archive
        Write-Host "Downloading Ollama $version ($archive)"
        curl.exe --fail --silent --show-error --location --proto '=https' --retry 3 --output $path "$base/$archive"
        if ($LASTEXITCODE -ne 0) { throw "Download failed: $archive" }
        if ((Get-FileHash -Algorithm SHA256 -LiteralPath $path).Hash -ne $archives[$archive]) {
            throw "Checksum mismatch: $archive"
        }

        Expand-Archive -LiteralPath $path -DestinationPath $runtime -Force
    }

    if (!(Test-Path -LiteralPath (Join-Path $runtime 'ollama.exe'))) { throw 'Missing ollama.exe' }
    [IO.Directory]::Move($runtime, $target)
    Write-Host "Installed Ollama $version in $target"
} finally {
    Remove-Item -LiteralPath $stage -Recurse -Force
}