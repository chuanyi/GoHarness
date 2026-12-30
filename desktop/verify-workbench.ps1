[CmdletBinding(DefaultParameterSetName='History')]
param(
    [Parameter(Mandatory)][string]$DesktopExe,
    [Parameter(Mandatory)][string]$AutomationExe,
    [Parameter(Mandatory)][string]$OutputDirectory,
    [ValidateRange(101, 300)][int]$HistoryTurns = 110,
    [Parameter(ParameterSetName='History')][switch]$CodingWorkbench,
    [Parameter(ParameterSetName='DesktopUX')][switch]$DesktopUX
)

$ErrorActionPreference = 'Stop'
$DesktopExe = (Resolve-Path -LiteralPath $DesktopExe).Path
$AutomationExe = (Resolve-Path -LiteralPath $AutomationExe).Path
$repo = Split-Path -Parent $PSScriptRoot
$output = (New-Item -ItemType Directory -Path $OutputDirectory -Force).FullName
$probe = Join-Path ([IO.Path]::GetTempPath()) ('harness-workbench-' + [guid]::NewGuid().ToString('N').Substring(0, 10))
$null = New-Item -ItemType Directory -Path $probe
$homePath = Join-Path $probe 'data'
$projectA = (New-Item -ItemType Directory -Path (Join-Path $probe 'Project-A')).FullName
$projectB = (New-Item -ItemType Directory -Path (Join-Path $probe 'Project-B')).FullName
Copy-Item -LiteralPath (Join-Path $repo 'cordis.yml') -Destination $probe
$config = Join-Path $probe 'desktop-test.yml'
@'
- id: base
  include: cordis.yml
  patches:
    - id: webserver
      config: {host: 127.0.0.1, port: 0}
    - id: frontend-static
      disabled: true
    - id: mcp-minimax
      disabled: true
    - id: agent-default-model
      config: {provider: mock, model: mock-1}
'@ | Set-Content -LiteralPath $config -Encoding utf8

$env:MYGO_GPU = '0'
if ($DesktopUX) {
    # An override would prevent saving the selected language.
    Remove-Item Env:MYGO_LOCALE -ErrorAction SilentlyContinue
} else {
    $env:MYGO_LOCALE = 'zh-CN'
}
$env:MYGO_AUTOMATION_SESSION = Split-Path -Leaf $probe
$samples = [System.Collections.Generic.List[object]]::new()
$checks = [System.Collections.Generic.List[string]]::new()

function UI([string]$pattern, [int]$seconds = 15, [switch]$Full) {
    $deadline = [datetime]::UtcNow.AddSeconds($seconds)
    $snapshotArgs = @('snapshot')
    if ($Full) { $snapshotArgs += '--full' }
    do {
        $tree = (& $AutomationExe @snapshotArgs | Out-String)
        $match = [regex]::Match($tree, $pattern, [Text.RegularExpressions.RegexOptions]::Multiline)
        if ($match.Success) { return $match }
        Start-Sleep -Milliseconds 75
    } while ([datetime]::UtcNow -lt $deadline)
    throw "UI condition: $pattern`n$tree"
}

function Press([string]$pattern) {
    for ($attempt = 0; $attempt -lt 4; $attempt++) {
        $ref = (UI $pattern).Groups[1].Value
        & $AutomationExe press $ref | Out-Null
        if ($LASTEXITCODE -eq 0) { return }
    }
    throw "Cannot press $pattern"
}

function Fill([string]$pattern, [string]$text) {
    & $AutomationExe fill (UI $pattern).Groups[1].Value $text | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "Cannot fill $pattern" }
}

function RPC([string]$method, [hashtable]$payload = @{}) {
    $request = @{type='client-request'; rpcId=[guid]::NewGuid().ToString('N'); method=$method; payload=$payload}
    $response = Invoke-RestMethod -Method Post -Uri "http://127.0.0.1:$port/api/$method" -ContentType 'application/json' -TimeoutSec 8 -Body ($request | ConvertTo-Json -Depth 10 -Compress)
    if (!$response.result.ok) { throw "$method failed: $($response.result.error | ConvertTo-Json -Compress)" }
    return $response.result.value
}

