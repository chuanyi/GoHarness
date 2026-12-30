# Security and responsible reporting

## Before connecting

Use trusted providers and check the full endpoint, proxy and redirect destination. Recheck credentials when changing endpoints. Prompts, project instructions, source fragments, file paths and tool output may reach the provider. Even a connection test can send a request and incur charges. Keep secrets out of prompts and sample projects.

Use a low-privilege account and a disposable checkout for unfamiliar code. Inspect file targets, diffs, commands, working directories and network access before approving. Approval depends on the selected mode. Automatic acceptance can permit writes and shell commands without another prompt. Treat project configuration, tools and MCP servers as executable inputs. Keep local services on trusted interfaces.

Managed credentials are **plaintext** in `.credentials.yaml` under `GOHARNESS_HOME` (default user profile’s `.go-harness`). Restrict access and exclude it from source control and shared backups. The process environment takes precedence, followed by the managed file, launch-directory `.env` and data-directory `.env`. Rotate any exposed keys.

## Report safely

For ordinary bugs include the version or commit, OS and architecture, launch mode, minimal synthetic reproduction, expected result and a redacted error. Replace names, paths, endpoints, query strings, headers, identifiers and source content with placeholders. Check screenshots and old logs manually. Never publish a raw session, environment dump, credential file or full log.

For a suspected vulnerability, request a private contact from the maintainers without posting exploit details or sensitive data. No dedicated reporting address is listed yet. Wait for a verified private channel before sharing a minimal reproduction, affected versions and impact. If endpoint protection blocks a build, retain the detection name, time and file hash for private review. Leave protection enabled.
