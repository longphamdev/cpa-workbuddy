# Development guide

## Project commands

Use Go **1.27.1**, Git and a working C compiler with CGO enabled. Use MinGW GCC on Windows, GCC on Linux and Apple Clang on macOS. The project uses the `gcc` command for its standalone C loading probe.

```sh
go run ./cmd/project bootstrap
go run ./cmd/project quality
go run ./cmd/project build
go run ./cmd/project test
go run ./cmd/project package
```

- `bootstrap`: Install pinned versions of gopls and golangci-lint, configure the repository’s `.githooks/commit-msg` to enforce commit message validation, and prepare SHA256-verified license materials for packaging. The first run requires network access.
- `quality`: Run tools, version, format, modules, vet, lsp, lint, build and test in order. Checks do not modify source files. Warnings, info messages and hints also block completion. When none of `--message-file`, `--commit-range` or `--github-event` is specified, also validate messages for commits on the current branch not yet pushed to its upstream.
- `build`: Build the CGO shared library and generated header for the current OS and architecture in `out/bin/`.
- `test`: Build the shared library and run Go behavioral tests, project command tests and actual C ABI loading tests.
- `package`: Generate `out/dist/cpa-workbuddy_<VERSION>_<goos>_<goarch>.zip` and `.zip.sha256`. At release time, collect the six platform digests in `checksums.txt`.

Targeted checks and help:

```sh
go run ./cmd/project quality --stage lsp --stage lint
go run ./cmd/project --help
```

Project subprocesses write all caches, tools, temporary files and logs to `out/`. The first `go run` compiles before the project entry point starts. To isolate this step, first set GOCACHE, GOMODCACHE and GOTMPDIR to the absolute paths of `out/cache/go-build`, `out/cache/go-mod` and `out/tmp/go` respectively and create those directories.

## Code layout and contracts

| Location | Responsibility |
| --- | --- |
| `cmd/cpa-workbuddy/` | CGO shared library entry point, native exports and C buffer ownership |
| `internal/plugin/` | CPA ABI / JSON wire format, callbacks and dispatch |
| `internal/workbuddy/` | Login, account identity, models, refresh, Chat / Messages, protocol conversion, quota/check-in, timed scheduling and Control Panel |
| `cmd/project/` | Build, check, packaging and Git event orchestration |
| `VERSION`, `version.go` | Product version and embedding entry point |

The root `VERSION` is the sole source of the product version. The native ABI is 1 and the JSON schema is 10, both independent of the product version. The release tag must equal `v` followed by `VERSION`.

CPA loads the plugin. Networking and credential storage use host contracts. The persisted provider is `workbuddy` and the OAuth entry points are `workbuddy` / `workbuddy-ai`. Model prefixes default to `wb/` / `wb-ai/` (independently switchable via `cn_model_prefix` / `intl_model_prefix`). Leave AuthData.Prefix empty. Site, user and enterprise scope determine the full auth ID. The readable filename persists separately. Logging in again with the same identity reuses the name from the host record.

Model catalog contract: The plugin retains `ExecutorModelScope: "oauth"`. `model.static` returns an empty list. All runtime models come from each credential’s `model.for_auth`, so no static clients without credentials are registered. Starting with CPA `v8.1.19`, the host retains model registration candidates from before exclusions and host alias/prefix processing. `/v8/management/routing/model-definitions/:channel` combines candidates to show all discovered models. `oauth-excluded-models` matches full plugin-exposed IDs (including `wb/` or `wb-ai/` when prefixes are enabled) and supports the `*` wildcard. The v0 endpoints, `/v1/models` and scheduling still include only models remaining after exclusions.

CPA Manager handles credential storage, installation, refresh and one recovery attempt after a 401. The plugin also implements `QuotaProvider` (`quota.*`), a Management Key-protected plugin control API and a static Control Panel at `/panel` (the unauthenticated resource page serves only the static frontend; `mgmt.Middleware()` authenticates all business APIs). Before sending paid model requests to WorkBuddy, the execution path applies a local quota guard based on each credential’s remaining quota (`min_credit_threshold`, evaluated independently per account; below the threshold it returns model-level 429 `credit_below_threshold`; `quota_guard_ttl_seconds` controls cache lifetime; refresh failures allow requests by default). The plugin also maintains an internal automatic check-in scheduler whose lifecycle is managed by `Service.Close()`. Within each reference day’s ±3-hour window, it shuffles accounts and draws random times by slot, then runs them serially with a single timer. Each WorkBuddy day (UTC+8) has exactly one window, cut off 5 minutes from 00:00 UTC+8. `scheduler.json` records a check-in before it is sent; an automatic check-in is not sent if one is already recorded for that day.

