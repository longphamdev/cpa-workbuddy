# AGENTS.md

cpa-workbuddy is a Go/CGO shared library plugin for CLIProxyAPI WorkBuddy. The root `VERSION` is the sole source of the application version. The native ABI and JSON schema have independent versions.

## Project entry points

- Build: `go run ./cmd/project build`
- Test: `go run ./cmd/project test`
- Full quality gate: `go run ./cmd/project quality`
- Local distribution package: `go run ./cmd/project package`
- See `docs/development.md` for exact tool installation and single-stage check commands. The quality gate only checks; install tools separately.
- CPA loads the plugin. It has no independent service process lifecycle.

## Scope and sources

- Start with `README.md` for features, installation and usage. See `docs/development.md` for development and release procedures and `.github/release-notes/v<VERSION>.md` for release notes.
- Initial release tasks and acceptance findings: `docs/tasks/workbuddy-plugin.md`. Keep detailed verification logs in the ignored `out/` directory and include the seven-dimension review report in the handback.
- Use original source and tests at a pinned commit as the WorkBuddy protocol reference. `_ref/` is an ignored, read-only local reference copy. It plays no part in builds, tests, CI or packaging.
- Maintain the current contract based on actual code, tests and user acceptance. Mark inferences with `[INFERENCE]`. Record the scope accepted by the user separately from the agent’s actual test results.
- Use a single provider, `workbuddy`, with `wb/*` and `wb-ai/*` models for the two sites respectively. Leave `AuthData.Prefix` empty. Preserve site, user and enterprise scope throughout authentication, caching and scheduling.
- Keep capability claims consistent with the implementation. Implement feature changes in verifiable slices.

## Directory and engineering constraints

- The only root Markdown files are `README.md` and `AGENTS.md`. Keep development documentation in `docs/` and release notes in `.github/release-notes/`. Leave upstream documentation in place in source snapshots.
- Put all build output, tool installations, caches, temporary test files, coverage data, logs and exploratory materials in the ignored `out/` directory. Do not generate `dist/`, `build/`, `target/` or `bin/` at the root or in subpackages.
- `cmd/cpa-workbuddy/` is the native entry point. Business logic and protocol boundaries belong in `internal/`. `cmd/project/` orchestrates builds, quality checks and Git events using the Go standard library.
- Do not access the user’s auth directory directly. Use CPA host contracts for credential storage and for networking, with one exception: non-chat account requests (token refresh, model discovery, quota, check-in status and check-in) for an account with a non-empty `proxy_url` are sent by the plugin using a transport from CPA’s public `sdk/proxyutil`. They must never fall back to a direct connection when the proxy is invalid, unsupported or unreachable. Chat still goes through the host and rejects an invalid `proxy_url` before calling it; new-account login requests and accounts without `proxy_url` keep using host callbacks. Every C buffer, callback, stream and close operation must have a clear owner.
- Do not swallow errors, fabricate success, add static analysis suppressions or use `--no-verify`. New tests should check consumer-visible behavior and genuine boundaries of uncertainty.
- Prefer Go, the project’s current language, for project code, build tools and automation. Adding a runtime or package manager requires a real need and explicit user confirmation.
- Verify only via the command line or in an isolated headless environment. Do not operate the foreground desktop or open a visible browser. Leave real logins to the user.

## Search

- Prefer LSP for definitions, references and refactoring. Use `rg` when LSP is unavailable. Read known files directly at the relevant locations.

## Completion gates

- During iteration, run the narrowest checks covering the changes. Run the full `go run ./cmd/project quality` once on the final working tree. On failure, fix the failing stage first, then rerun the full gate.
- CLI LSP warnings, info messages and hints block completion just like compilation and static analysis errors. Record local and CI platform results separately.
- For nontrivial code changes, after the quality gate passes, explicitly read and perform the `post-impl` seven-dimension review. If public protocols or lifecycles are involved, perform `code-review` first. Rerun affected checks after fixes.
- Close out acceptance based on actual evidence or the scope explicitly accepted by the user. Use actual workflow runs for remote CI results.
- Leave all changes in the working tree. Commit, push or publish only when explicitly requested by the user.
