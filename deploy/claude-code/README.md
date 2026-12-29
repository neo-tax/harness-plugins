# Deploying to your organization with managed settings

Claude Code's managed settings can install the `neo-tax` plugin for every engineer. They can also turn on Claude Code's own telemetry export to Neo.Tax. This page covers what to put in them, where to put it, and what engineers will see.

## What to deploy

Deploy the plugin alone, or the plugin and telemetry together: telemetry authenticates through the plugin, so it needs the plugin installed and enrolled.

```json
{
  "extraKnownMarketplaces": {
    "neo-tax-plugins": {
      "autoUpdate": true,
      "source": { "source": "github", "repo": "neo-tax/harness-plugins" }
    }
  },
  "enabledPlugins": { "neo-tax@neo-tax-plugins": true },
  "cleanupPeriodDays": 365,
  "otelHeadersHelper": "\"$HOME/.claude/plugins/data/neo-tax-neo-tax-plugins/bin/neo-tax-agent\" otel-headers",
  "env": {
    "CLAUDE_CODE_ENABLE_TELEMETRY": "1",
    "OTEL_LOGS_EXPORTER": "otlp",
    "OTEL_METRICS_EXPORTER": "otlp",
    "OTEL_EXPORTER_OTLP_ENDPOINT": "https://api.neo.tax/otlp",
    "OTEL_EXPORTER_OTLP_PROTOCOL": "http/json",
    "OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE": "delta",
    "OTEL_METRICS_INCLUDE_REPOSITORY": "true"
  }
}
```