Management errors are returned as ordinary responses with a JSON body (`error`, `message`, `status`), because CPA replaces a failed envelope with a fixed 502 text. A WorkBuddy 401 is sent as HTTP 502 so the panel does not mistake it for a refused Management Key.

## Tests and commits

Prefer the narrowest checks covering the changes. Run the full `quality` once before completion. CLI LSP checks cover all project-owned Go source. Focus new tests on consumer-visible behavior. Verify via the command line or in an isolated headless environment. Leave real browser logins to the user.

Quick check for staggered check-ins: `go test ./internal/workbuddy -run 'Test(ScheduledAccountSlots|SingleAccountCan|NextDailyWindow|AutomaticDailyActions|CNIntlCheckinAndQuotaRPC|IntlCheckin|CheckinDoesNotFabricate|Checkin401)' -count=1`. Tests use a virtual clock and CPA callback fixtures without contacting the real check-in service. They cover ±3-hour boundaries, the UTC+8 day change, spacing across accounts, accounts added during a window, disabling before submission, late successes and uncertain responses, rescheduling and restart protection for completed check-ins.

The first `go run ./cmd/project bootstrap` sets the repository’s Git hooks path to `.githooks`. Every subsequent `git commit` automatically runs `.githooks/commit-msg`. Commits that do not meet the message format are rejected. Remote CI still rechecks the entire PR commit history.

```sh
go run ./cmd/project quality
go run ./cmd/project commit-msg --commit-range BASE..HEAD
```

The quality gate only checks. It does not modify source files, commit, push or publish. One full `quality` run before committing is sufficient. After a push to GitHub, Actions reruns lint, test and commit message checks for that push across five platforms. These results are the official basis for release.

For nontrivial changes, perform a seven-dimension review after quality checks. Include findings in the handback. Keep detailed local logs in the ignored `out/` directory.

## CI and releases

CI runs lint and test on native Windows amd64, Linux amd64 / arm64 and macOS amd64 / arm64 runners. Each job verifies the actual GOOS / GOARCH, compiles the temporary libraries needed by tests and runs actual ABI loading tests. Checks run on PRs and pushes to main. CI can also run manually.

Keep the project’s own module cache directory writable to support cross-platform tests and temporary worktree cleanup. Go dependency manifests are still validated in read-only mode. `bootstrap` prepares pinned versions of the checking tools.

Release preparation:

1. Update the root `VERSION`. Write the corresponding notes in `.github/release-notes/` with filename `v<VERSION>.md` and first line `# v<VERSION>`.
2. Finish code, documentation and acceptance work and run local quality checks.
3. Once instructed to release, push the commits and a tag matching VERSION.
4. The tag workflow first runs lint and test on five platforms and validates commit messages from the previous release tag to the current tag. Only after all checks pass does it start release builds and packaging for all six platforms (the five tested ones plus Windows arm64, which is cross-compiled). Only after all builds succeed does it validate packages and digests, create a GitHub Release using the Release notes and upload artifacts.

GitHub Actions is authoritative for remote release workflow results. Platform logs are available in Actions before publication. Failed jobs must be fixed and rerun. The CLI first creates a draft and uploads attachments, publishing only after every upload succeeds. If an upload failure leaves a draft, confirm before deleting it, then rerun the release job. Do not overwrite published versions.

Packages include the shared library, generated header and native.h, VERSION, README, development guide, Release notes, project and dependency licenses, build-info.txt and checksums.sha256. Packaging uses an allowlist. Credentials, account data, logs, caches and test reference directories are excluded. Dependency licenses are generated from the modules actually linked. The bootstrap command downloads supplementary materials and verifies them against pinned digests.

## References and maintenance

- [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI): Plugin contracts, credential lifecycle and translator SDK.
- [CLIProxyAPI Management Center](https://github.com/router-for-me/Cli-Proxy-API-Management-Center): Official management page.
- Use local read-only source and tests as the WorkBuddy protocol reference. `_ref/` is ignored. Builds, tests, packaging and CI are all independent of it.

The [README](../README.md) centralizes feature, installation and usage instructions. The task record in the source repository retains initial release acceptance findings. Maintenance documentation describes the current implementation. Local logs preserve detailed exploration and historical test procedures.
