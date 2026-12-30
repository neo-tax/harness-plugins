# Harness plugins

The code that runs on an engineer's machine to observe AI coding sessions and report their metadata to Neo.Tax. One shared agent, one wire contract, a thin adapter per coding harness.

## Language

**Harness**: A coding-agent product that runs sessions on an engineer's machine or in the cloud (Claude Code, Gemini CLI, Codex, Cursor, OpenCode). _Avoid_: tool, IDE, client

**Agent**: The single shared binary (`neo-tax-agent`) that every adapter execs; it owns everything a harness does not. _Avoid_: core, daemon, CLI

**Adapter**: The per-harness packaging and mapping that turns one harness's hook payloads and transcripts into normalized session events. _Avoid_: plugin (that word names the installable unit a harness sees), integration

**Plugin**: The installable unit a harness installs, named `neo-tax` on every harness; it bundles the agent, one adapter, and that harness's hook registrations.

**Hook**: A harness-defined lifecycle point at which the harness execs a command and hands it a JSON payload.

**Session**: One conversation an engineer has with a harness, identified by the harness's own session id.

**Thread**: Codex's own unit of conversation, with its own thread id and rollout. A session is its root thread; a subagent (Codex's `guardian` auto-reviewer, a spawned agent) runs as another thread that names the root thread as its session. _Avoid_: conversation, chat

**Rollout**: Codex's transcript of one thread, a JSONL file under `$CODEX_HOME/sessions/YYYY/MM/DD/`, compressed to `.jsonl.zst` once it has been idle for a week. _Avoid_: log, history file

**Managed hook**: A hook an admin deploys through the harness's managed configuration (for Codex, `requirements.toml` or `/etc/codex/hooks.json`) rather than through a plugin, so it runs without the engineer trusting or installing anything. _Avoid_: system hook, MDM hook

**Session event**: A normalized record the agent emits about a session (opened, turn, PR linked, closed), carrying only the device id and non-personal session metadata. _Avoid_: event, usage record, telemetry

**Turn**: One API call's assistant response within a session; the unit at which usage is reported. A session event identifies it by the harness's message id, and the server joins it with telemetry on its call ids. A turn produced by a subagent belongs to the parent session and carries the subagent's id. A turn that arrived as a session event is a plugin turn; one that arrived only as telemetry is a telemetry-only turn. _Avoid_: request, response, step

**PR link**: A pull request a session touched, as the harness records it: opened, pushed to, or viewed from the session. A session links each pull request once, and one pull request can be linked to many sessions. _Avoid_: PR opened, PR event

**Fork**: A new session a harness starts from an existing one, whose transcript begins with copies of the parent session's lines. The parent's turns and PR links stay the parent's. _Avoid_: branch (a git term here), clone

**Subagent**: A child agent a harness spawns inside a session, with its own transcript and message ids but no session of its own. _Avoid_: sidechain, child session, sub-session

**Usage**: The token counts and pricing attributes of one turn (input, output, cache write by TTL, cache read, service tier, speed), with a source of payload, transcript, or unknown. _Avoid_: cost, spend (those are dollars, computed server-side)

**Speed**: Whether a call ran in a vendor's fast mode, which is the same model at a higher price per token, or at standard speed. It is chosen per call, since fast mode falls back to standard speed when rate-limited, so it is part of a turn's usage rather than of its model. _Avoid_: tier (service tier is a separate attribute), priority

**Side usage**: The usage of a session's model calls that produced no turn of their own (in Claude Code: the session title, the recap after time away, compaction's summary), reported per model on `session.closed` as the harness's session totals less every turn. _Avoid_: overhead, hidden usage, background usage

**Session totals**: The per-model token counts a harness records for a whole session, side calls and subagents included; Claude Code writes them as `cost-state` lines.

**Device**: One harness installation on one machine for one engineer, identified by a device id minted at enrollment.

**Device key**: The credential a device holds after enrollment; it carries the engineer's confirmed email and authorizes session ingest and the device's telemetry credential and Gateway key exchanges. _Avoid_: API key, token, machine key

**Enrollment**: The one-time exchange in which a device presents an enrollment token, the engineer confirms their email, and the device receives its device key. _Avoid_: login, registration, pairing

**Enrollment token**: A short-lived token an admin mints and circulates so that devices can enroll; it can do nothing but enroll.

**Telemetry**: The OpenTelemetry logs, metrics, and traces a source sends straight to Neo.Tax's OTLP endpoint without passing through the agent, such as a harness's own export or a gateway's; Claude Code reports each API call as a `claude_code.api_request` record, and Office Agents as an `agent.stream` span. _Avoid_: session event (that is the agent's), OTel data

