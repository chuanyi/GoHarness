# Development workflow

Start with [building](building.md) and [architecture](architecture.md). Work at the repository root with `$env:GOWORK = 'off'`. The Desktop module repeats local replacements because Go does not inherit replacements from required modules. Run module commands from each relevant directory. Check `go list -mod=readonly -deps -test ./...` before changing dependency versions.

- Edit `tui/view/*.gsx` and run `bash scripts/tui-generate.sh` from Git Bash. Review generated Go alongside the templates. The generator comes from the bundled Go TUI.
- Use [testing](testing.md) for the Windows checks. `go run ./cmd/tui-e2e` drives TUI scenarios. See [scripts](../scripts/README.md) for additional PTY and platform work.
- `task build-binary` is an optional CLI experiment. `go run ./scripts/modpatch` applies version-specific patches to copies in `build/modpatch` and writes `build/go.patched.mod`. The goja patch disables reflective method exposure to enable dead-code removal. Recheck it if workflows expose Go methods to JS. Revalidate version anchors on upgrades. Portable builds use the unpatched modules.
- Keep the [internal module inventory](../internal-deps/README.md) current. Compare a clean upstream export, preserve local fixes and license files, and test each changed module and its consumers. Check generated API tables separately from product changes.

## Automation

PowerShell 7, Git for Windows (including Bash), Go 1.27.3 and golangci-lint 2.16.0 on PATH support `./scripts/verify.ps1`. Task 3 is optional (`task verify`). Lefthook is optional (`lefthook install` with Bash on PATH). Hooks check staged Go formatting, vet both modules and run verification before push.

The Windows workflow runs five independent checks. Lint uses the PR base or prior push SHA. Locally set `LINT_BASE` to a commit SHA to compare a series. First pushes (all-zero base), manual dispatch and local runs without a base lint both modules in full. An invalid explicit base fails. Both modules must pass full lint before the initial push. Lint needs Git metadata. Use the other stages on exported trees. No release or artifact upload is part of verification.
