# Quickstart: `bairav dashboard`

A local, read-only web console for everything Orch Engine runs: Models, Skills, Agents, DLP policies, AccessGrants, and live DLP decisions, across both the k8s and docker targets.

```bash
bairav dashboard
# bairav dashboard v0.4.0 (live, read-only)
#   open: http://127.0.0.1:7777
```

## What you see

- **Graph.** Models on the left, Agents in the middle, Skills on the right. A solid edge means the ref is bound; a dashed red edge means it's declared but not resolved (missing, pending, or no AccessGrant). 🛡 marks an Agent with a DLP sidecar; ⇄ marks a cross-namespace ref. Click any node for its details. Waiting Agents show the exact reason, including the `bairav grant ...` command when a grant is missing.
- **Stats.** Counts and how many of each are ready, how many Agents are DLP-protected, and how many DLP events were redacted or blocked.
- **Activity.** The latest DLP decisions (prompt-side and response-side labels, action), and what agents did with their tools: calls that ran, were refused, wait for a person, and who decided. Read from the sidecars' audit logs on each refresh.
- **Agents.** Click one for its owner, autonomy level and what that means, tool rules and limits.
- **Tables.** Agents, Models, Skills, DLP policies and AccessGrants, with the same data as `bairav ps` / `bairav grants`.

The page refreshes every 3 seconds. A missing cluster or docker daemon shows up as a warning on the page, not an error.

## Approve waiting calls

```bash
bairav dashboard --approve
# bairav dashboard v0.4.0 (live, approving as asha)
#   open: http://127.0.0.1:7777/#key=5f0c…
#   Anyone with this link on this machine can approve; don't share it.
```

Open the link from the terminal. Tool calls that wait for a person show up at the top: which agent, which tool, all of the arguments (card numbers, IDs and keys masked), why it's waiting, and how long until it's refused. **Approve…** takes a second click that names the tool; **Deny** takes one, and the agent sees your reason. Calls an L2 agent already made are there to review, and an alert can be cleared. The number of waiting calls is in the tab's title.

It's the same as [`bairav agent approvals`](agent-autonomy.md#l1-a-person-approves-each-action), so it needs the same: Kubernetes access to `pods/proxy` in the agent's namespace, and the approver token (from the Secret in `spec.approvals`, or `BAIRAV_APPROVER_TOKEN`). Neither reaches the browser. What protects the page itself:

- It's off unless you ask, and refuses to start on anything but loopback. To use it from another machine, use an SSH tunnel.
- The link has a key that is new on every start. Without it, the page shows no calls and can decide nothing, so another user of the machine or another website open in your browser can't approve. The page removes the key from the address bar.
- Your name comes from the terminal (`--by`, or your OS user), not from the browser. Each decision is also printed in the terminal.

## Talk to an agent, stop it, resume it

```bash
bairav dashboard --control
```

This adds a chat with the guards next to it. On the left you talk to an agent. On the right you see what its guards do while it answers: tool calls, DLP hits, calls that are refused, and calls that wait for you, with the buttons to approve or deny them right there.

- **Chat** is for trying and supervising an agent. Nothing is saved: a reload starts over. The agent must answer OpenAI-style requests (`POST /v1/chat/completions`), which [`agent promote`](agent-autonomy.md#earn-a-level) needs too. What you type goes to the agent as a user's message, so its rules apply to you as to anyone.
- **Stop agent** ends its Pods and keeps it stopped, like [`bairav agent suspend`](agent-autonomy.md#stop-an-agent). It asks once more first. **Resume** starts it again.
- Agents on Docker can be talked to, not stopped, and their guards' log isn't shown.

`--control` includes `--approve` and has the same lock: off by default, loopback only, and only through the link with the key. It uses your kubeconfig, so it can do what you can: chat needs `services/proxy`, stop and resume need `patch` on agents. Stops and approvals are printed in the terminal, chats aren't.

No agent yet? [`examples/chat-agent`](../examples/chat-agent/) is a small one to try this with.

## How it works (and why it's safe)

- The CLI binary serves one embedded HTML file and one JSON endpoint (`GET /api/snapshot`). There's nothing to install and no server to deploy.
- It reads with **your** kubeconfig and the local docker daemon, so it can see exactly what you can see and nothing more. There's no login because there's nothing new to log in to.
- It's **read-only** unless you start it with `--approve` or `--control`: GET only, with POST etc. rejected. To change anything else, use the CLI.
- It binds to `127.0.0.1` by default. `--listen 0.0.0.0:7777` works but prints a warning: anyone who can reach that port sees what your kubeconfig sees.
- The page loads nothing from the internet (no CDN fonts or scripts), so it works offline and air-gapped. It's protected by a strict Content-Security-Policy.

## Demo mode

```bash
bairav dashboard --demo                 # scripted walkthrough, no cluster needed
bairav dashboard --export-demo ./site   # writes ./site/index.html: one self-contained file
```

The demo plays captioned steps: a model is deployed, Skills are added, an Agent waits for an AccessGrant and then binds, DLP redacts and blocks, an upgrade is rolled back, and an agent earns autonomy, asks before a refund and is stopped. It uses the same UI with recorded data. The exported file is what `bairavs.com/orch-engine/demo` hosts, and it's the backdrop for the demo video.

To change the story, edit `scripts/gen-dashboard-demo.py` and run it. It rewrites `cli/internal/dashboard/assets/demo.json`, which is embedded at build time.

## Flags

| Flag | Default | Meaning |
|------|---------|---------|
| `--listen` | `127.0.0.1:7777` | address to serve on |
| `--demo` | off | scripted demo instead of live data |
| `--export-demo DIR` | | write the demo as `DIR/index.html` and exit |
| `--approve` | off | decide waiting tool calls in the browser |
| `--control` | off | chat with agents, stop and resume them, and approve calls |
| `--by NAME` | your OS user | with `--approve` or `--control`, the name in the record |
| `--no-k8s` / `--no-docker` | off | skip a target |

## Not yet

- Deploying and granting from the browser.
- DLP activity for docker-target Agents. Use `docker logs -f bairav-agent-<name>-dlp-<model>`.
- An in-cluster, shareable dashboard (that needs auth and RBAC); it's planned.
