---
id: managed-gateway-key
kind: architectural
owner:
  - Firas Abuzaid
created: 2026-12-12
updated: 2026-12-29
version: 5
affects:
  - internal/gateway/*.go
  - internal/allowlist/statement.go
  - PRIVACY.md
  - README.md
  - cmd/neo-tax-agent/main.go
  - cmd/neo-tax-agent/main_test.go
  - internal/fakeingest/gateway.go
  - internal/fakeingest/server.go
  - internal/ingest/client.go
  - deploy/claude-code/managed-settings.gateway.json
  - e2e/launcher_test.go
  - e2e/launcher_windows_test.go
  - internal/enroll/enroll.go
  - deploy/claude-code/managedsettings_test.go
  - deploy/claude-code/README.md
---

# Managed gateway key

Governs the agent's side of a Managed gateway: the `gateway-key` command Claude Code runs as its `apiKeyHelper` to get the device's Gateway key, and the managed settings that point Claude Code at the gateway. The server's side (issuing keys, one per device, rate limits, revocation) is platform-new's `docs/specs/architectural/platform/managed-gateway.spec.md`, cited here as `managed-gateway`. The exchange itself is part of the wire contract, `session-event-wire-contract#gateway-key-exchange`.

## Requirements

### The command

- `gateway-key-command`(tested): The agent's `gateway-key` command prints the device's Gateway key alone on standard output. It prints the cached key while OpenRouter accepts it, and asks Neo.Tax for a new one only when none is cached or OpenRouter rejects the cached one, as `managed-gateway#key-not-stored` requires of the agent.
  - status-reason: `neo-tax-agent gateway-key` in cmd/neo-tax-agent/main.go over internal/gateway/key.go; TestNoCachedKeyFetchesAndCachesOne, TestCachedKeyOpenRouterAcceptsIsReused, and TestCachedKeyOpenRouterRejectsIsReplaced in internal/gateway/key_test.go and TestGatewayKeyCommand in cmd/neo-tax-agent/main_test.go, against the fake ingest server
- `cached-key-checked-with-openrouter`(tested): The command checks a cached key by asking OpenRouter about it at `{base_url}/v1/key`, the base URL Neo.Tax issued it with. A 401 there means OpenRouter rejects the key; any other answer, or none, keeps the cached key, so an OpenRouter outage never makes a device churn keys.
  - status-reason: `rejectedByOpenRouter` in internal/gateway/key.go; TestCachedKeyOpenRouterRejectsIsReplaced and TestUnreachableOpenRouterKeepsCachedKey. That OpenRouter answers 401 at `/api/v1/key` for a deleted key is taken from its API reference and not yet checked against OpenRouter
- `key-cached-privately`(tested): The command caches the key and its base URL in the plugin data directory, readable by the engineer alone, and a new enrollment deletes the cache, since the key belongs to the device that fetched it. Claude Code enrollment shares the Gateway key lock so an in-flight request for the previous device cannot overwrite the new device's state.
  - status-reason: internal/gateway/key.go writes `gateway-key.json` mode 0600 by rename, and `enroll.Login` deletes it; TestNoCachedKeyFetchesAndCachesOne, TestLoginDeletesCache, and TestClaudeCodeEnrollmentWaitsForGatewayKeyLock
- `refusals-reported`(tested): On any failure the command prints nothing on standard output and exits non-zero, with a reason on standard error and in the agent's log that carries no key. A device that is not enrolled or needs re-enrollment makes no request. A 401 from Neo.Tax marks the device as needing re-enrollment, as on `/v1/events`, and deletes the cache; a 403 means the organization's gateway is not on and changes nothing on the device; a 429 means the device has fetched too many keys this hour.
  - status-reason: `Key` in internal/gateway/key.go and `gatewayKeyFailure` in cmd/neo-tax-agent/main.go; TestNotEnrolledMakesNoRequest, TestNeedsEnrollmentMakesNoRequest, TestGatewayKeyRechecksEnrollmentAfterWaitingForLock, TestRefusedDeviceKeyFlagsReenrollmentAndDeletesCache, TestGatewayOffLeavesTheDeviceEnrolled, TestRateLimitedAndServerErrorsFail, and TestGatewayKeyCommand, which also checks the key never reaches agent.log
- `terminal-enrollment`(tested): When a device is missing an enrollment or must enroll again, the command shows how to run the agent's `login` command in a terminal. Terminal enrollment works without a model call.
  - status-reason: `gatewayKey` uses `terminalCommand` in cmd/neo-tax-agent/main.go; TestGatewayKeyCommand covers the terminal command on missing enrollment, a rejected device key, and a device flagged for re-enrollment
- `one-fetch-at-a-time`(tested): Runs of the command on one device take turns from reading the cache to saving a new key, so a run that starts while another is fetching prints the key that one caches instead of fetching a key of its own, which would make Neo.Tax delete the first.
  - status-reason: a file lock, `gateway-key.lock` in the plugin data directory, in internal/gateway/key.go; TestConcurrentRunsShareOneFetch
- `superseded-key-replaced`(tested): When Neo.Tax answers 409, which `one-fetch-at-a-time` makes rare, because an overlapping request on the same device was issued a newer key, the command waits briefly for that request to cache its key and prints it.
  - status-reason: `awaitNewerKey` in internal/gateway/key.go looks for a different cached key ten times, 300ms apart; TestSupersededRequestUsesTheNewerCachedKey and TestSupersededRequestWithNoNewerKeyFails
- `stable-helper-path-for-gateway-key`(tested): The command runs through the same stable path as `otel-headers` (`claude-code-telemetry-export#stable-helper-path`), so `apiKeyHelper` survives plugin updates. It takes the data directory from `--data-dir`, then `NEO_TAX_DATA_DIR`, then the installed binary's location, then `CLAUDE_PLUGIN_DATA`. The installed location takes precedence over an inherited directory from another plugin.
  - status-reason: TestOtelHeadersThroughStableLink in e2e/launcher_test.go runs gateway-key through the link with another plugin's `CLAUDE_PLUGIN_DATA`, TestWindowsLauncherShimServesCredentialHelpers covers gateway-key through the Windows shim, and TestGatewaySettingsAddTheGatewayToTheTelemetrySettings checks the helper path

### Managed settings

- `managed-settings-gateway`(tested): `deploy/claude-code/managed-settings.gateway.json` is the managed settings for an organization whose Managed gateway is on: everything `managed-settings.json` sets, plus `apiKeyHelper` set to the agent's `gateway-key` command on the stable path, `ANTHROPIC_BASE_URL` set to OpenRouter's Anthropic-compatible base URL, `https://openrouter.ai/api`, and `ANTHROPIC_API_KEY` and `ANTHROPIC_AUTH_TOKEN` set empty, since Claude Code prefers either over `apiKeyHelper` and would send an engineer's own Anthropic credential to OpenRouter.
  - status-reason: deploy/claude-code/managed-settings.gateway.json, checked by TestGatewaySettingsAddTheGatewayToTheTelemetrySettings; deploy/claude-code/README.md says to deliver it through device management and gives the Windows value and the rollout order for the installation keys, stable helper, and enrollment
- `mdm-honors-gateway-settings`(approved): Claude Code honors `apiKeyHelper` and `ANTHROPIC_BASE_URL` together when both come from MDM-managed settings, since it ignores server-managed settings once the base URL points at a custom gateway.

- `privacy-statement-covers-gateway`(built): The published privacy statement describes how Claude Code sends model requests through the Managed gateway, independent of plugin reporting and telemetry export. It describes the account administrator's access to OpenRouter usage metadata and any content stored when input and output logging is enabled.
  - status-reason: the Managed gateway section in internal/allowlist/statement.go generates the release text in PRIVACY.md, and README.md links to it; the statement's regeneration test checks the published text matches its source

### Local testing

- `fake-ingest-issues-gateway-keys`(tested): The fake ingest server issues Gateway keys at `/v1/gateway-key` under a live device key, with faults for each refusal above, and answers OpenRouter's key check for the keys it issued at the base URL it returns, so the command runs end to end against it.
  - status-reason: internal/fakeingest/gateway.go, with the `conflict` and `rate_limited` faults; exercised by every test in internal/gateway/key_test.go

## Design Notes

Claude Code runs `apiKeyHelper` for the initial key, after the cache expires (five minutes by default, configurable with `CLAUDE_CODE_API_KEY_HELPER_TTL_MS`), and after an authentication refusal (401 or 403) when the helper supplies the credential. The helper receives no reason for the invocation. [Claude Code settings reference](https://code.claude.com/docs/en/settings-reference#apikeyhelper).

Startup and periodic refresh each check the cached key with one OpenRouter request. Requesting a new key on every run would quickly hit Neo.Tax's rate limit (`managed-gateway#key-fetch-rate-limited`). The command requests a replacement only when OpenRouter returns 401, so an outage does not rotate keys.

A 403 from Neo.Tax here is not the device key being refused, unlike on `/v1/events`: the device is live, and its organization's gateway is off. Marking the device for re-enrollment would stop its session events for no reason.

Two Claude Code sessions starting at once on a device with no cached key would both ask for one, and Neo.Tax keeps one key per device (`managed-gateway#one-key-per-device`), deleting the first. So runs take turns under a file lock, and the second reads the key the first cached. Neo.Tax's 409 for the older of two overlapping requests remains a backstop: that request's key is already deleted at OpenRouter, so the command waits for the newer request to cache its key rather than failing the session's start.

The gateway settings are a superset of the telemetry settings, not a second file to layer on, because a machine takes one managed settings file.

## Open Questions

- Whether Claude Code honors `apiKeyHelper` together with `ANTHROPIC_BASE_URL` from MDM-managed settings (`mdm-honors-gateway-settings`), and whether the managed empty `ANTHROPIC_API_KEY` and `ANTHROPIC_AUTH_TOKEN` override ones the engineer exports in their shell; both must be checked by hand against a real Managed gateway, as `claude-code-telemetry-export#device-bound-telemetry` was.