**Exporter**: The OpenTelemetry component in a harness, gateway, or collector that sends telemetry over OTLP, configured by environment variables or managed settings rather than by the agent. _Avoid_: agent (that is Neo.Tax's binary), shipper

**Gateway**: A proxy between a harness and the model provider that relays API calls and can export telemetry of its own about them (Kong's AI Gateway, OpenRouter). _Avoid_: router, LLM proxy

**Source**: One kind of sender to the OTLP endpoint (Claude Code's own export, including Cowork's, which runs Claude Code; Office Agents' export; a gateway; or a customer's OpenTelemetry Collector), with its own mapping and its own ingest keys. _Avoid_: provider (that is the model provider), integration

**Mapping**: A source's rules for turning its telemetry's attribute names into the session record; the attributes a mapping names are the only ones the OTLP endpoint keeps. _Avoid_: parser (that is the adapter's, for transcripts), schema

**Join**: The server's matching of a plugin turn and a telemetry record of the same API call into one turn, per organization on a shared call id. It is not a session event's idempotency key, which is per device on `message_id` and only decides whether an event is new. _Avoid_: merge, dedup

**Call id**: The model provider's own id for one API call, the same on every path that saw the call: the response id (Anthropic's `msg_…`; the session event's `message_id`; OTLP's `gen_ai.response.id`) or the request id (`req_…`). _Avoid_: trace id, span id, generation id

**Ingest key**: The organization-level credential a source's exporter presents to the OTLP endpoint; it authorizes OTLP ingest only and identifies no device or engineer. _Avoid_: device key, API key, OTLP token

**Telemetry credential**: From v1.0, the short-lived credential the agent obtains with the device key and hands to Claude Code's telemetry exporter through `otelHeadersHelper`, so telemetry is attributed to that device. _Avoid_: OTEL token, device token

**Managed gateway**: An OpenRouter organization Neo.Tax runs for a customer, through which that customer's harnesses call models; Neo.Tax issues its keys and sets its spending limits. _Avoid_: proxy, OpenRouter account

**Gateway key**: The key a device holds for calling models through its organization's Managed gateway, issued by Neo.Tax to the device and kept only on the device; the agent hands it to Claude Code through `apiKeyHelper`. _Avoid_: API key, OpenRouter key, device key

**Wire contract**: The JSON Schema definitions of every request and response between the agent and Neo.Tax, owned by this repo and versioned by `contract_version`. _Avoid_: API, protocol, payload format

**Cursor**: The agent's record, per transcript, of how far it has read and the last message it emitted, so each hook reads only the new tail; a session's main-transcript cursor also records which PR links it has sent.

**Dead letter**: A session event the server rejected for schema reasons, set aside on disk with the server's reason instead of being retried.

**Backfill**: A run of the agent that emits events for every transcript on disk it has not already read, newest first; it pauses when ingest stays unavailable and the next run resumes where it stopped, and with `--restart` it resets every cursor and reads them all. _Avoid_: import, sync, replay

**Launcher**: The script a plugin ships in place of the agent binary; it finds or downloads the agent for the plugin's version and execs it. _Avoid_: wrapper, shim

**Fixture**: A transcript, anonymized from a real one or written by hand (synthetic), paired with the exact event stream the parser must produce from it.

**Fake ingest**: The shipped stand-in server that accepts the wire contract, validates it, and records what it receives, for tests, dogfooding, and security review; it also accepts OTLP/JSON telemetry and records it unfiltered.

**Contributor**: Neo.Tax's server-side record of one engineer, to which a device's confirmed email and a telemetry record's `user.email` are resolved. _Avoid_: user, member

## Relationships

- A **Plugin** bundles exactly one **Adapter** and the **Agent**.
- An **Adapter** targets exactly one **Harness**.
- A **Hook** belongs to one **Harness** and execs the **Agent** through the **Adapter**'s registration.
- A **Device** holds exactly one **Device key**, obtained through one **Enrollment**.
- A **Device key** identifies exactly one engineer; a **Session event** identifies its **Device**, never the engineer directly.
- A **Session** produces one or more **Session events**.
- A **Turn** can arrive as a **Session event**, as **Telemetry**, or both; the server joins them on a shared **Call id**: the response id first where both records carry one, else the request id, which is the only call id Claude Code's telemetry carries.
- An **Ingest key** belongs to one organization, never to a **Device**.

## Example dialogue

> **Dev:** "Does the Codex plugin need its own queue?" **Domain expert:** "No. The queue is the **Agent**'s. The Codex **Adapter** only maps Codex's **Hook** payloads and transcript into session events; everything after that is shared."

## Flagged ambiguities

- "plugin" was used for both the installable unit and the per-harness code—resolved: the installable unit is a **Plugin**; the per-harness code is an **Adapter**.
