// Package pwsandbox is the Go port of @deepseek-ai/dsh-pwsh-sandbox:
// the model-facing PowerShell tool on Windows. On non-Windows hosts
// the plugin registers as a no-op (cordis.yml entries stay portable).
//
// The Plugin / LoaderName / init are defined in the per-platform
// executor files so build-tagged imports stay clean.
package pwsandbox

// LoaderName is the cordis.yml entry / loader.Register key.
const LoaderName = "pwsh-sandbox"
