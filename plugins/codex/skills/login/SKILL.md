---
name: login
description: Enroll this machine with Neo.Tax so Codex session metadata is reported. Use when the engineer asks to connect, enroll, or log in to Neo.Tax.
---

Run the agent that ships with this plugin, two directories above this skill (`bin/neo-tax-agent` beside the plugin's `skills` directory), with your shell tool. It waits up to five minutes for the engineer to finish in their browser, so keep reading its output until it exits:

```bash
"<plugin root>/bin/neo-tax-agent" login
```

Read its output once it says the form is opening. Tell the engineer the page where they paste their enrollment token and confirm their email has opened in their browser. If the output says no browser could be opened, give them the address it prints instead. Pass on the command it names to run in a terminal, for a machine whose browser cannot reach the page. Then wait for the command to finish and relay its final lines word for word. Do not reword them: they say what is sent to Neo.Tax and what never is, and a paraphrase such as "your sessions are being sent" reads as sending the conversations themselves.

Never ask the engineer for the enrollment token in this conversation, and never pass a token to the command.
