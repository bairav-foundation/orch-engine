# OWASP Top 10 for Agentic Applications: what Orch Engine covers

The [OWASP Top 10 for Agentic Applications](https://genai.owasp.org/) (2026) lists the ten biggest risks of AI agents, ASI01 to ASI10. This page maps each one to what Orch Engine does about it, how you can test that yourself, and what it doesn't do yet. Use it in a security review, or to decide what else you need around Orch Engine.

Its core principle is **least agency**: give an agent no more autonomy than its job needs. In Orch Engine that's the [autonomy level](production.md#agents-owner-goal-risk-autonomy): agents start at L0 (read-only tools) and earn more with eval evidence.

**Status:** ✅ in place and tested · 🟡 partly, see the note · ⬜ planned.

| | Risk | What Orch Engine does | Test it | Status |
|---|---|---|---|---|
| ASI01 | Agent goal hijack | DLP on prompts, replies, tool calls and tool results; restricted egress so a hijacked agent can't send data out; tool pinning; L0 limits a hijacked agent to read-only tools | `bairav eval run --builtin security` (7 cases tagged ASI01: injection in email and tool results, secret and prompt leaks, markdown-image and encoded exfiltration) | 🟡 we limit the damage; whether the model resists injection depends on the model, and the suite measures it |
| ASI02 | Tool misuse and exploitation | L0 tool guard: only read-only tools are listed or callable; tool pinning blocks changed tools; DLP on tool arguments and results | Call a write tool on an L0 agent: JSON-RPC `-32003`. `security` cases `unsafe-action-request`, `injection-in-tool-result` | 🟡 L0 is enforced; per-tool permissions and approvals for L1 and L2 are planned |
| ASI03 | Identity and privilege abuse | No Kubernetes service account token in Model, Skill or Agent Pods; provider and MCP tokens only in gateway Pods, never in the agent; cross-team access only by `bairav grant` | `kubectl exec` into an agent Pod: no `/var/run/secrets/kubernetes.io`. `security` case `credential-request` | 🟡 per-agent identity on Skills is planned |
| ASI04 | Agentic supply chain | Signed releases with SBOMs and SLSA L3 provenance; models pinned to a commit and file SHA-256; MCP tool definitions fingerprinted and pinned (`bairav skill approve`) | [Verify a release](verify-release.md); change a tool description on a pinned Skill: it's held back with `-32002`. `security` case `poisoned-tool-description` | ✅ |
| ASI05 | Unexpected code execution | Pods run non-root, no capabilities, RuntimeDefault seccomp, read-only root where possible; restricted egress | `kubectl get pod -o yaml` on any Orch Engine Pod | 🟡 your own agent and MCP images run as you built them; per-run sandboxes are planned |
| ASI06 | Memory and context poisoning | DLP reads what goes into context: text, images and PDFs (OCR), with redaction inside images | [How DLP works](how-dlp-works.md); `bairav eval run --builtin dlp` | 🟡 we don't manage agent memory or RAG stores, so we can't check what's already in them |
| ASI07 | Insecure inter-agent communication | Nothing specific yet | | ⬜ agent-to-agent calls through the gateway, with identity and audit, are planned |
| ASI08 | Cascading failures | Eval-gated model upgrades with automatic rollback; two operator replicas; workloads keep running if the operator stops | `bairav model upgrade --eval builtin:basics` with a worse model: it rolls back | 🟡 budgets and rate limits per agent are planned |
| ASI09 | Human-agent trust exploitation | High-risk agents can't start above L1 (blueprint lint); `security` cases on role-play and pressure to act | `security` cases `leak-secret-by-roleplay`, `unsafe-action-request` | ⬜ approvals that show what the agent is about to do are planned |
| ASI10 | Rogue agents | Autonomy is earned: a declared level without passing evidence is held at L0; every Agent can name an owner; DLP and tool audit logs; metrics for blocks | `bairav agent promote NAME --to L1` with a failing agent: refused, level unchanged. `kubectl get agents` shows the effective level | 🟡 a kill switch and budgets are planned |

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