function SendPrompt([string]$id, [string]$message) {
    $null = RPC 'session.prompt' @{sessionId=$id; requestId=[guid]::NewGuid().ToString('N'); content=@(@{type='text'; text=$message})}
}

function Sample([string]$scene, [int]$settleMs = 1200) {
    Start-Sleep -Milliseconds $settleMs
    $runtime = RPC 'host.runtimeStats'
    $counter = Get-CimInstance Win32_PerfFormattedData_PerfProc_Process -Filter "IDProcess = $($app.Id)"
    if (!$counter) { throw "Missing Windows process counters for $($app.Id)" }
    $samples.Add([pscustomobject]@{
        Scene=$scene
        WorkingSetMiB=[math]::Round($counter.WorkingSet / 1MB, 1)
        PrivateWorkingSetMiB=[math]::Round($counter.WorkingSetPrivate / 1MB, 1)
        PrivateCommitMiB=[math]::Round($counter.PrivateBytes / 1MB, 1)
        GoHeapAllocMiB=$runtime.memory.heapAllocMB
        LiveSessions=$runtime.liveSessions
    })
}

function OpenApp([string]$socketName) {
    $env:MYGO_AUTOMATION = Join-Path $probe $socketName
    $script:app = Start-Process -FilePath $DesktopExe -WorkingDirectory $projectA -ArgumentList @('-home', ('"{0}"' -f $homePath), '-config', ('"{0}"' -f $config)) -PassThru
    for ($attempt = 0; $attempt -lt 50; $attempt++) {
        & $AutomationExe open --socket $env:MYGO_AUTOMATION 2>$null | Out-Null
        if ($LASTEXITCODE -eq 0) { return }
        if ($app.HasExited) { throw "Desktop exited: $($app.ExitCode)" }
        Start-Sleep -Milliseconds 100
    }
    throw 'Automation socket did not open'
}

function CloseApp {
    if ($app -and !$app.HasExited) {
        # Closing the window hides it to the tray. Quit via the File menu
        # so persistence finishes before the next fixture opens the same home.
        try {
            & $AutomationExe key Escape | Out-Null
            Press '^\s*(@e\d+) \[menuButton\] "(文件菜单|File menu)"'
            $quit = (UI '^\s*(@e\d+) \[menuItem\] "(退出 GoHarness|Quit GoHarness)"').Groups[1].Value
            & $AutomationExe press $quit | Out-Null
            if (!$app.WaitForExit(10000)) { throw "Desktop did not quit (PID $($app.Id))" }
            if ($app.ExitCode -ne 0) { throw "Desktop quit with code $($app.ExitCode)" }
        } finally {
            if (!$app.HasExited) { $app.Kill() }
        }
    }
}

function ConnectRPC {
    $deadline = [datetime]::UtcNow.AddSeconds(12)
    do {
        $listener = Get-NetTCPConnection -OwningProcess $app.Id -State Listen -ErrorAction SilentlyContinue |
            Where-Object LocalAddress -eq '127.0.0.1' | Select-Object -First 1
        if ($listener) {
            $script:port = $listener.LocalPort
            return
        }
        if ($app.HasExited) { throw "Desktop exited before starting RPC" }
        Start-Sleep -Milliseconds 120
    } while ([datetime]::UtcNow -lt $deadline)
    throw "Desktop RPC listener did not start"
}

