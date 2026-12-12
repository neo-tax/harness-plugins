# Deploying to your organization's Codex

Codex runs a plugin's hooks only after each engineer reviews and trusts them, and asks again whenever the plugin updates. For a fleet, deploy the agent and its hooks yourself instead. Codex trusts hooks an admin deploys, and engineers can't turn them off.

This works for the Codex CLI and desktop app on macOS, Linux, and Windows.

## 1. Install the agent

Download the agent for each platform from this repository's [releases](https://github.com/neo-tax/harness-plugins/releases), check it against the release's `checksums.txt`, and install it:

| Platform | Release file | Install it at |
| --- | --- | --- |
| macOS, Apple silicon | `neo-tax-agent_darwin_arm64` | `/usr/local/bin/neo-tax-agent` |
| macOS, Intel | `neo-tax-agent_darwin_amd64` | `/usr/local/bin/neo-tax-agent` |
| Linux | `neo-tax-agent_linux_amd64` or `_arm64` | `/usr/local/bin/neo-tax-agent` |
| Windows | `neo-tax-agent_windows_amd64.exe` | `C:\ProgramData\Neo.Tax\neo-tax-agent.exe` |

Make it executable on macOS and Linux. Any other path works too: change the paths in the hooks to match. On Windows, keep spaces out of the path: Codex runs a hook through the engineer's shell, `cmd` or PowerShell, and no quoting of a path with spaces runs in both.

On Windows, lock the folder down before you copy the agent in, and again on every update. Unlike `Program Files`, a new folder under `ProgramData` lets any user add files to it, so an engineer could otherwise replace the agent that every user's hooks run. This block, run as an administrator, stops at the first failure. It refuses a link, and a folder that an administrator doesn't own, since its owner could have granted themselves access that resetting the permissions does not remove: inspect such a folder and delete it by hand. It uses well-known SIDs (SYSTEM, Administrators, Users) so it works in every Windows language:

```powershell
$ErrorActionPreference = 'Stop'
$dir = 'C:\ProgramData\Neo.Tax'
if (Test-Path -LiteralPath $dir) {
  if ((Get-Item -LiteralPath $dir -Force).Attributes -band [IO.FileAttributes]::ReparsePoint) { throw "$dir is a link: inspect it and delete it by hand" }
  $owner = (Get-Acl -LiteralPath $dir).GetOwner([Security.Principal.SecurityIdentifier]).Value
  if ($owner -notin 'S-1-5-32-544', 'S-1-5-18') { throw "$dir is owned by $owner, not an administrator: inspect it and delete it by hand" }
} else {
  New-Item -ItemType Directory -Path $dir | Out-Null
}
icacls $dir /inheritance:r /grant:r '*S-1-5-18:(OI)(CI)F' '*S-1-5-32-544:(OI)(CI)F' '*S-1-5-32-545:(OI)(CI)RX' /L
if ($LASTEXITCODE) { throw 'icacls /grant failed' }
icacls $dir /setowner '*S-1-5-32-544' /T /L
if ($LASTEXITCODE) { throw 'icacls /setowner failed' }
if (Get-ChildItem -LiteralPath $dir -Force) {
  icacls "$dir\*" /reset /T /L
  if ($LASTEXITCODE) { throw 'icacls /reset failed' }
}
```

To update the agent, replace the file. Nothing updates it for you.

## 2. Deploy the hooks

Pick one of these two. Both register the same three hooks, with the same commands, as the Codex plugin.

**Option A: a hooks file (recommended).** Put [`hooks.json`](hooks.json) at `/etc/codex/hooks.json` on macOS and Linux, or `%ProgramData%\OpenAI\Codex\hooks.json` on Windows. If the file is ever malformed, Codex warns and starts sessions without it.

To also stop engineers from turning hooks off, add this to Codex's `requirements.toml`, if you deploy one:

```toml
[features]
hooks = true
```

**Option B: `requirements.toml`.** Add the tables in [`requirements.toml`](requirements.toml) to the `requirements.toml` you already deploy: `/etc/codex/requirements.toml`, `%ProgramData%\OpenAI\Codex\requirements.toml`, or, through macOS device management, base64 in the `com.openai.codex` domain under the key `requirements_toml_base64`. This keeps everything in one file you already manage. But a mistake in these tables stops every Codex session from starting, so test it on one machine first. Windows enforces `requirements.toml` from Codex 0.156.0.

Either way:
- **Don't also install the `neo-tax` Codex plugin** on these machines. Its hooks would run alongside yours.
- **`allow_managed_hooks_only = true` is fine.** It turns off plugin and user hooks, not the ones you deploy.
- **Make sure nothing turns hooks off.** If a `requirements.toml` you already deploy sets `hooks = false` under `[features]`, Codex runs none of these hooks and nothing is reported. Remove that line, or set it to `true` as shown above.
- **The hooks never block Codex.** Each one hands its work to a background process and returns at once, printing nothing, except the enrollment reminder below.

## 3. Engineers enroll

Nothing is sent from a machine until its engineer enrolls it. Each engineer runs this once, in a terminal:

```sh
/usr/local/bin/neo-tax-agent login --harness codex
```

On Windows, in PowerShell:

```powershell
C:\ProgramData\Neo.Tax\neo-tax-agent.exe login --harness codex
```

It opens a page in their browser to paste their enrollment token and confirm their email. Then it backfills metadata for the Codex sessions already on the machine.

Engineers don't need to know this in advance. Until a machine is enrolled, Codex shows a message at the start of a session naming the command to run, at most once a day.

## What engineers see

After enrolling, nothing. Codex lists the hooks in `/hooks` as managed. The agent keeps its device key, queue, and log in `~/.codex/plugins/data/neo-tax-neo-tax-plugins/` (under `CODEX_HOME` if an engineer sets it). [PRIVACY.md](../../PRIVACY.md) lists what it sends.

## Removing it

Remove the hooks file or the tables, and the agent. Each engineer can delete `~/.codex/plugins/data/neo-tax-neo-tax-plugins/` to remove the device key and any unsent events.
