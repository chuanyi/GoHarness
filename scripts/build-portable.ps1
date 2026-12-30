param(
    [Parameter(Mandatory)][string]$OutputDirectory,
    [string]$GhosttyDll
)
$ErrorActionPreference = 'Stop'
$out = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($OutputDirectory)
if (Test-Path -LiteralPath $out) { throw "Choose a new output directory: $out" }
if ($GhosttyDll) { $GhosttyDll = (Resolve-Path -LiteralPath $GhosttyDll).Path }

function Assert-WindowsBinary([string]$Path, [int]$Subsystem) {
    $reader = [IO.BinaryReader]::new([IO.File]::OpenRead($Path))
    try {
        if ($reader.ReadUInt16() -ne 0x5a4d) { throw "Invalid DOS header: $Path" }
        $reader.BaseStream.Position = 60
        $pe = $reader.ReadUInt32()
        $reader.BaseStream.Position = $pe
        if ($reader.ReadUInt32() -ne 0x4550 -or $reader.ReadUInt16() -ne 0x8664) { throw "Expected AMD64 PE: $Path" }
        $reader.BaseStream.Position = $pe + 24
        if ($reader.ReadUInt16() -ne 0x20b) { throw "Expected PE32+: $Path" }
        if ($Subsystem) {
            $reader.BaseStream.Position = $pe + 24 + 68
            if ($reader.ReadUInt16() -ne $Subsystem) { throw "Wrong subsystem: $Path" }
        }
    } finally { $reader.Dispose() }
}