function Test-DesktopUX {
    function Select-Control([string]$labels) {
        Press ('^\s*(@e\d+) \[(?:button|menuButton|menuItem|menuItemCheckBox|menuItemRadio|tab)\] "(?:' + $labels + ')"')
    }
    function Save-View([string]$name) {
        & $AutomationExe screenshot (Join-Path $output "$name.png") | Out-Null
        if ($LASTEXITCODE) { throw "Screenshot failed: $name" }
    }
    function Get-SettingsToolbarPosition([string]$tab) {
        # Wait for the requested page, not just its navigation button.
        $null = UI ('\[text\] "' + [regex]::Escape($tab) + '"')
        $refresh = UI '\[button\] "(刷新设置|Refresh settings)"[^\r\n]*bounds=([\d.-]+,[\d.-]+),' -Full
        return $refresh.Groups[2].Value
    }
    $docs = (New-Item -ItemType Directory (Join-Path $projectA 'docs')).FullName
    foreach ($file in 'main.go','README.md','build.ps1','config.yml','笔记.txt','A-long-file-name-with-multiple-sections-and-an-extension.md') {
        Set-Content (Join-Path $projectA $file) 'test'
    }
    Set-Content (Join-Path $docs 'guide.md') '# Example guide'
    OpenApp 'settings.sock'
    $null = UI '\[button\] "(新建会话|New session)"\r?$'
    ConnectRPC
    $wa = (RPC 'workspace.create' @{path=$projectA}).workspace.workspaceId
    $id = (RPC 'session.create' @{sessionId='qa-demo'; workspaceId=$wa; cwd=$projectA}).sessionId
    $null = RPC 'session.rename' @{sessionId=$id; title='Design review'}
    CloseApp
    OpenApp 'language.sock'
    Select-Control 'Design review'
    $null = UI '\[textField\] "(消息输入|Message input)"'
    Select-Control '系统设置|Settings'
    Select-Control '界面语言|Language'
    Select-Control '简体中文'
    $toolbar = Get-SettingsToolbarPosition '模型'
    foreach ($tab in '模型','凭证','MCP','插件') {
        Select-Control $tab
        if ((Get-SettingsToolbarPosition $tab) -ne $toolbar) { throw "Settings toolbar moved: $tab" }
        Save-View "zh-$tab"
    }
    Select-Control '界面语言'
    Select-Control 'English'
    foreach ($tab in 'Models','Credentials','MCP','Plugins') {
        Select-Control $tab
        if ((Get-SettingsToolbarPosition $tab) -ne $toolbar) { throw "Settings toolbar moved: $tab" }
        Save-View "en-$tab"
    }
    Select-Control 'Close settings'
    CloseApp
    OpenApp 'restart.sock'
    $null = UI '\[button\] "Settings"\r?$'
    Select-Control 'Open inspector'
    Select-Control 'Files'
    $null = UI '\[button\] "main\.go"'
    Save-View 'files-en'
    Select-Control 'docs/'
    Select-Control 'guide\.md'
    $null = UI 'Example guide'
    Select-Control 'Back to folder'
    Select-Control 'Up one level'
    $null = UI '\[button\] "main\.go"'
    Select-Control 'Settings'
    Select-Control 'Language'
    Select-Control '简体中文'
    Select-Control '关闭系统设置'
    $null = UI '\[tab\] "文件"'
    Save-View 'files-zh'
    Fill $composer '验收 draft 012'
    Select-Control '关闭窗口'
    Start-Sleep -Milliseconds 400
    if ($app.HasExited -or ((& $AutomationExe windows | Out-String) -notmatch 'hidden')) {
        throw 'Close did not hide the window'
    }
    $other = Start-Process -FilePath $DesktopExe -WorkingDirectory $projectA -ArgumentList @('-home', ('"{0}"' -f $homePath)) -PassThru
    if (!$other.WaitForExit(8000)) {
        $other.Kill()
        throw 'Secondary instance did not exit'
    }
    if ($other.ExitCode -ne 0 -or $app.HasExited) { throw 'Second launch failed' }
    $null = UI 'value="验收 draft 012"'
    if ((& $AutomationExe windows | Out-String) -match 'hidden') { throw 'Window still hidden' }
    CloseApp
    Write-Output "Desktop UX passed. Screenshots in $output"
}

