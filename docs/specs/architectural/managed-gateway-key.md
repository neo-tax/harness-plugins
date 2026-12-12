---
id: managed-gateway-key
kind: architectural
owner:
  - Firas Abuzaid
created: 2026-12-12
updated: 2026-12-12
version: 1
affects:
  - cmd/neo-tax-agent/main.go
  - internal/enroll/enroll.go
  - deploy/claude-code/managedsettings_test.go
  - deploy/claude-code/README.md
---

# Managed gateway key

Governs the agent's side of a Managed gateway: the `gateway-key` command Claude Code runs as its `apiKeyHelper` to get the device's Gateway key, and the managed settings that point Claude Code at the gateway. The server's side (issuing keys, one per device, rate limits, revocation) is platform-new's `docs/specs/architectural/platform/managed-gateway.spec.md`, cited here as `managed-gateway`. The exchange itself is part of the wire contract, `session-event-wire-contract#gateway-key-exchange`.

## Requirements

### The command

- `gateway-key-command`(approved): The agent's `gateway-key` command prints the device's Gateway key alone on standard output. It prints the cached key while OpenRouter accepts it, and asks Neo.Tax for a new one only when none is cached or OpenRouter rejects the cached one, as `managed-gateway#key-not-stored` requires of the agent.
- `cached-key-checked-with-openrouter`(approved): The command checks a cached key by asking OpenRouter about it at `{base_url}/v1/key`, the base URL Neo.Tax issued it with. A 401 there means OpenRouter rejects the key; any other answer, or none, keeps the cached key, so an OpenRouter outage never makes a device churn keys.
- `key-cached-privately`(approved): The command caches the key and its base URL in the plugin data directory, readable by the engineer alone, and a new enrollment deletes the cache, since the key belongs to the device that fetched it.
- `refusals-reported`(approved): On any failure the command prints nothing on standard output and exits non-zero, with a reason on standard error and in the agent's log that carries no key. A device that is not enrolled or needs re-enrollment makes no request. A 401 from Neo.Tax marks the device as needing re-enrollment, as on `/v1/events`, and deletes the cache; a 403 means the organization's gateway is not on and changes nothing on the device; a 429 means the device has fetched too many keys this hour.
- `superseded-key-replaced`(approved): When Neo.Tax answers 409 because an overlapping request on the same device was issued a newer key, the command waits briefly for that request to cache its key and prints it.
- `stable-helper-path-for-gateway-key`(approved): The command runs through the same stable path as `otel-headers` (`claude-code-telemetry-export#stable-helper-path`), so `apiKeyHelper` survives plugin updates.

### Managed settings

- `managed-settings-gateway`(approved): `deploy/claude-code/managed-settings.gateway.json` is the managed settings for an organization whose Managed gateway is on: everything `managed-settings.json` sets, plus `apiKeyHelper` set to the agent's `gateway-key` command on the stable path and `ANTHROPIC_BASE_URL` set to OpenRouter's Anthropic-compatible base URL, `https://openrouter.ai/api`.
- `mdm-honors-gateway-settings`(approved): Claude Code honors `apiKeyHelper` and `ANTHROPIC_BASE_URL` together when both come from MDM-managed settings, since it ignores server-managed settings once the base URL points at a custom gateway.

### Local testing

- `fake-ingest-issues-gateway-keys`(approved): The fake ingest server issues Gateway keys at `/v1/gateway-key` under a live device key, with faults for each refusal above, and answers OpenRouter's key check for the keys it issued at the base URL it returns, so the command runs end to end against it.

## Design Notes

Claude Code runs `apiKeyHelper` at startup and again when a call is refused with a 401, and the helper is not told why it ran. So the command cannot trust that a run means the key was rejected: a new key on every run would make each Claude Code start churn a key at OpenRouter, and `managed-gateway#key-fetch-rate-limited` would soon refuse them. Asking OpenRouter about the cached key is one cheap call that tells a rejected key from a working one, and treating anything but a 401 as "keep it" means an OpenRouter outage costs nothing extra.

A 403 from Neo.Tax here is not the device key being refused, unlike on `/v1/events`: the device is live, and its organization's gateway is off. Marking the device for re-enrollment would stop its session events for no reason.

Two Claude Code sessions starting at once on a device with no cached key both ask for one. Neo.Tax keeps one key per device (`managed-gateway#one-key-per-device`) and answers the older request with 409, so that request's key is already deleted at OpenRouter; the command waits for the newer request to cache its key rather than failing the session's start.

The gateway settings are a superset of the telemetry settings, not a second file to layer on, because a machine takes one managed settings file.

## Open Questions

- Whether Claude Code honors `apiKeyHelper` together with `ANTHROPIC_BASE_URL` from MDM-managed settings (`mdm-honors-gateway-settings`); it must be checked by hand against a real Managed gateway, as `claude-code-telemetry-export#device-bound-telemetry` was.
