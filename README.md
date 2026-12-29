# Neo.Tax plugin for AI coding tools

The `neo-tax` plugin reports **metadata** about AI coding sessions (token counts, model, repository, and branch) to Neo.Tax, so a company can see how much AI spend went into each pull request, ticket, and project. Nobody has to tag anything by hand.

It never sends your prompts, the model's responses, your code, tool inputs or outputs, file paths, or session titles.

It supports [Claude Code](https://claude.com/claude-code) and [Codex](https://openai.com/codex) (the CLI and the desktop app).

This page is written for engineers and IT or security admins evaluating the plugin. If you want to work on the code, see [CONTRIBUTING.md](CONTRIBUTING.md).

## What it collects

| Sent by the plugin to Neo.Tax | Excluded from plugin reporting |
| --- | --- |
| Token counts per model response, split by cache tier | Prompt text |
| Model name and pricing tier (e.g. fast mode) | Response text |
| Repository host, owner, and name, from the git remote | Source code |
| Branch name and current commit hash | Tool inputs and outputs (commands, file contents) |
| Pull request numbers the session touched | File paths and the working directory |
| Session id, timestamps, and Claude Code or Codex version | Session titles |
| A random device id | |

To match a session id in Neo.Tax to a conversation you remember, run `/neo-tax:sessions` in Claude Code. It lists your recent sessions with their titles and whether each was sent. The titles are read and shown on your machine only. Codex has no such command yet: a Codex session id is the thread id at the end of its rollout file's name under `~/.codex/sessions`.

At login, the engineer confirms their email, and the plugin sends it once along with the machine's hostname, OS, and CPU architecture. That email is stored with the device's key on Neo.Tax's side. It is not attached to each event.

**[PRIVACY.md](PRIVACY.md) is the complete list**, field by field. It's generated from the allowlist built into the plugin: any field not on it is removed on the engineer's machine before it's written to disk or sent. A test fails if the published list and the code ever disagree.

A few fields can identify a person even though they aren't meant to: branch names are free text, a repository owner can be a personal GitHub username, and hostnames often contain a name. PRIVACY.md calls these out.

## How it works

1. An admin creates an enrollment token in Neo.Tax and shares it with their team.
2. Each engineer installs the plugin and runs `/neo-tax:login`. A browser page opens where they paste the token and confirm their email. The device receives its own key to submit session metadata and, when configured, obtain a telemetry credential or a Gateway key.
3. From then on, Claude Code runs the plugin at the start and end of each session and after each response. The plugin reads Claude Code's local session log, keeps only the allowlisted fields, queues them on disk, and sends them in batches.
4. On login, the plugin also backfills metadata for past Claude Code sessions on the machine, so Neo.Tax can see earlier usage.

Session reporting runs in the background and retries when Neo.Tax is unavailable. When a Managed gateway is configured, Claude Code also runs the agent to obtain its Gateway key for model calls.

### Network access

| Destination | When |
| --- | --- |
| `github.com` (this repository's releases) | Once per plugin version, to download the agent binary. The download is checked against the release's SHA-256 checksums. |
| `api.neo.tax/harness` | At enrollment and when sending session metadata. Also when fetching a telemetry credential or a Gateway key, if configured. |
| `api.neo.tax/otlp` | Only if your organization turns on Claude Code's own telemetry (see below). |
| `openrouter.ai` | With a Managed gateway, the agent checks the cached Gateway key and Claude Code sends its model requests through the OpenRouter organization Neo.Tax manages. See [Managed gateway privacy](PRIVACY.md#managed-gateway). |

### Files on disk

Everything lives in the harness's plugin data directory, `~/.claude/plugins/data/neo-tax-neo-tax-plugins/` for Claude Code and `~/.codex/plugins/data/neo-tax-neo-tax-plugins/` for Codex: the downloaded agent binary, the device key, the outgoing queue, a record of how far each session log has been read, and a log file. With a Managed gateway, the Claude Code data directory also holds the cached Gateway key in `gateway-key.json`. The log never contains prompt text, response text, tool inputs, or file paths.

## See exactly what it sends

You don't have to take our word for it. This repository includes a fake Neo.Tax server that accepts the same requests and prints everything it receives:

```sh
go run ./cmd/fake-ingest -record -
```

[CONTRIBUTING.md](CONTRIBUTING.md#trying-it-locally) shows how to point a local Claude Code install at it with `scripts/dev.sh`, so you can watch each event arrive while you work. The agent is a single Go binary with no network calls beyond the ones listed above, and the source is all here.

## Installing

### One engineer, in Claude Code

From inside Claude Code:

```
/plugin marketplace add neo-tax/harness-plugins
/plugin install neo-tax@neo-tax-plugins
/neo-tax:login
```

### One engineer, in Codex

From v0.3.0, install it from a terminal. To try an unreleased checkout instead, use the [local Codex install](CONTRIBUTING.md#trying-codex-locally).

```
codex plugin marketplace add neo-tax/harness-plugins
codex plugin add neo-tax@neo-tax-plugins
```

Then start Codex, open `/hooks`, and trust the plugin's three hooks: Codex runs a plugin's hooks only once you have reviewed them, and asks again whenever the plugin updates. Finally, ask Codex to log in to Neo.Tax, which runs the plugin's `login` skill. If Codex's approval settings don't let it run the login outside its sandbox, it gives you a command to run in a terminal instead.

One install covers both the Codex CLI and the Codex desktop app, since both read `~/.codex`. If your organization limits which plugin marketplaces Codex may install from, ask your admin to allow `neo-tax-plugins`, or to deploy the managed hooks instead.

The Codex plugin runs on macOS and Linux. On Windows, use the managed hooks your admin deploys instead (see below).

### Across your organization, in Codex

Deploy the agent and its hooks through device management, as [`deploy/codex/README.md`](deploy/codex/README.md) describes. Codex trusts hooks an admin deploys without asking each engineer, and they work on macOS, Linux, and Windows. Each engineer then runs `neo-tax-agent login --harness codex` once per machine, separately from any Claude Code enrollment; Codex reminds them until they do.

### Across your organization, in Claude Code

Add this to your Claude Code [managed settings](https://docs.claude.com/en/docs/claude-code/settings) to install the plugin for everyone:

```json
{
  "extraKnownMarketplaces": {
    "neo-tax-plugins": {
      "autoUpdate": true,
      "source": { "source": "github", "repo": "neo-tax/harness-plugins" }
    }
  },
  "enabledPlugins": { "neo-tax@neo-tax-plugins": true }
}
```

Each engineer still runs `/neo-tax:login` once per machine, separately from any Codex enrollment. Nothing is sent from a machine that hasn't enrolled.

[`deploy/claude-code/README.md`](deploy/claude-code/README.md) covers where to put managed settings (the Claude admin console or device management), what engineers see, and what to check before rolling out.

### Optional: Claude Code's own telemetry

Claude Code can export its own usage telemetry over OpenTelemetry. If you want Neo.Tax to receive it, [`deploy/claude-code/managed-settings.json`](deploy/claude-code/managed-settings.json) has the settings to add.

This telemetry goes straight from Claude Code to Neo.Tax, but it needs the plugin. The plugin's agent presents each machine's device key to Neo.Tax for a short-lived credential, and Claude Code sends that credential with every export. So a machine sends telemetry only once it has enrolled. Two things to know:
- Claude Code's prompt and tool-detail logging stays off, and Neo.Tax's server discards everything except the attributes listed in [PRIVACY.md](PRIVACY.md#claude-codes-own-telemetry) before storing anything.
- Unlike the plugin's events, this telemetry carries the email of the engineer's Claude account on every record.

## Uninstalling

From inside Claude Code:

```
/plugin uninstall neo-tax@neo-tax-plugins
```

Then delete `~/.claude/plugins/data/neo-tax-neo-tax-plugins/` to remove the device key and any unsent events. For a fleet install, remove the `enabledPlugins` entry from managed settings.

For Codex, run `codex plugin remove neo-tax@neo-tax-plugins` and delete `~/.codex/plugins/data/neo-tax-neo-tax-plugins/`.

## Releases

Each release is a tagged GitHub release with binaries for macOS (Apple silicon and Intel), Linux (x86-64 and ARM64), and Windows (x86-64), plus SHA-256 checksums. Installs only move to a new version when the marketplace in this repository is updated to point at it.

## Questions

For questions about the plugin, email [support@neo.tax](mailto:support@neo.tax).

To report a security issue, email [security@neo.tax](mailto:security@neo.tax) rather than opening a public issue. See [SECURITY.md](SECURITY.md).

## License

[MIT](LICENSE)
