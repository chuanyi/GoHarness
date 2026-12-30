# Contributing to GoHarness

1. Prepare the [Windows development environment](docs/building.md). Use a disposable project, test credentials and a separate data directory.
2. Keep a change focused. Match surrounding Go conventions, run `gofmt` on changed files and add a regression test. Include regenerated files with their sources. See [development](docs/development.md).
3. Run `./scripts/verify.ps1` from PowerShell 7. Report the exact stages, platform and any failures or untested scenarios. For UI changes include sanitized screenshots and describe the interaction you checked.
4. Write a short commit subject describing the effect. In your pull request explain the problem, user-visible changes, verification and relevant compatibility risks.
5. For vendored changes record origin, revision, local patches, omissions and applicable licenses in the [inventory](internal-deps/README.md) and [notices](THIRD_PARTY_NOTICES.md). Preserve upstream copyright and attribution.

Review `git diff --cached` before committing. Exclude keys, private code, local profiles, logs, history, binaries and build output. Follow [security guidance](SECURITY.md) for sensitive reports.
