param([string]$ArchiveDirectory)

$ErrorActionPreference = 'Stop'
$data = $env:WHATSAPP_LOCAL_DATA
if (-not $data) {
    $data = Join-Path ([Environment]::GetFolderPath('LocalApplicationData')) 'WhatsAppLocaleCodex'
}
$target = Join-Path $data 'transcription'
$modelName = 'ggml-small-q5_1.bin'
if ((Test-Path -LiteralPath (Join-Path $target 'ffmpeg.exe') -PathType Leaf) -and
    (Test-Path -LiteralPath (Join-Path $target 'whisper/whisper-cli.exe') -PathType Leaf) -and
    (Test-Path -LiteralPath (Join-Path $target $modelName) -PathType Leaf)) {
    Write-Output 'Trascrizione locale già configurata.'
    exit 0
}

$scratch = Join-Path ([IO.Path]::GetTempPath()) ('whatsapp-locale-transcription-' + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $scratch | Out-Null
function Get-VerifiedFile($Name, $Url, $Sha256) {
    $file = if ($ArchiveDirectory) { Join-Path $ArchiveDirectory $Name } else { Join-Path $scratch $Name }
    if (-not (Test-Path -LiteralPath $file -PathType Leaf)) {
        $file = Join-Path $scratch $Name
        & curl.exe -fLsS --retry 2 -o $file $Url
        if ($LASTEXITCODE -ne 0) { throw "Download non riuscito: $Name" }
    }
    if ((Get-FileHash -LiteralPath $file -Algorithm SHA256).Hash -ne $Sha256) {
        throw "Checksum non valido: $Name"
    }
    return $file
}

try {
    $whisperZip = Get-VerifiedFile 'whisper-x64.zip' 'https://github.com/ggml-org/whisper.cpp/releases/download/v1.8.6/whisper-bin-x64.zip' 'b07ea0b1b4115a38e1a7b07debf581f0b77d999925f8acb8f39d322b0ba0a822'
    $ffmpegZip = Get-VerifiedFile 'ffmpeg-essentials.zip' 'https://github.com/GyanD/codexffmpeg/releases/download/9.1/ffmpeg-9.1-essentials_build.zip' 'b9bbbb3acece000cbeec994f856649354e52c773807841e78908374b24d658fd'
    $model = Get-VerifiedFile $modelName "https://huggingface.co/ggerganov/whisper.cpp/resolve/main/$modelName" 'ae85e4a935d7a567bd102fe55afc16bb595bdb618e11b2fc7591bc08120411bb'

    $extracted = Join-Path $scratch 'extracted'
    New-Item -ItemType Directory -Path $extracted | Out-Null
    & tar.exe -xf $whisperZip -C $extracted
    if ($LASTEXITCODE -ne 0) { throw 'Estrazione di Whisper non riuscita.' }
    & tar.exe -xf $ffmpegZip -C $extracted 'ffmpeg-9.1-essentials_build/bin/ffmpeg.exe'
    if ($LASTEXITCODE -ne 0) { throw 'Estrazione di FFmpeg non riuscita.' }
    $whisper = Get-ChildItem -LiteralPath $extracted -Recurse -Filter 'whisper-cli.exe' | Select-Object -First 1
    if (-not $whisper) { throw 'whisper-cli.exe non trovato.' }
    $whisperTarget = Join-Path $target 'whisper'
    New-Item -ItemType Directory -Path $whisperTarget -Force | Out-Null
    $binaries = Get-ChildItem -LiteralPath $whisper.DirectoryName -File |
        Where-Object { $_.Name -eq 'whisper-cli.exe' -or $_.Extension -eq '.dll' }
    foreach ($binary in $binaries) {
        Copy-Item -LiteralPath $binary.FullName -Destination $whisperTarget -Force
    }
    Copy-Item -LiteralPath (Join-Path $extracted 'ffmpeg-9.1-essentials_build/bin/ffmpeg.exe') -Destination $target -Force
    Copy-Item -LiteralPath $model -Destination (Join-Path $target $modelName) -Force
    Write-Output 'Trascrizione locale configurata.'
} finally {
    $resolved = (Resolve-Path -LiteralPath $scratch -ErrorAction SilentlyContinue).Path
    if ($resolved -eq $scratch -and (Split-Path -Leaf $resolved) -like 'whatsapp-locale-transcription-*') {
        Remove-Item -LiteralPath $resolved -Recurse -Force
    }
}
