<div align="center">

# CPA WorkBuddy (`cpa-workbuddy`)

[![Downloads](https://img.shields.io/github/downloads/ygq-future/cpa-workbuddy/total)](https://github.com/ygq-future/cpa-workbuddy/releases)
[![Release](https://img.shields.io/github/v/release/ygq-future/cpa-workbuddy)](https://github.com/ygq-future/cpa-workbuddy/releases)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

**WorkBuddy plugin for CLIProxyAPI covering both China and International sites**

</div>

Sign in to WorkBuddy through the CPA management page to use your account’s models with OpenAI, Responses, Claude and Gemini clients. The plugin ID, shared library base name and CPA configuration key are all `cpa-workbuddy`.

## Navigation

- [Feature overview](#feature-overview)
- [Installation and configuration](#installation-and-configuration)
- [Login and usage](#login-and-usage)
- [Docker deployment](#docker-deployment)
- [FAQ](#faq)
- [Local build](#local-build)
- [License](#license)

## Feature overview

- **China and International login**: The management page offers two browser login options, “WorkBuddy China” and “WorkBuddy International”.
- **Multiple accounts and enterprise identities**: China, International, personal and enterprise identities are stored separately. Logging in again with the same identity updates the original record and preserves host management settings, including `proxy_url`.
- **Dynamic model discovery and configurable prefixes**: Fetch available models per account. China defaults to `wb/` and International to `wb-ai/`. Disable either prefix in configuration or the Control Panel. When a site’s prefix is off, CPA registers only the raw model IDs; use those raw IDs in requests.
- **Four client protocols**: OpenAI Chat Completions, OpenAI Responses, Claude Messages and Gemini support streaming and non-streaming responses.
- **Tools, images and reasoning**: Complete tool-call cycles, image input and reasoning / effort are supported, subject to the selected model and account permissions.
  Declared built-in tools that the selected route cannot carry are left out and the rest of the request continues; forcing such a tool through `tool_choice` (or Gemini's equivalent) returns HTTP 400. Built-in tools the selected route supports, such as Responses `web_search` on Claude models, pass through, and completed Responses `web_search_call` history records are omitted on Chat models while the following assistant reply is kept.
- **Automatic credential refresh and quota lookup**: Integrates with CPA storage, refresh, request recovery and the `QuotaProvider` quota API. Query personal plans, promotional reward packs and enterprise quota.
- **Quota protection**: Set a minimum remaining credit balance. Accounts below the threshold automatically skip requests for models that consume credits. Other accounts with sufficient quota take over. Free models are unaffected.
- **Daily check-in and Auto schedule**: Daily check-in earns China accounts +100 credits and International accounts Free 25 / Pro 50 / Pro+ 100 / Ultra 200 credits, credited immediately for International. Automatic runs are randomly staggered by account within ±3 hours of the daily reference time.
- **Dedicated Control Panel**: The embedded Control Panel at `/v0/resource/plugins/cpa-workbuddy/panel` shows credential status and remaining credit details and offers manual/batch check-in and model prefix switches.
- **Account import and export**: Select accounts in the Control Panel to export as JSON. Import shows a masked preview before writing. Later records overwrite earlier ones for the same site, UID and enterprise scope while preserving host-managed settings such as `proxy_url`.
- **Usage statistics**: Track token consumption for each streaming and non-streaming conversation, estimate credits using the model multiplier at the time of each request and summarize recent requests in the panel.

## Installation and configuration

Use the official [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) with native plugin and JSON schema 10 support. CPA `v8.1.19` or later is recommended so the management page’s OAuth model exclusion selector can show all discovered models. Use the official CPAMC management page.

### Install from the plugin store

1. Restart CPA, open the plugin store on the management page and search for **CPA WorkBuddy**.
2. Select Install. The store selects the release package for the running CPA platform and architecture, verifies the release digest, writes the shared library to `plugins/<goos>/<goarch>/cpa-workbuddy-v<version>.<extension>` and adds `cpa-workbuddy` to the configuration to enable it. Restart CPA as prompted for the change to take effect.
3. To update, reinstall from the store.

The store reads Release metadata via `api.github.com`, then downloads the ZIP and `checksums.txt` from GitHub Release. CPA’s network must allow these requests and redirects for asset downloads. On restricted networks, configure the CPA proxy or install manually.

### Manual installation

1. From [Releases](https://github.com/ygq-future/cpa-workbuddy/releases), download `cpa-workbuddy_<version>_<platform>_<architecture>.zip` matching **the platform and architecture running CPA**, along with `checksums.txt`.
2. Verify the ZIP against the corresponding SHA256 in `checksums.txt`. Extract it and place the shared library in CPA’s plugin directory without renaming it.

| CPA environment | Release package suffix | Example shared library installation path |
| --- | --- | --- |
| Windows x64 | `windows_amd64.zip` | `plugins/windows/amd64/cpa-workbuddy.dll` |
| Windows ARM64 | `windows_arm64.zip` | `plugins/windows/arm64/cpa-workbuddy.dll` |
| Linux x64 | `linux_amd64.zip` | `plugins/linux/amd64/cpa-workbuddy.so` |
| Linux ARM64 | `linux_arm64.zip` | `plugins/linux/arm64/cpa-workbuddy.so` |
| macOS Intel | `darwin_amd64.zip` | `plugins/darwin/amd64/cpa-workbuddy.dylib` |
| macOS Apple Silicon | `darwin_arm64.zip` | `plugins/darwin/arm64/cpa-workbuddy.dylib` |

### Enable the plugin

Enable the plugin in CPA’s configuration file:

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    cpa-workbuddy:
      enabled: true
      cn_model_prefix: true
      intl_model_prefix: true
      smart_model_aggregation: true
      round_robin: false
      exclude_auto_models: true
      block_paid_after_free: false
      auto_checkin_enabled: true
      auto_checkin_time: "09:00"
      min_credit_threshold: 0
      quota_guard_ttl_seconds: 300
```

- `cn_model_prefix` / `intl_model_prefix`: Control the returned China `wb/` and International `wb-ai/` model prefixes respectively (both default to `true`). When a site’s prefix is off, the model list and CPA registry contain only the raw model IDs; use those raw IDs in requests, since prefixed IDs are not registered by CPA and do not reach the plugin. With both off, models with the same name share scheduling across China and International accounts.
- `smart_model_aggregation`: Combine regional and free variants of a model under one clean model ID and prefer a free variant when routing (default `true`). When off, each variant keeps its own ID.
- `round_robin`: Opt-in WorkBuddy-only per-request round-robin scheduling (default `false`). When enabled, requests rotate across eligible accounts per request rather than sticking to one session account; global fill-first behavior is unchanged. The scheduler capability is registered separately at plugin registration, and enabling it may disable `host.affinity.lookup`. Restart CPA after changing this setting.
- `exclude_auto_models`: Hide WorkBuddy’s built-in routing models `auto`, `default-model` and `max-model` from the model list (default `true`).
- `block_paid_after_free`: Block charges for previously free models (default `false`). When enabled, the plugin tracks previously free models per account. If the same model later loses its free flag, the plugin blocks requests with model-level `429` (error code `paid_model_blocked`). It also blocks other enabled credentials sharing the same public model name, including identical names across sites when both prefixes are off. This prevents CPA from failing over on a 429 to a paid credential and falling back to a model with a paid multiplier. The panel overview banner and “Account models” mark blocked models. Click “Allow charges” to clear the flag for this transition and resume normal paid scheduling. If the model becomes free again and later loses that status, blocking resumes. When disabled, the plugin neither tracks nor blocks these transitions. This works with smart model aggregation and free-first routing. Requests route normally if the model is still free or a free variant exists.
- `min_credit_threshold` / `quota_guard_ttl_seconds`: Quota protection threshold and quota cache lifetime. The threshold defaults to `0` (off). With a positive threshold, each account checks its own remaining credits. Below the threshold, that account skips requests for models that consume credits (model-level `429` with `credit_below_threshold` indicating quota below the threshold). CPA routes to other accounts with sufficient quota. Free models, free variants on the same account and enterprise accounts without a quota cap are unaffected. The quota cache lifetime is `10`–`86400` seconds (default `300`). The cached balance is a snapshot, not decremented in real time per request. After expiry, the plugin queries that account’s quota again before the next paid model request. For frequent paid usage, allow extra headroom in the threshold or shorten the cache lifetime. If any part of the lookup fails, the balance is unknown, so the plugin allows the request and logs a warning.
- `auto_checkin_enabled` / `auto_checkin_time`: Enable daily automatic check-in and set the daily reference time (CPA host local time, 24-hour `HH:MM`). For example, `09:00` gives `06:00–12:00`. Each WorkBuddy day (UTC+8) gets exactly one window. A window that would come within 5 minutes of 00:00 UTC+8 is cut off there, so it can be shorter than six hours. Each day the scheduler shuffles enabled accounts, independently picks a random time within each account’s slot and runs them serially. No extra configuration is needed. It checks enabled accounts every 5 minutes during the window. New accounts use the remaining time without redrawing existing times. Missed windows are not made up. If an attempt fails before a check-in is sent, the scheduler retries it up to three times in the same window. The scheduler rechecks that the account is enabled before automatic submission. If a submission was sent but its outcome is unclear, it does not automatically retry with another credential in the same round or on the same WorkBuddy day (UTC+8). It records each check-in before sending it, so this also holds after a restart and after a manual check-in with an unclear outcome. If that record cannot be saved, automatic check-in does not send. You can still check in manually at any time.
- **Open the Control Panel**: Restart CPA, then select **WorkBuddy** in the management page’s plugin menu or visit `http://<CPA-address>/v0/resource/plugins/cpa-workbuddy/panel` directly. The panel automatically follows CPA’s theme and reads the Management Key from the current session. If you open it separately without signing in, enter the key manually in the dialog. View credentials and remaining credits, run manual/batch check-ins and edit configuration online, including the quota protection threshold and cache lifetime.
- **Local persistence**: Settings saved in the panel go to `data/cpa-workbuddy/config.json` and take precedence over CPA-provided YAML after restart. Usage statistics go to `data/cpa-workbuddy/usage.json`, retaining up to 500 request records from the last 7 days. A damaged usage file is kept as `usage.json.damaged-<time>` and a new one is started. The last automatic run and the day of each account’s last check-in go to `data/cpa-workbuddy/scheduler.json`. Paths are relative to CPA’s working directory. Override them with `CPA_WORKBUDDY_CONFIG_PATH`, `CPA_WORKBUDDY_USAGE_PATH` and `CPA_WORKBUDDY_SCHEDULER_PATH`. Delete the settings or usage file to restore host configuration or clear usage.

Restart CPA and confirm that `cpa-workbuddy` is loaded and enabled in the management page’s plugin list.
The plugin reuses CPA’s credential directory and management authentication. Configure the management key and client API key separately in CPA.

**Per-account proxy (`proxy_url`)**: Chat requests use CPA’s network stack, including the account’s `proxy_url`. For non-chat account operations—token refresh, model discovery, quota, check-in status and check-in—an account whose auth file sets `proxy_url` is sent by the plugin itself with a transport built from CPA’s public `sdk/proxyutil`. It supports `http`, `https`, `socks5`, `socks5h`, proxy credentials and CPA’s explicit `direct`/`none` setting. An invalid, unsupported or unreachable proxy returns an error and never falls back to a direct connection; proxy credentials are not included in the error. Accounts without `proxy_url` keep using CPA’s host HTTP callback. New-account login requests have no account yet and always use the CPA host callback. An account’s `proxy_url` is preserved across token refresh, credential saves, logging in again with the same identity and importing over the existing account.

## Login and usage

1. Open the CPA management page and go to OAuth login.
2. Choose **WorkBuddy China** or **WorkBuddy International** and open the generated login link.
3. Complete login, QR code scanning and required identity authorization in the browser. Wait for CPA to report success.
4. Confirm the account in the auth file list and open its model list to see available models.
5. Point your client’s API address and API key at CPA and select a model with the corresponding site prefix.

**Reasoning in OpenAI Chat Completions:** In a client such as Pi, set `thinking.type` to `"enabled"` to keep your explicit reasoning effort. If you omit the effort, the plugin adds the model’s default unless the token limit (`max_tokens` or `max_completion_tokens`) is 1024 or less. Set it to `"disabled"` to turn reasoning off. This returns HTTP 400 if the model does not support effort `none` or you also specify an effort other than `none`. The plugin accepts `budget_tokens` and `clear_thinking` but does not forward them. Claude Messages keeps its own `thinking` semantics.

For example, call an International model via OpenAI Chat Completions:

```sh
curl http://127.0.0.1:8317/v1/chat/completions \
  -H "Authorization: Bearer $CPA_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"wb-ai/hy4flash","messages":[{"role":"user","content":"Hello"}],"stream":false}'
```

Choose a model from your account’s actual model list. China models look like `wb/<model ID>` and International models like `wb-ai/<model ID>`. Login sessions last five minutes. Start again if the session expires.

## Account import and export

Restart CPA and open the **WorkBuddy** Control Panel on the management page. Select accounts in the account list to export. To import, choose a JSON file, review the masked preview and confirm which records to import. Both operations use UTF-8 JSON and leave WorkBuddy desktop auth files untouched.

The file can contain an array of accounts or a wrapper used by the reference implementation: `{"accounts":[...]}`, `{"data":[...]}` or `{"records":[...]}`. Each record has these core fields:

| Field | Required | Description |
| --- | --- | --- |
| `access_token` | Yes | Access token. Import skips records with an empty token |
| `refresh_token` | No | Refresh token |
| `uid` | Yes (current plugin) | WorkBuddy account UID |
| `nickname` / `email` | No | Display information for the masked preview |
| `domain` | Yes (current plugin) | `copilot.tencent.com`, `workbuddy.cn`/`codebuddy.cn` (China) or `workbuddy.ai`/`codebuddy.ai` (International). Falls back to `auth_raw.auth.domain` if absent |
| `expiresAt` | No | Epoch milliseconds. Export preserves millisecond precision |
| `refreshExpiresAt` | No | Epoch milliseconds |
| `auth_raw` | No | Raw identity block compatible with the reference implementation. Import uses it only to restore auxiliary fields such as enterprise identity |

Records with the same site, UID and enterprise scope represent the same account. Later records in a batch overwrite earlier ones. Existing accounts also have their tokens replaced but retain CPA host management metadata, including `proxy_url`. Records with an empty token, an invalid field or an unknown domain, and out-of-range indices, count as “skipped” and are not written to the credential store. A file that is not valid JSON fails as a whole with HTTP 400 and imports nothing. A file can contain accounts from both sites; each is imported to its own site. Import errors identify only a file location or field-related cause, never tokens.

Example:

```json
[
  {
    "access_token": "<access-token>",
    "refresh_token": "<refresh-token>",
    "uid": "100000000001",
    "nickname": "Account A",
    "domain": "copilot.tencent.com",
    "expiresAt": 1760000000000
  }
]
```

Export responses cover only explicitly selected accounts. Responses containing tokens use `Cache-Control: no-store`. Protect exported files like password backups, delete them promptly after transfer and never include them in Git, logs or issue reports. Import does not proactively refresh tokens. If tokens are invalid, sign in again or wait for the existing refresh process.

## Docker deployment

Mount the plugin directory into the container and make sure `plugins.dir` points to the directory inside the container. For example, add this to `volumes` in your existing Compose service:

```yaml
volumes:
  - ./plugins:/CLIProxyAPI/plugins:ro
```

For a Linux amd64 container, the host file is `./plugins/linux/amd64/cpa-workbuddy.so`. Set `dir: "/CLIProxyAPI/plugins"` in CPA’s configuration and enable both switches described above. Keep persistent volumes for CPA’s configuration and credential directories.

By default, plugin configuration and usage files go under `data/cpa-workbuddy/` in CPA’s working directory inside the container. To retain them across container recreation, mount that directory on a persistent volume or point `CPA_WORKBUDDY_CONFIG_PATH`, `CPA_WORKBUDDY_USAGE_PATH` and `CPA_WORKBUDDY_SCHEDULER_PATH` at mounted paths.

CPA runs inside the container. Complete browser login on your own computer. Choose the Linux package matching the container architecture. Linux release packages use glibc. Alpine / musl environments require artifacts built for the matching environment.

## FAQ

**Plugin not loaded?** Check the shared library’s platform, architecture, filename and directory. Confirm that `plugins.enabled` and `plugins.configs.cpa-workbuddy.enabled` are both `true`, then check CPA startup logs. If Windows reports a missing DLL, check the runtime libraries required by the build toolchain.

**Can’t find `cpa-workbuddy` in the plugin store?** Make sure CPA is up to date, has restarted and can reach the GitHub API. If the plugin appears but the installation download fails, check that your proxy allows GitHub Release assets and their redirects, or install manually.

**No login option?** Confirm that the plugin is enabled, update the official CPA and management page, then refresh.

**Model missing or request rejected?** Check the account’s model list, disabled status and model exclusion rules. With prefixes enabled, use the full ID including `wb/` or `wb-ai/`. With the site prefix disabled, use the raw model ID; CPA registers only raw IDs, so prefixed IDs do not reach the plugin. Upstream account permissions determine model availability and image, tool and reasoning capabilities.

**Excluded models marked “Not in list” on the management page?** Since CPA `v8.1.19`, the v8 management catalog retains all models discovered per credential before exclusions. The OAuth model exclusion selector can display and remove configured rules. Earlier CPA versions return only runtime models after exclusions, so the rules appear as missing from the list. Upgrade CPA and refresh the page to restore them. Exclusion rules match the full model ID exposed by the plugin (`wb/...` / `wb-ai/...` with prefixes enabled) and support the `*` wildcard. Runtime and `/v1/models` still include only models remaining after exclusions.

**Need to sign in again?** Restart login on the same site. Using the same identity updates the existing credential. For network failures, check CPA proxy settings first. Do not attach tokens, login links or complete credential files to issue reports.

## Local build

Prepare Go **1.27.1**, Git and a C compiler. Run from the repository root:

```sh
go run ./cmd/project bootstrap
go run ./cmd/project quality
go run ./cmd/project build
```

The shared library is in `out/bin/`. `go run ./cmd/project package` generates the current platform’s ZIP and SHA256. See the [development guide](docs/development.md) for development conventions and release procedures and [Release notes](.github/release-notes/v0.2.3.md) for version changes.

## License

This project uses the [MIT License](LICENSE). The `licenses/` directory in binary packages contains license notices for dependencies actually linked.

