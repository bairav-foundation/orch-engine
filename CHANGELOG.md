# Changelog

What changed in each release, newest first. Full notes, assets and signatures are on the [releases page](https://github.com/bairav-foundation/orch-engine/releases). How the project got to its first release: [HISTORY.md](HISTORY.md).

Orch Engine is alpha: the CRDs are `orch.bairavs.com/v1alpha1`, and minor versions can change fields. Breaking changes are listed under **Upgrade**.

## v0.3.0 (2026-12-25)

Agent Factory: autonomy an agent has to earn, and people who stay in charge of it. Includes the work planned for v0.2.7 and v0.2.8, which weren't released separately.

- **Earned autonomy.** `bairav agent promote NAME --to L1|L2|L3` raises an agent's level only on a clean pass^k of its eval suites, and records the evidence. Without it, or after a change of image, models or Skills, the agent runs at L0.
    - **L0:** only tools their MCP server marks read-only are listed or callable (`-32003`).
    - **L1:** every other call waits until a person approves it: `bairav agent approvals NAME`. No answer means no.
    - **L2:** calls go ahead and are listed for review.
    - **L3:** unattended, within a budget.
- **Rules for single tools**, at every level: `--tool-deny "crm:delete_*"`, `--tool-approve "crm:refund_order(amount > 50)"`, `--tool-allow`.
- **On alert after a prompt injection.** Our own small model, built into the binary (256 KB, no GPU, no network), checks tool results for orders to the agent. With `--on-injection ask`, everything the agent does next waits for a person, on all its Skills, at any level. `--tool-outside "mail:read_*"` does the same after every read from strangers, whatever the text says. [What it catches and misses](docs/injection-model.md). `bairav dlp injection FILE` checks any text.
- **Budgets:** `--budget-rpm` and `--budget-tokens-per-day`, then HTTP 429 without calling the model.
- **Stopping an agent:** `bairav agent suspend NAME` (or `--all`) ends its Pods within seconds, and redeploys don't restart it. `--max-refusals N` cuts off an agent that keeps trying what it may not do.
- **What did it do?** `bairav agent activity NAME`: every tool call, refusal and decision. The dashboard shows it live, with each agent's level and rules.
- **Access tokens:** `skill deploy --access-secret` and `model deploy --access-secret`. The Skill or Model then only answers its agents' sidecars, so an agent can't go around its level, rules or budget, and nothing else in the cluster can spend a cloud model's key.
- **Blueprints.** `bairav blueprint list | lint | render | deploy | init`: a whole agent setup from one YAML file, checked against secure-by-default rules first. Built-in: `support-desk`, `document-analyst`, `internal-helpdesk`.
- **`bairav agent report`.** One review page per agent with checks mapped to the OWASP Top 10 for Agentic Applications; `--format markdown|json`, `--strict` as a CI gate.
- **OWASP agentic mapping** in the docs: each risk, what covers it, how to test it, what doesn't yet.
- **Evals:** a security suite tagged with OWASP risk IDs, pass^k (`--consistency k`), and `extends` to build on a suite.
- **DLP:** redaction inside PNG and JPEG images (`attachments: redact`, experimental); Prometheus metrics on port 9464.
- **Fixed:** redeploying a Skill dropped its approved tools and DLP policy, and redeploying an Agent dropped its DLP policy. They stay until a flag removes them.
- **Security:** a tool call with its JSON keys in another case (`"Method"`), with duplicate keys, or in a second message in the same body could get past tool pinning (since v0.2.1) to a server that reads JSON loosely. The MCP proxy now refuses the first and forwards only what it checked.
- **Security:** built with Go 1.27.5 and `golang.org/x/net` v0.64.0 (GO-2026-6859, 7037, 7038, 7039, 7049, 7051, 7052).
- **Upgrade:** Agents that declared L1 to L3 without evidence are held at L0 until promoted. L1 agents need `--approver-secret`, or every tool call that isn't read-only is refused. Agents with no `autonomy` set are unchanged. L0 to L2 agents restart once to gain the tool guard.

## v0.2.6 (2026-11-21)

- DLP reads PDFs in `attachments: scan`: the text layer, and OCR for scanned pages (experimental).

## v0.2.5 (2026-11-14)

The v0.2.4 code, released: v0.2.4's build failed while publishing images, and tags are never moved.

- DLP reads screenshots with OCR inside your cluster (`attachments: scan`, experimental): a hit blocks the request.
- `bairav model fit`: which model, and which file of it, runs on your GPU or Mac.

## v0.2.3 (2026-11-01)

- Images, PDFs and audio are never passed silently: recorded as uninspected, or blocked with `attachments: block`.
- Built-in eval suites (`basics`, `json`, `privacy`, `dlp`), no YAML to write; JUnit and markdown reports for CI.

## v0.2.2 (2026-10-30)

- SLSA Build Level 3 provenance for every release asset.
- Newer Go and Kubernetes libraries; gosec, CodeQL and coverage in CI.

## v0.2.1 (2026-10-24)

- MCP tool pinning against tool poisoning (`bairav skill approve`).
- Models pinned to a commit and file SHA-256, checked on every start.
- No Kubernetes token in workload Pods; restricted egress for Agents and Skills.
- Operator HA: two replicas, leader election, a PodDisruptionBudget.
- **Upgrade:** every Model, Skill and Agent Pod restarts once.

## v0.2.0 (2026-10-18)

First public release: Models, Skills, Agents, DLPPolicy and AccessGrant on Kubernetes or Docker; DLP inside the model Pod, on tool calls and as a LiteLLM guardrail; cloud models behind a DLP gateway; `bairav eval` and eval-gated model upgrades; signed releases with SBOMs.
