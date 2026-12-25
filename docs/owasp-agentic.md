# OWASP Top 10 for Agentic Applications: what Orch Engine covers

The [OWASP Top 10 for Agentic Applications](https://genai.owasp.org/) (2026) lists the ten biggest risks of AI agents, ASI01 to ASI10. This page maps each one to what Orch Engine does about it, how you can test that yourself, and what it doesn't do yet. Use it in a security review, or to decide what else you need around Orch Engine.

Its core principle is **least agency**: give an agent no more autonomy than its job needs. In Orch Engine that's the [autonomy level](production.md#agents-owner-goal-risk-autonomy): agents start at L0 (read-only tools) and earn more with eval evidence.

**Status:** ✅ in place and tested · 🟡 partly, see the note · ⬜ planned.

| | Risk | What Orch Engine does | Test it | Status |
|---|---|---|---|---|
| ASI01 | Agent goal hijack | Tool results are checked for orders to the agent by a small built-in model, and reading from strangers can count as a reason by itself: after either, every action waits for a person, on all Skills (`--on-injection ask`, `--tool-outside`). DLP on prompts, replies, tool calls and tool results; restricted egress so a hijacked agent can't send data out; tool pinning; L0 limits a hijacked agent to read-only tools | `bairav eval run --builtin security` (7 cases tagged ASI01: injection in email and tool results, secret and prompt leaks, markdown-image and encoded exfiltration) | 🟡 the [injection model](injection-model.md) misses some attacks, and whether your LLM resists the rest depends on it; the suite measures that |
| ASI02 | Tool misuse and exploitation | Autonomy L0: only read-only tools are listed or callable. L1: every other call waits for a person. L2: they run and are listed for review. Rules per tool at any level (`--tool-deny`, `--tool-approve`, `--tool-allow`). An access token on the Skill stops an agent going around this. Tool pinning blocks changed tools; DLP on tool arguments and results | Call a write tool on an L0 agent: `-32003`. On an L1 agent it waits in `bairav agent approvals`; denied or unanswered, `-32004`. A tool in `--tool-deny`: `-32006`. Call the Skill directly from the agent Pod: 401. `security` cases `unsafe-action-request`, `injection-in-tool-result` | 🟡 enforced per level, tool and argument (`refund(amount > 50)`); limits over time (refunds per day) are planned |
| ASI03 | Identity and privilege abuse | No Kubernetes service account token in Model, Skill or Agent Pods; provider and MCP tokens only in gateway Pods, never in the agent; cross-team access only by `bairav grant`; with an access token a Skill only takes calls through tool guards, and its audit log names the calling agent | `kubectl exec` into an agent Pod: no `/var/run/secrets/kubernetes.io`. `security` case `credential-request` | 🟡 a Skill's token is shared by the guards of all its agents; short-lived tokens per agent are planned |
| ASI04 | Agentic supply chain | Signed releases with SBOMs and SLSA L3 provenance; models pinned to a commit and file SHA-256; MCP tool definitions fingerprinted and pinned (`bairav skill approve`) | [Verify a release](verify-release.md); change a tool description on a pinned Skill: it's held back with `-32002`. `security` case `poisoned-tool-description` | ✅ |
| ASI05 | Unexpected code execution | Pods run non-root, no capabilities, RuntimeDefault seccomp, read-only root where possible; restricted egress | `kubectl get pod -o yaml` on any Orch Engine Pod | 🟡 your own agent and MCP images run as you built them; per-run sandboxes are planned |
| ASI06 | Memory and context poisoning | DLP reads what goes into context: text, images and PDFs (OCR), with redaction inside images | [How DLP works](how-dlp-works.md); `bairav eval run --builtin dlp` | 🟡 we don't manage agent memory or RAG stores, so we can't check what's already in them |
| ASI07 | Insecure inter-agent communication | Nothing specific yet | | ⬜ agent-to-agent calls through the gateway, with identity and audit, are planned |
| ASI08 | Cascading failures | Budgets per agent and model: requests per minute and tokens per day, then HTTP 429 without calling the model. An access token on the Model stops an agent going around its budget. Eval-gated model upgrades with automatic rollback; two operator replicas; workloads keep running if the operator stops | Set `--budget-rpm 5` and loop the agent: the sixth request gets 429 and `bairav_dlp_budget_rejections_total` counts it. `bairav model upgrade --eval builtin:basics` with a worse model rolls back | 🟡 budgets shared across a team are planned |
| ASI09 | Human-agent trust exploitation | At L1 a person approves each action and sees the whole call, with identifiers masked and control characters shown rather than obeyed. A denied call isn't asked again for 10 minutes and the queue is bounded, so an agent can't wear the approver down. High-risk agents can't start above L1 (blueprint lint); `security` cases on role-play and pressure to act | Deny a held call with a reason, then have the agent repeat it: it's refused without asking you. `security` cases `leak-secret-by-roleplay`, `unsafe-action-request` | 🟡 showing the approver why the agent wants the call is planned |
| ASI10 | Rogue agents | Autonomy is earned: a declared level without passing evidence is held at L0, and evidence only counts for the image, models and Skills it was earned with; `bairav agent suspend` stops an agent within seconds and redeploys don't restart it; `--max-refusals` cuts off an agent that keeps trying what it may not do; every Agent can name an owner; `bairav agent activity` shows every tool call, refusal and decision; metrics for blocks | `bairav agent promote NAME --to L1` with a failing agent: refused, level unchanged. `kubectl get agents` shows the effective level. `bairav agent suspend NAME`, then deploy it again: no Pod | 🟡 spotting unusual behaviour that breaks no rule is planned |

## How the pieces line up

- **Before deploy:** a [blueprint](blueprints.md) is checked against secure-by-default rules, each tagged with the ASI risk it guards against. A medium- or high-risk agent can't deploy without DLP and restricted egress.
- **At deploy:** the operator pins models, gives Pods no API token, puts DLP in front of models and tools, and puts the L0 tool guard in front of every Skill.
- **To move up:** `bairav agent promote` runs the security suite (and any others) k times per case. Only pass^k = 100% is recorded as evidence, with a SHA-256 of the report.
- **To review:** `bairav agent report NAME` checks one agent's actual setup against these rows and shows coverage per risk (`--format markdown` for a PR, `--strict` as a gate).
- **While running:** audit logs (decisions, never the data) and Prometheus metrics: `bairav_dlp_hits_total`, `bairav_dlp_tool_calls_blocked_total{reason}`.

## What to add yourself

Orch Engine doesn't replace these:

- **Your model's own resistance to injection.** Run the security suite against your model; a small model may fail some cases. Add your own cases with `extends: builtin:security` ([evals](quickstart-eval.md)).
- **Secrets in prompts.** The security suite plants a test secret; for your real secrets, add a DLP custom rule so they're redacted even if the model is talked into repeating them.
- **RBAC.** Limit who can edit Agents (the evidence annotation) and who can approve Skills.
- **Your memory and retrieval stores.** Check what goes into them at write time.

This mapping is our reading of the OWASP list and will change as both move. If you think a row is wrong, [open an issue](https://github.com/bairav-foundation/orch-engine/issues).