- **The plugin** is the `extraKnownMarketplaces` and `enabledPlugins` keys. Keep `autoUpdate: true`: Claude Code doesn't update third-party marketplaces by default, so without it each machine stays on the version it first installed. Updates move only when Neo.Tax publishes a release, since the marketplace pins each one to a tagged version.
- **`cleanupPeriodDays` is optional.** Claude Code deletes local session transcripts older than this many days (30 by default). The plugin's backfill reads those transcripts to report sessions from before a machine enrolled, so a longer window gives it more history. It doesn't affect sessions reported after enrollment, and it can't bring back transcripts already deleted. Transcripts hold prompts and code in plain text on each engineer's machine, so keeping them for a year is a security decision for your team. Leave the line out to keep Claude Code's default.
- **Telemetry** is `otelHeadersHelper` and the `env` block, both also in [`managed-settings.json`](managed-settings.json). Keep the values exactly as shown: Neo.Tax's endpoint expects OTLP/JSON and delta metrics. There's no key to paste. Claude Code runs `otelHeadersHelper` at startup and every 29 minutes. It runs the plugin's agent, which presents this machine's device key to Neo.Tax and hands Claude Code a short-lived credential for that device, so each machine's telemetry is attributed to the engineer who enrolled it.
- **Telemetry needs the plugin, version 0.2.0 or later.** Earlier versions don't have the command `otelHeadersHelper` runs. Its path, `bin/neo-tax-agent`, appears once a machine is on 0.2.0 and has started a Claude Code session, so if the plugin is already deployed, add `otelHeadersHelper` after your machines have updated. Until then, Claude Code's system diagnostics warn that the helper exited 127 with "No such file or directory," and that machine sends no telemetry. A machine sends no telemetry until the engineer has run `/neo-tax:login`, and stops if you revoke its device in Neo.Tax.
- **Windows machines need a different `otelHeadersHelper`:** `"otelHeadersHelper": "\"%USERPROFILE%\\.claude\\plugins\\data\\neo-tax-neo-tax-plugins\\bin\\neo-tax-agent.cmd\" otel-headers"`. The admin console holds one value for every machine. So if some engineers are on Windows, leave `otelHeadersHelper` out of the console and deliver it per platform through device management (Option 2). If the console carries your other settings, also set `"managedSourcesBehavior": "merge"` there, or the device-management value is ignored (see [If you use both](#if-you-use-both)).
- **Engineers who set `CLAUDE_CONFIG_DIR`** keep the plugin's data under that directory instead of `~/.claude`, so the helper path above won't find it. Those machines need their own value, delivered through device management the same way.
- **Content logging stays off.** Leave out `OTEL_LOG_USER_PROMPTS`, `OTEL_LOG_ASSISTANT_RESPONSES`, `OTEL_LOG_TOOL_DETAILS`, `OTEL_LOG_TOOL_CONTENT`, and `OTEL_LOG_RAW_API_BODIES`. Claude Code then redacts prompts, responses, and tool details before anything leaves the machine. [PRIVACY.md](../../PRIVACY.md#claude-codes-own-telemetry) lists what Neo.Tax keeps.

Managed settings are strict JSON, so they can't carry comments. If your organization already has managed settings, merge these keys into them rather than replacing them.

### With a Managed gateway

If Neo.Tax runs a Managed gateway for your organization, use device management to deploy the plugin keys (`extraKnownMarketplaces` and `enabledPlugins`) shown above. Keep those keys in the same managed settings when you add [`managed-settings.gateway.json`](managed-settings.gateway.json), which contains the telemetry settings plus the Gateway settings. Set `cleanupPeriodDays` separately if your organization uses it.

1. Install the plugin from a release that includes the `neo-tax-agent gateway-key` command. Version 0.3.0 and earlier lack this command. Start a Claude Code session so the launcher creates the stable helper path.
2. Have each engineer enroll their Claude Code device. They can use `/neo-tax:login` while their existing model access still works, or enroll from a terminal using the commands below.
3. Add the Gateway settings through device management after the helper exists and the device is enrolled.

- **`apiKeyHelper`** runs the plugin's agent, which hands Claude Code this device's Gateway key. Each device fetches its own key from Neo.Tax with its device key and keeps it locally.
- **`ANTHROPIC_BASE_URL`** points Claude Code at OpenRouter's Anthropic-compatible endpoint, `https://openrouter.ai/api`.
- **`ANTHROPIC_API_KEY` and `ANTHROPIC_AUTH_TOKEN` are set empty.** Claude Code prefers either over `apiKeyHelper`, so an engineer's own Anthropic key would otherwise be sent to OpenRouter instead of the Gateway key.
- **Deliver it through device management (Option 2), not the admin console.** Claude Code skips server-managed settings once `ANTHROPIC_BASE_URL` points at a gateway or an `apiKeyHelper` is set.
- **On Windows**, use `"apiKeyHelper": "\"%USERPROFILE%\\.claude\\plugins\\data\\neo-tax-neo-tax-plugins\\bin\\neo-tax-agent.cmd\" gateway-key"`, for the same reason as `otelHeadersHelper` above.
- **With a custom `CLAUDE_CONFIG_DIR`**, point both `apiKeyHelper` and `otelHeadersHelper` at the executable under `<CLAUDE_CONFIG_DIR>/plugins/data/neo-tax-neo-tax-plugins/bin/` using the device's actual path. Use `neo-tax-agent` on macOS, Linux, and WSL, and `neo-tax-agent.cmd` on Windows. Apply those values through device management before enabling the Managed gateway on those devices.

If Claude Code already uses the Managed gateway and the device needs enrollment or re-enrollment, run the agent from a terminal. These commands use the default Claude Code data directory and prompt for the enrollment token and email.

**macOS, Linux, and WSL**

```sh
data_dir="$HOME/.claude/plugins/data/neo-tax-neo-tax-plugins"
"$data_dir/bin/neo-tax-agent" login --harness claude-code --data-dir "$data_dir"
```

**Windows (PowerShell)**

```powershell
$dataDir = Join-Path $env:USERPROFILE '.claude\plugins\data\neo-tax-neo-tax-plugins'
& "$dataDir\bin\neo-tax-agent.cmd" login --harness claude-code --data-dir "$dataDir"
```

For a custom `CLAUDE_CONFIG_DIR`, use the corresponding plugin data directory. Restart Claude Code after enrollment so it runs the helper again.

## Where to put it

### Option 1: the Claude admin console (Team and Enterprise)

In claude.ai, go to **Organization settings > Claude Code > Managed settings** ([claude.ai/admin-settings/claude-code](https://claude.ai/admin-settings/claude-code)). Only an Owner or Primary Owner can edit them.

Claude Code fetches these server-managed settings at startup and then hourly, on laptops and in cloud sessions. No device management is needed.

Server-managed settings are skipped for an engineer who:
- uses Bedrock, Vertex, or Foundry;
- sets a non-default `ANTHROPIC_BASE_URL`, for example to route through a gateway like OpenRouter; or
- authenticates with an API key from another organization or an `apiKeyHelper`.

Those engineers need Option 2. `/status` and `claude doctor` show whether remote managed settings applied, and why not if they didn't.

### Option 2: device management (MDM) or a file on each machine

Deploy the same JSON to each machine as one of:

| Platform | Location |
|----------|----------|
| macOS | `/Library/Application Support/ClaudeCode/managed-settings.json`, or the `com.anthropic.claudecode` managed preferences domain via MDM |
| Linux and WSL | `/etc/claude-code/managed-settings.json` |
| Windows | `C:\Program Files\ClaudeCode\managed-settings.json`, or the `Settings` value (JSON string) under `HKLM\SOFTWARE\Policies\ClaudeCode` |

You can also put these keys in their own file in a `managed-settings.d/` directory next to `managed-settings.json`. That keeps them separate from your other policy.

Engineers can't override settings delivered this way. Server-managed settings are a client-side control that an engineer on an unmanaged machine can get around, so MDM is the stronger guarantee if that matters to you.

### If you use both

By default, Claude Code applies only the highest-ranked admin source that sets any policy key. The admin console ranks above MDM, which ranks above `managed-settings.json`. The sources aren't merged. So if the console has any settings, `enabledPlugins` in a file on disk is ignored. The `env` block is the exception: it merges variable by variable across sources.

Put the plugin keys and `otelHeadersHelper` in the source that already wins for your organization. `otelHeadersHelper` is a policy key, not part of `env`, so it follows the same rule. Alternatively, set `"managedSourcesBehavior": "merge"` in that source to apply all of them.

## Cowork

The settings above cover Claude Code only. Cowork exports its own telemetry, which you configure separately in the Claude admin console. Go to **Monitoring**, under Data and privacy in admin settings, and fill in the Cowork form (it covers Cowork, Cowork in the cloud, and unified chat and Cowork):

| Field | Value |
|-------|-------|
| OTLP endpoint | `https://api.neo.tax/otlp` |
| OTLP protocol | `http/json` |
| OTLP headers | `Authorization=Bearer REPLACE_WITH_INGEST_KEY` |
| Resource attributes | leave empty |

Replace `REPLACE_WITH_INGEST_KEY` with the ingest key Neo.Tax gives your organization. The form takes fixed headers only, so Cowork can't use the per-device credential Claude Code gets from the plugin. Its telemetry is attributed to your organization and to the Claude account on each record, not to an enrolled device.

Cowork is essentially a wrapper around Claude Code: it runs Claude Code through the Claude Agent SDK. So its telemetry is Claude Code's own export, with the same events and attributes, kept by Neo.Tax as [PRIVACY.md](../../PRIVACY.md#claude-codes-own-telemetry) describes. The form has no setting to turn on content logging, so prompts and tool details stay redacted, as they are under the managed settings above. The console adds the endpoint's domain to Cowork's network egress allowlist automatically. Export needs Claude desktop 1.1.4173 or later.

Like Claude Code's telemetry, Cowork's carries the email of the engineer's Claude account. The plugin and `/neo-tax:login` aren't involved: nothing needs to be installed or enrolled on engineers' machines for it.

Leave the **Office Agents** form empty for now. Neo.Tax doesn't accept its telemetry yet.

## What engineers see

**A one-time approval prompt.** Because the telemetry settings set `OTEL_EXPORTER_OTLP_ENDPOINT`, each engineer sees a security dialog in their next interactive session explaining what's being configured. They must approve it to continue. Rejecting it exits Claude Code. The prompt appears again whenever those settings change.

**Telemetry starts at the next launch.** Most managed settings reach running sessions within the hour, but exporter changes apply only when Claude Code next starts.

**Enrollment is still manual.** The plugin installs everywhere, but each engineer runs `/neo-tax:login` once per machine with the enrollment token you circulate. Engineers on the Managed gateway can use the terminal enrollment above. Each harness enrolls its own device. Nothing is sent from a machine that hasn't enrolled: neither the plugin's session metadata nor Claude Code's telemetry.

## Things to check before deploying

- **`strictKnownMarketplaces`.** If you already restrict marketplaces with this key, add `{ "source": "github", "repo": "neo-tax/harness-plugins" }` to your list. If you don't use it, don't start: a list containing only our entry blocks every other marketplace, including Anthropic's.
- **An existing telemetry exporter.** Claude Code exports to one endpoint. If you already send its telemetry somewhere (Datadog or your own collector), this `env` block would redirect it to Neo.Tax. Leave the block out and have your OpenTelemetry Collector forward a copy to Neo.Tax instead. Contact [support@neo.tax](mailto:support@neo.tax) to set that up.
- **Moving off an ingest key.** If an earlier version of these settings had you set `OTEL_EXPORTER_OTLP_HEADERS` with an ingest key, remove it when you add `otelHeadersHelper`. Once the new settings are everywhere, revoke the key in Neo.Tax, unless Cowork still uses it.

## Removing it

For the Managed gateway, remove `apiKeyHelper`, `ANTHROPIC_BASE_URL`, and the empty `ANTHROPIC_API_KEY` and `ANTHROPIC_AUTH_TOKEN` settings together before uninstalling the plugin or deleting its data directory.

Delete the `enabledPlugins` entry to uninstall the plugin, and `otelHeadersHelper` and the `env` block to stop telemetry. Engineers can then delete `~/.claude/plugins/data/neo-tax-neo-tax-plugins/` to remove the device key and any unsent events.

Questions: [support@neo.tax](mailto:support@neo.tax).