$oldWork = $env:GOWORK
Push-Location (Join-Path $PSScriptRoot '..')
try {
    $env:GOWORK = 'off'
    $target = go env GOOS GOARCH
    if ($LASTEXITCODE -or ($target -join '/') -ne 'windows/amd64') { throw 'Expected GOOS=windows and GOARCH=amd64' }
    $standard = 'core/agent-presets/presets/standard'
    $resources = @('cordis.yml','cordis.desktop.yml','cordis.tui.yml','cordis.acp.yml',
        "$standard/agent.cordis.yml","$standard/preset.yml",'LICENSE','licenses/Go.md',
        'licenses/DeepSeek.txt','licenses/Cordis.txt','licenses/Go-runtime.txt',
        'licenses/Octicons.txt','licenses/Unicode.txt','licenses/Ghostty.txt',
        'licenses/terminal/README.md')
    $copies = [ordered]@{
        'README.txt' = 'scripts/windows/README.txt'
        'THIRD_PARTY_NOTICES.md' = 'scripts/windows/THIRD_PARTY_NOTICES.md'
        'licenses/MyGo.txt' = 'internal-deps/mygo/LICENSE'
        'licenses/Go-TUI.txt' = 'internal-deps/go-tui/LICENSE'
        'licenses/gocordis.txt' = 'internal-deps/gocordis/LICENSE'
        'licenses/shader.txt' = 'internal-deps/mygo/internal/shader/LICENSE'
        'licenses/loading.md' = 'internal-deps/mygo/plugins/loading/NOTICE.md'
        'licenses/permissionflow.md' = 'internal-deps/mygo/plugins/permissionflow/NOTICE.md'
    }
    foreach ($file in 'LICENSE.txt','NOTICE.txt','THIRD_PARTY_NOTICES.txt') {
        $copies["licenses/ripgrep/$file"] = "core/tool-fs-search/rgbin/$file"
    }
    foreach ($inventory in 'licenses/Go.md','licenses/terminal/README.md') {
        $base = Split-Path $inventory
        foreach ($link in [regex]::Matches((Get-Content -Raw $inventory), '\]\(([^):]+)\)')) {
            $rel = $link.Groups[1].Value
            if ($rel -notmatch '^[a-zA-Z0-9@_+./-]+$' -or $rel -match '(^/|\.\.)') { throw "Unexpected license path $rel" }
            $resources += "$base/$rel"
        }
    }
    # This vendored implementation has a separate MIT notice absent from the module license.
    $xxhashNotice = 'licenses/go/github.com_klauspost_compress@v1.19.2/zstd/internal/xxhash/LICENSE.txt'
    if ($xxhashNotice -cnotin $resources) {
        throw "Missing xxhash notice link in licenses/Go.md: $xxhashNotice"
    }
    foreach ($file in $resources) { $copies[$file] = $file }
    foreach ($file in @($copies.Values) + @('desktop/goharness_windows_amd64.syso','core/tool-fs-search/rgbin/rg_windows_amd64.exe.zst')) {
        if (!(Test-Path -LiteralPath $file -PathType Leaf) -or !(Get-Item -LiteralPath $file).Length) {
            throw "Missing or empty resource: $file"
        }
    }
    $manifest = Get-Content -Raw internal-deps/mygo/plugins/terminal/mygo-plugin.json | ConvertFrom-Json
    $native = $manifest.libraries[0].files.'windows-amd64'
    if ($native.name -ne 'ghostty-vt.dll' -or $native.url -ne 'https://github.com/egoist/mygo/releases/download/libghostty-vt-befcdfd2c3a1/libghostty-vt-windows-amd64.dll' -or
        $native.sha256 -ne '53e8e2dd979702e8f2c48107af19be5a76efc2e88eb7cf1097218e899665da41') {
        throw 'Review terminal version, checksum and licenses before upgrading'
    }
    $dir = Join-Path $out GoHarness
    New-Item -ItemType Directory -Path $dir | Out-Null
    $dll = "$dir/ghostty-vt.dll"
    if ($GhosttyDll) { Copy-Item -LiteralPath $GhosttyDll -Destination $dll }
    else { Invoke-WebRequest -Uri $native.url -OutFile $dll }
    if ((Get-FileHash -LiteralPath $dll).Hash -ne $native.sha256) { throw 'Wrong ghostty-vt.dll SHA-256' }
    Assert-WindowsBinary $dll 0
    foreach ($entry in $copies.GetEnumerator()) {
        $dest = Join-Path $dir $entry.Key
        [IO.Directory]::CreateDirectory((Split-Path $dest)) | Out-Null
        Copy-Item -LiteralPath $entry.Value -Destination $dest
        if ((Get-FileHash -LiteralPath $entry.Value).Hash -ne (Get-FileHash -LiteralPath $dest).Hash) {
            throw "Resource mismatch: $dest"
        }
    }
    go build -mod=readonly -trimpath -buildvcs=false -ldflags '-s -w' -o "$dir/go-harness.exe" ./cmd/go-harness
    if ($LASTEXITCODE) { throw 'CLI build failed' }
    Push-Location desktop
    try {
        go build -mod=readonly -trimpath -buildvcs=false -ldflags '-s -w -H=windowsgui' -o "$dir/GoHarness-Desktop.exe" .
        if ($LASTEXITCODE) { throw 'Desktop build failed' }
    } finally { Pop-Location }
    Assert-WindowsBinary "$dir/go-harness.exe" 3
    Assert-WindowsBinary "$dir/GoHarness-Desktop.exe" 2
    $modules = Get-Content -Raw licenses/Go.md
    foreach ($exe in 'go-harness.exe','GoHarness-Desktop.exe') {
        $info = go version -m "$dir/$exe"
        if ($LASTEXITCODE) { throw "Cannot inspect $exe" }
        foreach ($line in $info) {
            if ($line -match '^\s+dep\s+(\S+)\s+(\S+)' -and $Matches[1] -notin 'go-harness','gocordis','github.com/egoist/mygo','github.com/grindlemire/go-tui') {
                if (!$modules.Contains("$($Matches[1]) | $($Matches[2]) |")) { throw "Missing module notice: $line" }
            }
        }
    }
    if (@(Get-ChildItem -LiteralPath $dir -File -Recurse -Force).Count -ne $copies.Count + 3) { throw 'Unexpected portable file count' }
} finally {
    Pop-Location
    $env:GOWORK = $oldWork
}
