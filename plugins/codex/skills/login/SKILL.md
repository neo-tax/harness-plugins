---
name: login
description: Enroll this machine with Neo.Tax so Codex session metadata is reported. Use when the engineer asks to connect, enroll, or log in to Neo.Tax.
---

Run the agent that ships with this plugin, two directories above this skill (`bin/neo-tax-agent` beside the plugin's `skills` directory), with your shell tool:

```bash
"<plugin root>/bin/neo-tax-agent" login
```

Run it outside the sandbox from the first attempt: request escalated permissions (`sandbox_permissions: "require_escalated"`), with a justification such as "Enroll this machine with Neo.Tax: writes under ~/.codex and needs the network." The default sandbox blocks both, so a sandboxed run fails.

Codex refuses that request without asking the engineer under its default approval settings and under auto-review, so expect a refusal. When it is refused or not available, do not retry and do not try it inside the sandbox. Tell the engineer that Codex's approval settings keep the plugin from doing this inside a session, and give them the command above, with the plugin root written out as an absolute path, to run in a terminal.

It waits up to five minutes for the engineer to finish in their browser. If your shell tool takes a timeout, give it at least six minutes, and if the tool returns before the command exits, keep reading its output until it does.

Read its output once it says the form is opening. Tell the engineer the page where they paste their enrollment token and confirm their email has opened in their browser. If the output says no browser could be opened, give them the address it prints instead. Pass on the command it names to run in a terminal, for a machine whose browser cannot reach the page. Then wait for the command to finish and relay its final lines word for word. Do not reword them: they say what is sent to Neo.Tax and what never is, and a paraphrase such as "your sessions are being sent" reads as sending the conversations themselves.

Never ask the engineer for the enrollment token in this conversation, and never pass a token to the command.
