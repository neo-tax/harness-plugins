---
id: codex-adapter
kind: architectural
owner:
  - Firas Abuzaid
created: 2026-12-12
updated: 2026-12-14
version: 6
affects:
  - CONTEXT.md
  - internal/adapter/*.go
  - internal/adapter/codex/*.go
  - internal/adapter/codex/testdata/fixtures/**
  - internal/cursor/cursor.go
  - cmd/anonymize-transcript/main.go
  - cmd/neo-tax-agent/main.go
  - e2e/codex_test.go
  - e2e/codex_plugin_test.go
  - deploy/codex/**
  - plugins/codex/**
  - plugins/claude-code/bin/neo-tax-agent
  - .agents/plugins/marketplace.json
  - internal/release/release.go
  - README.md
---

# Codex adapter

Governs how the Codex adapter turns Codex's hook payloads and rollouts into session events, how it finds a session's subagent rollouts, and how the adapter is packaged for an engineer who installs it and for a fleet whose admin deploys it. It covers the Codex CLI (`codex`, `codex exec`) and the Codex Desktop app, which run the same hooks and write the same rollouts. Codex cloud runs no local hooks and is out of scope.

Researched against Codex 0.177.3's source (`openai/codex` at `rust-v0.177.3`) and against 1,467 rollouts written by Codex 0.147 through 0.172 on one engineer's machine.

## Requirements

### Hooks

- `hook-set`(tested): The adapter registers exactly the `SessionStart`, `Stop`, and `SessionEnd` hooks.
- `hook-command-shape`(tested): Each hook execs the agent as `neo-tax-agent hook --harness codex <hook name>`, with Codex's JSON payload on standard input.
- `hooks-hand-off`(tested): Every hook is registered synchronously and returns at once. It reduces the payload to the fields the adapter reads, starts a detached agent process that reads, queues, and flushes, hands it the reduced payload, and exits 0. It prints nothing to standard output except the enrollment reminder (`enrollment-without-plugin`).
- `payload-reduced-before-handoff`(tested): The detached process receives only `session_id`, `transcript_path`, `cwd`, `source`, and `reason`; fields that carry model output, such as `last_assistant_message`, are dropped before anything leaves the hook's own process.
- `opened-on-session-start`(tested): `SessionStart` produces one `session.opened` whose `source` is the payload's `source` as reported (`startup`, `resume`, `clear`, `compact`, or `fork`), whose `entrypoint` is the rollout's `originator` (for example `codex_exec`, `codex-tui`, or `Codex Desktop`), and whose `repo`, `branch`, and `head_sha` come from the payload's working directory at hook time.
- `turns-from-rollout-tail`(tested): On `Stop` and `SessionEnd`, the adapter reads the session's rollout from its stored cursor to the end and emits one `session.turn` per turn not yet emitted.
- `closed-on-session-end`(tested): `SessionEnd` produces one `session.closed` with the payload's `reason` and `side_usage` null.
- `no-rollout-no-events`(tested): A hook whose payload has no `transcript_path` (an ephemeral thread) emits nothing: such a thread can never have turns, and Codex Desktop starts one beside each real session, so sending its `session.opened` and `session.closed` would put an empty session in Neo.Tax for every real one. The hook still flushes the queue.

### Rollout parser

- `turn-per-usage-record`(tested): Each `token_usage_record` line produces one turn, whose `message_id` is the line's `response_id` unchanged (OpenAI's `resp_…`) and whose `request_id` is null.
- `copied-records-skipped`(tested): A `token_usage_record` whose `thread_id` is not the rollout's own thread id (its first line's `session_meta` `id`, or the thread id its file name ends with when that line is unreadable) was copied from another thread and produces no turn; a `compacted` line's `latest_token_usage_record` is a copy too and never produces one.
- `usage-mapping`(tested): A turn's `usage` has `cache_read` from `cached_input_tokens`, `cache_write_5m` from `cache_write_input_tokens`, `input` as `input_tokens` less both of those (never below zero), `output` from `output_tokens`, which includes reasoning tokens, `cache_write_1h` zero, and `source` as `transcript`.
- `service-tier-from-settings`(tested): A turn's `service_tier` is the `service_tier` of the latest `thread_settings_applied` line before its record, as reported (`default`, `priority`, or `flex`), or null when there is no such line or it names no tier (each line is a snapshot of every setting, so one without a tier means the thread has none).
- `tier-speed`(tested): A turn's `speed` is `fast` when its `service_tier` is `fast` or `priority`, `flex` when it is `flex`, and null otherwise, so the server prices each turn at the model's rates for that tier.
  - status-reason: `mapUsage` in transcript.go; the synthetic fixture has a `priority` turn, a `fast` subagent turn, and a `flex` turn. The server's pricing of `fast` and `flex` is platform-new#6074 (`speedOf` and `ratesFor` in `libs/ai-tokens/src/domain/src/model-list-price/list-price.ts`), merged; a model with no flex rates is priced at its standard rates.
- `model-per-turn`(tested): A turn's `model` is the record's own `model` when it has one, else the `model` of the latest `turn_context` line before the record.
- `branch-per-turn`(tested): A turn's `branch` and `head_sha` are those read from the working directory at hook time, since a rollout records git state only when the session starts.
- `rollout-version-recorded`(tested): The `harness_version` on a turn is the `cli_version` that the first line of the rollout it was read from, its own `session_meta`, records, and on a session's `session.opened` and `session.closed` that of its main rollout.
- `subagent-rollouts-scanned`(tested): On every hook that reads turns, the adapter also reads, each from its own cursor, every rollout whose `session_meta` names the session as its `session_id` under a different thread `id` (the `guardian` auto-reviewer, spawned agents), and emits their turns as turns of the session with `subagent_id` the subagent's thread id. It looks for them in the main rollout's directory and in the date directories after it.
- `compressed-rollouts-read`(tested): A rollout Codex has compressed to `.jsonl.zst` is read as if it were the `.jsonl` it was compressed from.
- `content-never-read-into-events`(tested): Message content, reasoning, tool calls and their output, instructions, titles, and the working-directory path are never copied into any event.
- `fixture-driven`(tested): The parser's output for a rollout is specified by checked-in fixtures, each pairing a rollout (anonymized from a real session, or synthetic) with the exact event stream the parser must produce from it, and recording the Codex version that wrote it.
- `fixtures-anonymized`(tested): Fixtures are passed through a checked-in anonymizer that keeps, per line type, an explicit set of fields (ids, usage numbers, timestamps and durations, line and event types, the version, the originator, the thread's source kind, the model and reasoning effort, the service tier, the branch and commit) and replaces every other value, so a field it has never seen is replaced by default; repository names become placeholders.
- `no-version-branches`(built): The parser branches on what a rollout line records, never on the Codex version it names.
  - status-reason: internal/adapter/codex has no conditional on the Codex version; review keeps it that way, since no test can show a branch is absent

### Backfill

- `backfill-sessions`(tested): `neo-tax-agent backfill --harness codex` sends, through the shared backfill driver (`event-queue-and-backfill`), every Codex session whose main rollout no hook or earlier backfill has read: the main rollouts under `$CODEX_HOME/sessions` and `$CODEX_HOME/archived_sessions`, plain or compressed, newest first, each with its subagents' rollouts.
- `backfill-main-rollouts-only`(tested): A backfill reads as a main rollout only a file named `rollout-<time>-<thread id>.jsonl` or `.jsonl.zst` whose `session_meta` names that thread id as both its `id` and its `session_id`. No other file is read as a main rollout, so no file name a person chose reaches an event. Subagent rollouts, found among the same files by their `session_meta`, are read with their session's main rollout.
- `backfill-opened-from-session-meta`(tested): A backfilled session's `session.opened` has `started_at` from its `session_meta` `timestamp`, `entrypoint` from its `originator`, `source` `fork` when it records `forked_from_id` and null otherwise, and `repo`, `branch`, and `head_sha` from its `git`; its turns carry the same `branch` and `head_sha`.
- `backfill-no-close`(tested): A backfilled session gets no `session.closed`, since a rollout does not record when its session ended.
- `backfill-after-login`(tested): `neo-tax-agent login --harness codex` starts a Codex backfill once the device is enrolled, and says beforehand that enrolling sends the sessions already on the machine. Codex keeps no account email on disk, so unlike Claude Code's login (`device-enrollment`) no email is offered as a candidate; the engineer types theirs.

### Packaging and fleet rollout

- `one-data-dir`(tested): The agent's data directory for Codex is `$CODEX_HOME/plugins/data/neo-tax-neo-tax-plugins` (`CODEX_HOME` defaulting to `~/.codex`) unless `NEO_TAX_DATA_DIR` or `--data-dir` names another, whether the hooks come from the plugin or from an admin. The `CLAUDE_PLUGIN_DATA` Codex also sets for plugin hooks is ignored.
- `codex-plugin`(tested): `plugins/codex` is a Codex plugin named `neo-tax`: a `.codex-plugin/plugin.json` manifest, `hooks/hooks.json`, the `login` and `backfill` skills, and the same launcher as the Claude Code plugin.
- `skills-run-outside-sandbox`(built): The Codex `login` and `backfill` skills tell the model to run the agent outside Codex's sandbox by requesting escalated permissions, since the default `workspace-write` sandbox blocks writes under `~/.codex` and all network access, and the agent needs both. If escalation is refused or unavailable, the skill gives the engineer the command to run in a terminal. `login` also tells the model to let the command run for up to six minutes.
  - status-reason: `plugins/codex/skills/login/SKILL.md` and `plugins/codex/skills/backfill/SKILL.md`. Checked by hand on Codex 0.177.3: under `codex sandbox -P :workspace`, `mkdir` under `~/.codex/plugins/data` fails with "Operation not permitted" and `github.com` does not resolve. In a trial of the login skill on 0.177.3, Codex refused the escalation without asking under its default approval settings (`sandbox_approval: false`) and under `approvals_reviewer = "auto_review"`, and the skill gave the terminal command; with `-a on-request` the engineer approved it, and the device enrolled and backfilled.
- `launcher-detects-harness`(tested): The launcher reads its version from whichever manifest its plugin has, and in a plugin with a `.codex-plugin` manifest it runs the agent for Codex. It says so by setting `NEO_TAX_HARNESS`, which the agent reads when no `--harness` is given (the Claude Code plugin's hooks pass none), and always sets it from the manifest, never keeping one inherited from a parent process.
- `codex-marketplace`(tested): `.agents/plugins/marketplace.json` names the marketplace `neo-tax-plugins` and lists `neo-tax` with a `git-subdir` source of this repository's `plugins/codex` at the release tag. Codex reads it before `.claude-plugin/marketplace.json`, which keeps listing the Claude Code plugin.
- `managed-hooks-files`(tested): `deploy/codex` holds the `requirements.toml` hooks block and the `/etc/codex/hooks.json` an admin deploys, which run the agent at an absolute path (`commandWindows` naming the `.exe` on Windows, at a path with no spaces or quotes, because Codex runs it through the engineer's shell, `cmd /C` or PowerShell `-Command`, and only such a path runs in both; the README has admins create that folder writable by administrators only, as `Program Files` would be) with the same hooks, arguments, and timeouts as the plugin. The `requirements.toml` snippet also sets `[features] hooks = true`, so engineers cannot turn hooks off.
- `enrollment-without-plugin`(tested): An engineer whose hooks an admin deployed enrolls by running `neo-tax-agent login --harness codex`. Until the device is enrolled, and again once Neo.Tax rejects its device key, `SessionStart` shows the engineer a message naming that command, at most once a day; plugin installs get it too, and the command works there as well. Every message a Codex engineer sees about enrolling or backfilling names the agent's own commands and Codex, never Claude Code's skills.

## Design Notes

Codex is the closest harness to Claude Code: the same hook model and payload base (`session_id`, `transcript_path`, `cwd`, `hook_event_name`), and a transcript (a rollout) that records usage per API call with the provider's response id. Most of the agent is reused as is; what differs is below.

**Hooks hand off to a detached process.** Codex aborts every outstanding async hook the moment a session shuts down and kills its process group, with no grace period; under `codex exec` that is right after the last turn, so an async `Stop` would rarely finish. `SessionEnd` is forced synchronous and capped at 3 seconds. A synchronous hook that reads, queues, and flushes would add that time to every turn. So each hook is synchronous and does almost nothing: it starts the agent detached, in its own session, and exits. Codex leaves a successful hook's detached children running ("Successfully completed hooks may intentionally leave detached helpers running"). The detached process does what a Claude Code hook does, with the same cursor-lock waits.

**Nothing on standard output.** A `Stop` hook that prints anything but valid Stop JSON is marked failed, and a `SessionStart` hook's plain output is fed to the model as context. The only output any hook writes is the enrollment reminder (`enrollment-without-plugin`), as `SessionStart` JSON whose `systemMessage` Codex shows the engineer.

**No `PreCompact` or `SubagentStop`.** Codex compacts by appending a `compacted` line, not by rewriting the rollout, so there is no tail to save before compaction. The `guardian` auto-reviewer fires no hooks at all, so subagent rollouts have to be found by scanning (`subagent-rollouts-scanned`) whatever registers; spawned agents are found the same way, which makes `SubagentStop` redundant. `Stop` fires on the main thread after each turn, which picks up a subagent's turns within one turn.

**One turn per `token_usage_record`.** Codex writes a `token_usage_record` per Responses API call, compaction calls included, carrying the response id, the turn id, and that call's usage. The response id is the call id the server joins telemetry on, so it is the `message_id`. The rollout has no request id. `event_msg` `token_count` lines carry running totals for the UI and are not read: they repeat on rate-limit updates and carry no id. Codex 0.147 and earlier wrote only `token_count`, so their sessions report no turns (`Risks`).

**Usage mapping.** OpenAI's `input_tokens` includes cached input, where the contract's `input` (from Anthropic's shape) does not, so cached reads and cache writes are subtracted out. `cached_input_tokens` is a cache read. OpenAI has no five-minute or one-hour cache TTL; its only cache write is reported in `cache_write_5m`, as Claude Code's unsplit writes are. Reasoning tokens stay inside `output`: OpenAI bills them as output, so pricing needs no new field, and no contract change is needed for Codex at all. Codex's fast mode is OpenAI's `priority` service tier, which OpenAI renamed fast mode and bills at its fast rates, so a turn on it has `speed` `fast` as Claude Code's fast-mode turns do; Codex writes the tier as `priority` or `fast`. A `flex` turn has `speed` `flex`, which the server prices at the model's flex rates, or at its standard rates for a model OpenAI offers no flex for. Other turns have `speed` null, which the server prices at standard rates.

**Service tier and model.** No tier field rides on the record or on `turn_context`; Codex writes it on `thread_settings_applied` when a turn's settings change, so each record takes the latest one before it. Codex 0.177 records the model on each record; earlier versions only on `turn_context`. Both are remembered on the rollout's cursor, since a hook reads from the middle of the file.

**Copied records.** Forking a thread stored in Codex's legacy history format copies the parent's lines into the fork's rollout, `token_usage_record` lines included, with the parent's `thread_id` and `response_id`; the paginated format, the default, references the parent instead of copying. A record whose `thread_id` is not the rollout's own is a copy, which `copied-records-skipped` leaves to the parent. This is simpler than Claude Code's fork handling (`claude-code-transcript-parser#fork-skips-copied-lines`), because Codex marks the copies.

**Subagents.** A subagent's rollout is its own file in the sessions tree, with its own thread `id` and the root thread's id as `session_id`; the parent's rollout names no subagent. Scanning reads only the first line of each rollout file, and only of rollouts in the main rollout's date directory and later ones. Since 0.177 the parent's rollout also carries the guardian's calls as `raw_response_completed` events; they are not read, because the guardian's own rollout has the same calls as records.

**No side usage.** Claude Code makes calls that never reach its transcript and records them only in session totals. Codex records compaction calls as `token_usage_record`, and its title generation runs in an ephemeral thread with hooks off that leaves no usage anywhere. Its cumulative `thread_token_usage` is seeded from the parent on resume and fork, so it is not a session total either. `side_usage` is therefore null, which the contract defines as "no session totals".

**Branch identity.** `session_meta.git` records the branch, commit, and remote at session start. Hooks read git from the working directory instead, as for Claude Code, so a session that switches branches attributes each turn to the branch at the time; a backfill, which has no hook time, uses `session_meta.git`.

**One data directory for both install paths.** The data directory is where Codex puts the `neo-tax@neo-tax-plugins` plugin's data, so an engineer whose admin deployed managed hooks and who also installed the plugin has one device, one cursor store, and one queue: the cursor lock keeps the two sets of hooks from reading a rollout twice, and the server's turn key discards a repeat. Codex sets `CLAUDE_PLUGIN_DATA` for plugin hooks too, for Claude Code plugins it runs; the agent ignores it under `--harness codex`, so a Codex device never shares Claude Code's.

**Packaging.** Codex looks for a plugin manifest at `.codex-plugin/plugin.json` before `.claude-plugin/plugin.json`, and for a marketplace at `.agents/plugins/marketplace.json` before `.claude-plugin/marketplace.json`, and it supports the `git-subdir` source. So one repository serves both harnesses: each reads its own marketplace, and each marketplace points at its own plugin directory. A `git-subdir` install fetches only that directory, so the Codex plugin carries its own copy of the launcher, which a test keeps identical to Claude Code's.

**Fleet rollout.** Codex runs plugin hooks only after the engineer trusts them in `/hooks`, and the trust is a hash of the whole plugin directory, so every release asks again. Managed hooks are trusted by policy and cannot be turned off. An admin deploys them either in `requirements.toml` (`/etc/codex/requirements.toml`, `%ProgramData%\OpenAI\Codex\requirements.toml`, or the macOS MDM domain `com.openai.codex`, key `requirements_toml_base64`) or as `/etc/codex/hooks.json`. A load error in `requirements.toml` hooks fails every session start, while one in `/etc/codex/hooks.json` only warns; `deploy/codex/README.md` says which to choose. Managed hooks get none of the plugin variables, which is why the data directory does not depend on them. `allow_managed_hooks_only` drops plugin hooks but not managed ones, so it blocks nothing the managed path needs.

## Risks

- **Most engineers enroll from a terminal, not from the skill.** Codex refuses a skill's escalated command under its default approval settings and under auto-review, so `login` and `backfill` only run in-session for an engineer who approves commands (`on-request`). The others get the command to paste into a terminal. Accepted: enrollment is once per machine, and the `SessionStart` reminder names the same command.
- **The Codex plugin does not run on Windows.** Codex runs a hook command through PowerShell or cmd on Windows, where the shell launcher cannot run, so each hook fails visibly. Windows engineers get the managed hooks, which run the agent's `.exe` directly.
- **`session.closed` comes late, or not at all.** From 0.177 the Codex TUI is a client of a background app-server. Closing the TUI only unsubscribes from the session; the app-server shuts the session down, and runs `SessionEnd`, once it has had no subscribers and been idle for `thread_unload_delay_secs` (60 by default). If the app-server is killed first, as at machine shutdown, `SessionEnd` never runs. Turns are unaffected, since each `Stop` sends them; only the close time is late or missing. Seen in a trial with the plugin on 0.177.3: the close arrived about 65 seconds after the TUI exited.
- **The first hook of a new plugin version downloads the agent inside a synchronous hook.** The download is bounded at 15 seconds per file, more than the 10 seconds Codex gives the hook, so on a slow network the first hook times out and the next one downloads again. Nothing is lost: the rollout's tail waits for the next hook that runs.
- **The rollout format changes.** OpenAI's hooks documentation says the transcript format "isn't a stable interface". If `token_usage_record` is renamed or dropped, sessions report opens and closes but no turns. Mitigated by fixtures per Codex version and the server's turn rate per harness version; Codex's OTLP export (AIT-51) is the fallback source.
- **Codex 0.147 and earlier report no turns.** They wrote usage only as `token_count` lines, which carry no response id. A backfill of such old sessions opens them with no usage. Accepted: on the machine studied, 3 of 1,467 rollouts were affected.
- **`input` assumes cache writes are inside `input_tokens`.** Every record studied had `cache_write_input_tokens` zero, so the assumption is untested. If OpenAI reports cache writes on top of `input_tokens`, `input` is understated by that amount.
- **The detached process is killed.** If the machine sleeps or the engineer kills it, its events wait in the queue (if queued) or its tail waits for the session's next hook; a `SessionEnd` tail it never read is recovered only by a backfill with `--restart`, as for Claude Code.
- **Reading a compressed rollout means decompressing it from the start.** Codex compresses a rollout a week after it was last written and removes the `.jsonl`; its cursor is kept, but a read past the cursor decompresses everything before it. Only a session resumed after a week, or a backfill, reads one.
- **Scanning for subagents grows with the sessions directory.** Each hook reads the first line of every rollout in the date directories it scans, decompressing the first block of each compressed one. On a machine with hundreds of rollouts a day, this adds milliseconds of disk reads to the detached process, never to the engineer's turn.
