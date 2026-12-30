param(
    [ValidateSet('Root','Desktop','Dependencies','Portable','Lint','All')]
    [string]$Stage = 'All',
    [string]$Base = $env:LINT_BASE,
    [string]$GhosttyDll
)
$ErrorActionPreference = 'Stop'
$env:GOWORK = 'off'
$env:GOFLAGS = '-mod=readonly'
$bashDir = Join-Path (Split-Path (Split-Path (Get-Command git.exe).Source)) 'bin'
if (!(Test-Path "$bashDir/bash.exe")) { throw 'Install Git for Windows with Git Bash' }
$env:PATH = "$bashDir;$env:PATH"

function Invoke-Check {
    param([string]$Program)
    $Arguments = $args
    Write-Host "$PWD> $Program $Arguments"
    & $Program @Arguments
    if ($LASTEXITCODE) { throw "$Program failed ($LASTEXITCODE)" }
}

Push-Location "$PSScriptRoot/.."
try {
    foreach ($module in 'Root','Desktop') {
        if ($Stage -notin 'All',$module) { continue }
        $directory = if ($module -eq 'Root') { '.' } else { 'desktop' }
        Push-Location $directory
        try {
            Invoke-Check go vet ./...
            Invoke-Check go build -trimpath ./...
            Invoke-Check go test -count=1 -p=1 ./...
        } finally { Pop-Location }
    }
    if ($Stage -in 'All','Dependencies') {
        foreach ($module in 'gocordis','go-tui','mygo') {
            Push-Location "internal-deps/$module"
            try {
                if ($module -eq 'mygo') {
                    Invoke-Check go test -count=1 . ./i18n ./ui ./ui/editor ./ui/markdown ./plugins/terminal/...
                } else {
                    Invoke-Check go test -count=1 ./...
                }
            } finally { Pop-Location }
        }
    }
    if ($Stage -in 'All','Portable') {
        $out = Join-Path $env:TEMP ("GoHarness-" + [guid]::NewGuid())
        Write-Host "Candidate $out"
        & ./scripts/build-portable.ps1 -OutputDirectory $out -GhosttyDll $GhosttyDll
        # go test also exits zero for an unmatched -run filter or a skipped test.
        Invoke-Check go test -v -count=1 ./acp -run '^TestBinaryNewPromptRestartLoad$' -args -acp-cli "$out/GoHarness/go-harness.exe" |
            Tee-Object -Variable protocolResult
        if (!($protocolResult -match '^--- PASS: TestBinaryNewPromptRestartLoad ')) {
            throw 'The packaged ACP contract did not run to completion'
        }
    }
    if ($Stage -in 'All','Lint') {
        if ($Base -match '^0+$') { $Base = '' }
        if (!$Base) { Write-Host 'Full lint (no base). Existing findings fail this stage.' }
        $options = @('run','--timeout=10m')
        if ($Base) {
            if ($Base -notmatch '^[a-fA-F0-9]{7,40}$') { throw 'Expected a base commit SHA' }
            git cat-file -e "$Base^{commit}"
            if ($LASTEXITCODE) { throw "Cannot resolve lint base $Base" }
            Write-Host "Incremental lint from $Base"
            $options += "--new-from-rev=$Base"
        }
        $failed = @()
        foreach ($module in '.', 'desktop') {
            Push-Location $module
            try { Invoke-Check golangci-lint @options ./... }
            catch { Write-Warning $_; $failed += $module }
            finally { Pop-Location }
        }
        if ($failed.Count) { throw "Lint failed in $failed" }
    }
} finally { Pop-Location }