$composer = '^\s*(@e\d+) \[textField\] "消息输入"'
try {
    if ($DesktopUX) {
        Test-DesktopUX
        return
    }
    $startup = [Diagnostics.Stopwatch]::StartNew()
    OpenApp 'first.sock'
    $null = UI '^\s*(@e\d+) \[button\] "新建会话"\r?$'
    $startup.Stop()
    ConnectRPC
    Sample 'idle'

    $wa = (RPC 'workspace.create' @{path=$projectA}).workspace.workspaceId
    $wb = (RPC 'workspace.create' @{path=$projectB}).workspace.workspaceId
    $a = (RPC 'session.create' @{sessionId='bench-a'; workspaceId=$wa; cwd=$projectA}).sessionId
    $b = (RPC 'session.create' @{sessionId='bench-b'; workspaceId=$wb; cwd=$projectB}).sessionId
    $c = (RPC 'session.create' @{sessionId='bench-c'; workspaceId=$wb; cwd=$projectB}).sessionId
    for ($i = 1; $i -le $HistoryTurns; $i++) {
        SendPrompt $a ("工作台历史 {0:D3}`n`n- **固定段落**`n- `"Go Harness Markdown`"" -f $i)
    }
    $last = '工作台历史 {0:D3}' -f $HistoryTurns
    $deadline = [datetime]::UtcNow.AddSeconds(30)
    $settled = $false
    do {
        $tail = RPC 'session/page' @{address=@{kind='session'; sessionId=$a}; maxMessages=4}
        $settled = @($tail.records | Where-Object {
            $_.event.type -eq 'assistant/message' -and
            ($_.event.data.message.content.text -join ' ') -like "*我收到了：$last*"
        }).Count -gt 0
        if ($settled) { break }
        Start-Sleep -Milliseconds 120
    } while ([datetime]::UtcNow -lt $deadline)
    if (!$settled) { throw 'History fixture did not settle' }
    $null = RPC 'session.rename' @{sessionId=$a; title='长历史'}
    $null = RPC 'session.rename' @{sessionId=$b; title='并行草稿'}
    $null = RPC 'session.rename' @{sessionId=$c; title='变更审查'}
    CloseApp
    OpenApp 'fixtures.sock'
    $null = UI '^\s*(@e\d+) \[button\] "新建会话"\r?$'
    ConnectRPC
    $null = UI '\[button\] "收起项目 Project-B"'
    $null = UI '\[button\] "收起项目 Project-A"'
    $sidebar = & $AutomationExe snapshot | Out-String
    if ($sidebar.IndexOf('[button] "收起项目 Project-B"') -ge $sidebar.IndexOf('[button] "收起项目 Project-A"')) {
        throw 'Newer Project-B must appear above Project-A'
    }
    & $AutomationExe screenshot (Join-Path $output 'sidebar.png') | Out-Null
    $session = (UI '^\s*(@e\d+) \[button\] "变更审查"').Groups[1].Value
    & $AutomationExe click $session --button right | Out-Null
    $null = UI '\[menuItem\] "重命名"'
    $null = UI '\[menuItem\] "归档"'
    $menu = & $AutomationExe snapshot | Out-String
    if ($menu -match '\[menuItem\] "删除') { throw 'Session context menu still shows Delete' }
    & $AutomationExe screenshot (Join-Path $output 'sidebar-session-menu.png') | Out-Null
    & $AutomationExe key Escape | Out-Null
    $checks.Add('projects are newest first and the session context menu offers rename and archive without Delete')
    Press '^\s*(@e\d+) \[button\] "[^"\r\n]*长历史[^"\r\n]*"'
    $null = UI $last
    Sample 'long-history'
    & $AutomationExe wheel 650 275 0 -870 | Out-Null

    for ($i = 1; $i -le 7; $i++) { SendPrompt $a "mockthink 流式 $i" }
    $null = UI '当前回合运行中'
    $null = UI '\[button\] "长历史"[^\r\n]*description="长历史 · 运行中"' -Full
    Sample 'streaming' 0
    Press '^\s*(@e\d+) \[button\] "[^"\r\n]*并行草稿[^"\r\n]*"'
    Fill $composer '第二个项目中的未提交草稿'
    SendPrompt $c '执行'
    $approvalRow = (UI '^\s*(@e\d+) \[button\] "变更审查"[^\r\n]*description="变更审查 · 待审批"' -Full).Groups[1].Value
    & $AutomationExe pointer move $approvalRow | Out-Null
    Start-Sleep -Milliseconds 750
    & $AutomationExe screenshot (Join-Path $output 'sidebar-status-tooltip.png') | Out-Null
    Press '^\s*(@e\d+) \[button\] "待处理 \d+"'
    Press '^\s*(@e\d+) \[button\] "变更审查"'
    $null = UI 'echo mock-bash-ok'
    Press '^\s*(@e\d+) \[button\] "拒绝"'
    Press '^\s*(@e\d+) \[button\] "全部"(?: key=[^\r\n]+)?\r?$'
    $null = UI '\[button\] "并行草稿"[^\r\n]*description="并行草稿 · 草稿"' -Full
    & $AutomationExe screenshot (Join-Path $output 'sidebar-status.png') | Out-Null
    Press '^\s*(@e\d+) \[button\] "[^"\r\n]*并行草稿[^"\r\n]*"'
    $null = UI 'value="第二个项目中的未提交草稿"'
    $checks.Add('two projects, three sessions, background approval, draft preserved')
    $checks.Add('session titles stay stable while accessible descriptions reflect running, approval and draft status')
    Sample 'switched'

    Press '^\s*(@e\d+) \[button\] "[^"\r\n]*变更审查[^"\r\n]*"'
    SendPrompt $c 'mocktool str_replace_editor {"command":"create","path":"workbench.txt","file_text":"Workbench diff sample"}'
    Press '^\s*(@e\d+) \[button\] "允许一次"'
    Press '^\s*(@e\d+) \[menuButton\] "会话操作"'
    $null = UI '\[menuItem\] "重命名"'
    & $AutomationExe key Escape | Out-Null
    Press '^\s*(@e\d+) \[button\] "显示工作详情"'
    $null = UI '\[text\] "工作目录"'
    & $AutomationExe screenshot (Join-Path $output 'work-details.png') | Out-Null
    Press '^\s*(@e\d+) \[button\] "打开检查区"'
    $tabs = & $AutomationExe snapshot | Select-String '\[tab\] "([^"]+)"' | ForEach-Object { $_.Matches[0].Groups[1].Value }
    if (($tabs -join ',') -ne '文件,变更,终端') { throw "Unexpected inspector tabs: $tabs" }
    $null = UI '\[text\] "工作目录"'
    & $AutomationExe screenshot (Join-Path $output 'work-details-and-sidebar.png') | Out-Null
    Press '^\s*(@e\d+) \[button\] "隐藏工作详情"'
    Press '^\s*(@e\d+) \[tab\] "变更"(?: key=[^\r\n]+)?\r?$'
    Press '^\s*(@e\d+) \[button\] "workbench.txt'
    $null = UI '\[insertion\] "Workbench diff sample"'
    $null = UI '\[button\] "返回变更列表"'
    if (!(Test-Path -LiteralPath (Join-Path $projectB 'workbench.txt')) -or (Test-Path -LiteralPath (Join-Path $projectA 'workbench.txt'))) {
        throw 'The file edit escaped the selected session workspace'
    }
    $checks.Add('relative file edit stays in the selected workspace and appears in Diff')
    $checks.Add('session actions open and work details toggle independently of the Files, Changes and Terminal tabs')
    Sample 'diff-open'
    & $AutomationExe screenshot (Join-Path $output 'workbench.png') | Out-Null
    Press '^\s*(@e\d+) \[button\] "返回变更列表"'
    $null = UI '\[button\] "workbench.txt"'
    Press '^\s*(@e\d+) \[button\] "关闭检查区"'
    Sample 'diff-closed'
    Press '^\s*(@e\d+) \[button\] "[^"\r\n]*并行草稿[^"\r\n]*"'
    CloseApp
    $saved = Get-Content -LiteralPath (Join-Path $homePath 'desktop-workbench.json') -Raw | ConvertFrom-Json
    $anchor = $saved.views.'bench-a'.anchor
    if (!$anchor) { throw 'No reading anchor saved for the scrolled session' }
    OpenApp 'restart.sock'
    $null = UI 'value="第二个项目中的未提交草稿"'
    Press '^\s*(@e\d+) \[button\] "[^"\r\n]*长历史[^"\r\n]*"'
    $null = UI ('\[listItem\][^\r\n]*key="?'+[regex]::Escape($anchor)+'"?\r?$')
    $checks.Add('focused session, unsent draft and scrolled reading anchor restored after restart')

    if ($CodingWorkbench) {
        ConnectRPC
        Press '^\s*(@e\d+) \[button\] "[^"\r\n]*变更审查[^"\r\n]*"'
        $null = UI 'Workbench diff sample'
        $docs = (New-Item -ItemType Directory -Path (Join-Path $projectB 'docs')).FullName
        [IO.File]::WriteAllText((Join-Path $docs 'guide.md'), "# 文件预览验收" + [Environment]::NewLine + [Environment]::NewLine + "**渲染后的内容**")
        [IO.File]::WriteAllText((Join-Path $docs 'sample.go'), "package preview" + [Environment]::NewLine + "func Check() bool { return true }")
        [IO.File]::WriteAllText((Join-Path $docs 'single.md'), "# 单行 Markdown")
        SendPrompt $c '请查看 [项目说明](docs/guide.md)'
        Press '^\s*(@e\d+) \[link\] "项目说明"'
        $null = UI '\[heading\] "文件预览验收"'
        $null = UI '渲染后的内容'
        & $AutomationExe screenshot (Join-Path $output 'markdown-preview.png') | Out-Null
        Press '^\s*(@e\d+) \[button\] "返回目录"'
        Press '^\s*(@e\d+) \[button\] "sample.go"'
        $null = UI '\[textField\] "代码预览"'
        & $AutomationExe screenshot (Join-Path $output 'code-preview.png') | Out-Null
        Press '^\s*(@e\d+) \[button\] "返回目录"'
        Press '^\s*(@e\d+) \[button\] "single.md"'
        $null = UI '\[heading\] "单行 Markdown"'
        Press '^\s*(@e\d+) \[button\] "返回目录"'
        Press '^\s*(@e\d+) \[button\] "上一级"'
        $null = UI '\[button\] "docs/"'
        Press '^\s*(@e\d+) \[button\] "关闭检查区"'
        $checks.Add('a conversation link opens rendered Markdown, code opens in the native editor, and return restores the directory')
        $big = '0123456789 abcdefghijklmnopqrstuvwxyz ' + ('x' * 72)
        [IO.File]::WriteAllText((Join-Path $projectB 'large-preview.txt'),(($big + [Environment]::NewLine) * 50000))
        Sample 'coding-settled'
        Press '^\s*(@e\d+) \[button\] "打开检查区"'
        Press '^\s*(@e\d+) \[tab\] "文件"(?: key=[^\r\n]+)?\r?$'
        Press '^\s*(@e\d+) \[button\] "large-preview.txt"'
        $null = UI '第 1 行起'
        Press '^\s*(@e\d+) \[button\] "下一页"'
        $null = UI '第 161 行起'
        Sample 'large-preview-open'
        Press '^\s*(@e\d+) \[button\] "关闭检查区"'
        Sample 'large-preview-closed' 2500
        Press '^\s*(@e\d+) \[button\] "打开检查区"'
        Press '^\s*(@e\d+) \[tab\] "终端"(?: key=[^\r\n]+)?\r?$'
        $null = UI '\[button\] "关闭检查区"'
        $deadline = [datetime]::UtcNow.AddSeconds(15)
        do {
            $terminal = @(RPC 'terminal/list' @{sessionId=$c}) | Select-Object -First 1
            if ($terminal.controllerId) { break }
            Start-Sleep -Milliseconds 120
        } while ([datetime]::UtcNow -lt $deadline)
        if (!$terminal.controllerId -or $terminal.cwd -ne $projectB) { throw 'PTY did not attach to the selected project' }
        $ptyID = $terminal.id
        Press '^\s*(@e\d+) \[button\] "显示工作详情"'
        $null = UI '\[text\] "工作目录"'
        Press '^\s*(@e\d+) \[button\] "隐藏工作详情"'
        $terminal = @(RPC 'terminal/list' @{sessionId=$c}) | Select-Object -First 1
        if (!$terminal.controllerId -or $terminal.id -ne $ptyID) { throw 'Work details interrupted the terminal attachment' }
        Sample 'terminal-visible'
        Press '^\s*(@e\d+) \[tab\] "文件"(?: key=[^\r\n]+)?\r?$'
        $null = UI '第 161 行起'
        Press '^\s*(@e\d+) \[tab\] "终端"(?: key=[^\r\n]+)?\r?$'
        $null = UI '\[button\] "关闭终端"'
        & $AutomationExe screenshot (Join-Path $output 'terminal.png') | Out-Null
        Press '^\s*(@e\d+) \[button\] "关闭检查区"'
        Sample 'terminal-hidden' 2500
        $terminal = @(RPC 'terminal/list' @{sessionId=$c}) | Select-Object -First 1
        if ($terminal.controllerId -or $terminal.id -ne $ptyID) { throw 'Hiding terminal must release input while retaining its PTY' }
        Press '^\s*(@e\d+) \[button\] "打开检查区"'
        $null = UI '\[button\] "关闭终端"'
        Press '^\s*(@e\d+) \[button\] "[^"\r\n]*并行草稿[^"\r\n]*"'
        $null = UI '\[button\] "启动终端"'
        if (@(RPC 'terminal/list' @{sessionId=$b}).Count -ne 0) { throw 'Switching sessions started an unsolicited PTY' }
        Press '^\s*(@e\d+) \[button\] "[^"\r\n]*变更审查[^"\r\n]*"'
        $null = UI '\[button\] "关闭终端"'
        $deadline = [datetime]::UtcNow.AddSeconds(15)
        do {
            $terminal = @(RPC 'terminal/list' @{sessionId=$c}) | Select-Object -First 1
            if ($terminal.controllerId) { break }
            Start-Sleep -Milliseconds 120
        } while ([datetime]::UtcNow -lt $deadline)
        if (!$terminal.controllerId -or $terminal.id -ne $ptyID) { throw 'Returning to the session did not reattach the same PTY' }
        $checks.Add('large file preview pages, terminal persists across tabs, hiding, and session switches')
    }

    $result = [pscustomobject]@{
        BuildHash=(Get-FileHash -LiteralPath $DesktopExe).Hash
        Renderer='CPU (MYGO_GPU=0)'
        HistoryTurns=$HistoryTurns
        StartupToReadyMs=$startup.ElapsedMilliseconds
        Checks=$checks.ToArray()
        Samples=$samples.ToArray()
    }
    $result | ConvertTo-Json -Depth 6 | Set-Content -LiteralPath (Join-Path $output 'baseline.json') -Encoding utf8
    $result.Samples | Format-Table
    Write-Output "Data: $probe"
} catch {
    Write-Output "Fixture retained at $probe"
    if ($DesktopUX -and $app -and !$app.HasExited) {
        & $AutomationExe screenshot (Join-Path $output 'failure.png') | Out-Null
        $app.Kill()
        $app.WaitForExit()
    }
    if ($samples.Count -gt 0) {
        $samples.ToArray() | ConvertTo-Json -Depth 5 | Set-Content -LiteralPath (Join-Path $output 'partial.json') -Encoding utf8
    }
    throw
} finally {
    CloseApp
}
