# PowerShell 7. Build only the committed HEAD, including the exported build script.
param([Parameter(Mandatory)][string]$OutputDirectory, [string]$GhosttyDll)
$ErrorActionPreference = 'Stop'
$out = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($OutputDirectory)
if (Test-Path -LiteralPath $out) { throw "Choose a new candidate directory: $out" }
if ($GhosttyDll) { $GhosttyDll = (Resolve-Path -LiteralPath $GhosttyDll).Path }
$work = Join-Path $env:TEMP ("gh-" + [guid]::NewGuid().ToString('N'))
Push-Location "$PSScriptRoot/.."
try {
    $commit = git rev-parse --verify HEAD
    if ($LASTEXITCODE) { throw 'Cannot resolve HEAD' }
    New-Item -ItemType Directory -Path "$work/src" | Out-Null
    git archive --format=tar -o "$work/source.tar" $commit
    if ($LASTEXITCODE) { throw 'Cannot export HEAD' }
    tar.exe -xf "$work/source.tar" -C "$work/src"
    if ($LASTEXITCODE) { throw 'Cannot unpack source' }
    & "$work/src/scripts/build-portable.ps1" -OutputDirectory "$work/dist" -GhosttyDll $GhosttyDll
    $version = ((Get-Content "$work/dist/GoHarness/README.txt" -First 1) -split ' ')[1]
    if ($version -notmatch '^v\d+\.\d+\.\d+-preview$') { throw 'Expected a preview version' }
    $name = "GoHarness-$version-windows-amd64.zip"
    $zip = Join-Path $work $name
    [IO.Compression.ZipFile]::CreateFromDirectory("$work/dist", $zip)
    [IO.Compression.ZipFile]::ExtractToDirectory($zip, "$work/check")
    $files = Get-ChildItem "$work/dist" -Recurse -Force -File | Sort-Object FullName
    $inventory = foreach ($file in $files) {
        $path = [IO.Path]::GetRelativePath("$work/dist", $file.FullName).Replace('\','/')
        $hash = (Get-FileHash -LiteralPath $file.FullName).Hash.ToLowerInvariant()
        if (!$path.StartsWith('GoHarness/') -or !$file.Length -or
            (Get-FileHash -LiteralPath "$work/check/$path").Hash -ne $hash) { throw "Invalid ZIP entry: $path" }
        "$hash  $path"
    }
    $digest = (Get-FileHash -LiteralPath $zip).Hash.ToLowerInvariant()
    New-Item -ItemType Directory -Path $out | Out-Null
    Copy-Item -LiteralPath $zip -Destination $out
    if ((Get-FileHash -LiteralPath "$out/$name").Hash -ne $digest) { throw 'ZIP copy mismatch' }
    "$digest  $name" | Set-Content "$out/SHA256SUMS.txt" -Encoding ascii
    $inventory | Set-Content "$out/files.sha256" -Encoding utf8NoBOM
    $commit | Set-Content "$out/source-commit.txt" -Encoding ascii
    Write-Host "$commit -> $out/$name ($digest)"
} finally {
    Pop-Location
    if ((Test-Path -LiteralPath $work) -and
        (Split-Path (Resolve-Path -LiteralPath $work).Path) -eq (Resolve-Path -LiteralPath $env:TEMP).Path -and
        (Split-Path $work -Leaf) -match '^gh-[a-f0-9]{32}$') {
        Remove-Item -LiteralPath $work -Recurse -Force
    }
}
