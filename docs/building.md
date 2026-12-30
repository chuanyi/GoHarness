# Build GoHarness on Windows amd64

Install Go 1.27.3 and Git for Windows. Use PowerShell 7 for verification. The root module declares Go 1.27. Desktop and MyGo require 1.27.3. Start at the repository root. Use a fresh output path.

```powershell
$env:GOWORK = 'off'
go version
go mod download
Push-Location desktop
go mod download
Pop-Location
./scripts/build-portable.ps1 -OutputDirectory ./build/preview
```

Go downloads public modules through your configured proxy or directly, subject to normal Go checksum verification. Relative replacements resolve from this tree. No sibling checkout, Node.js, npm or frontend build is required.

Run one at a time. The CLI uses the launch directory as its workspace.

```powershell
./build/preview/GoHarness/GoHarness-Desktop.exe
# Close Desktop before starting the CLI with the same home.
./build/preview/GoHarness/go-harness.exe
```

The build checks AMD64 PE headers and subsystems, shared YAML and preset hashes, module versions, license inputs and the terminal DLL. It downloads only the pinned [MyGo release](../internal-deps/mygo/plugins/terminal/mygo-plugin.json) for the native terminal. To use a local DLL, append `-GhosttyDll C:\cache\ghostty-vt.dll` to either script. Both paths enforce the same SHA-256. Keep the entire GoHarness folder together.

## Make one preview ZIP

Run `./scripts/package-windows.ps1 -OutputDirectory ../candidate` in PowerShell 7 with Git and Windows tar. Use a new directory and a short temporary path. The script exports HEAD with git archive, builds both clients from that export, reads the preview version from the packaged README and verifies a fresh extraction. Uncommitted changes are excluded. The ZIP contains just GoHarness/. SHA256SUMS.txt covers the ZIP, files.sha256 lists every extracted file, and source-commit.txt identifies the source. No signing, tags or upload.

Before redistribution review [source notices](../THIRD_PARTY_NOTICES.md), [assets](../licenses/Assets.md), [binary notices](../scripts/windows/THIRD_PARTY_NOTICES.md) in their installed layout and [terminal dependencies](../licenses/terminal/README.md). Verify the extracted package on clean Windows.

## Verify the Windows ZIP

The preview executables are unsigned. Obtain the expected digest from a trusted source. In PowerShell, run the following in the download directory and compare the entire hash with the matching entry in SHA256SUMS.txt. Stop on any mismatch. A checksum distributed alongside a ZIP alone cannot authenticate its publisher.

```powershell
Get-FileHash -Algorithm SHA256 ./GoHarness-v0.7.0-preview-windows-amd64.zip
```

Extract the complete folder. The optional files.sha256 manifest uses paths relative to the extraction directory. Install Git for Windows for historical Git diffs and workflows that require Git Bash.

## Build or run one client

These commands put the executables next to the source YAML. Keep the preset tree there too.

```powershell
go build -mod=readonly -trimpath -buildvcs=false -ldflags '-s -w' -o go-harness.exe ./cmd/go-harness
Push-Location desktop
go build -mod=readonly -trimpath -buildvcs=false -ldflags '-s -w -H=windowsgui' -o ../GoHarness-Desktop.exe .
Pop-Location
```

For `go run`, select configuration explicitly because the temporary executable has no adjacent resources. Run commands individually. Global CLI flags precede the command. Explicit configuration can be edited by the application, so use personal copies for persistent changes.

```powershell
go run ./cmd/go-harness -config cordis.tui.yml tui
go run ./cmd/go-harness -config cordis.acp.yml acp
go run ./cmd/go-harness -config cordis.yml serve
Push-Location desktop
go run . -config ../cordis.desktop.yml
Pop-Location
```

For an isolated data directory set `$env:GOHARNESS_HOME = Join-Path $env:TEMP ([guid]::NewGuid())` first. This does not hide inherited keys or a project `.env`.
