# WorkBuddy initial release acceptance

Status: completed

The user confirmed that real browser logins and requests worked for both China and International accounts and accepted the initial delivery. The release acceptance findings follow. Five native runners in the release workflow check, build and package the platform artifacts.

## Feature slices

- [x] 01 Native plugin loading and read-only status API.
- [x] 02 China and International browser login and credential recovery.
- [x] 03 Multiple accounts and personal and enterprise identity management.
- [x] 04 Per-account model discovery and site isolation.
- [x] 05 Chat text, streaming, non-streaming and multi-turn conversations on both sites.
- [x] 06 Credential refresh rotation and request recovery.
- [x] 07 Recovery from authentication expiry by logging in again with the same identity.
- [x] 08 Complete Chat tool-call cycle.
- [x] 09 Image input, reasoning and effort.
- [x] 10 Native Claude Messages routing for China.
- [x] 11 Interoperability across OpenAI Chat, Responses, Claude and Gemini client protocols.
- [x] 12 Bounded compatibility corrections, error mapping and resource lifecycles.
- [x] 13 Official management page, container persistence and real-world acceptance on both sites.
- [x] 14 Five-platform build process, distribution packages, checksums and license notices.

## Release acceptance

- [x] The user tested and confirmed login, saving, listing and requests for China and International.
- [x] Behavioral tests and host acceptance checks cover models, tools, images, reasoning, refresh and failure boundaries. The user accepted the initial feature scope.
- [x] Account cards and model dialogs use readable names while preserving full auth IDs and management settings. Records are restored after container restarts.
- [x] Local native builds and host loading completed on Windows amd64 and Linux amd64. Release of the five platform artifacts requires successful corresponding GitHub Actions jobs.
- [x] The README, development guide and Release notes reflect current installation, usage and release procedures.
- [x] Release packages use an allowlist, include version information, digests and dependency licenses, and exclude credentials, logs, caches and reference directories.
- [x] The delivery process includes the local quality gate, LSP, index sync and seven-dimension review.
- [x] Preparations for a local commit are complete. Push and release await user instructions.

## Basis for acceptance

Real China and International logins and requests are based on the user’s test feedback for this release. The user accepted the remaining initial features based on existing automated tests and actual host checks. This record does not count real-account combinations that were not individually exercised as additional tests. GitHub Actions records remote workflow successes when the workflows actually run.

See the [README](../../README.md) for usage and the [development guide](../development.md) for maintenance. Detailed local verification logs remain in the ignored `out/` directory and are not part of the release package.

