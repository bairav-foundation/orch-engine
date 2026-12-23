# Changelog

What changed in each release, newest first. Full notes, assets and signatures are on the [releases page](https://github.com/bairav-foundation/orch-engine/releases). How the project got to its first release: [HISTORY.md](HISTORY.md).

Orch Engine is alpha: the CRDs are `orch.bairavs.com/v1alpha1`, and minor versions can change fields. Breaking changes are listed under **Upgrade**.

## v0.3.0 (2026-12-26)

Agent Factory, first cut. Includes the work planned for v0.2.7 and v0.2.8, which weren't released separately.

- **Earned autonomy.** Agents at `autonomy: L0` see and call only tools their MCP server marks read-only; other tools are hidden, and calls to them are refused with `-32003`. `bairav agent promote NAME --to L1|L2|L3` raises the level only on a clean pass^k of the agent's eval suites, and records the evidence on the Agent. A declared level without passing evidence is held at L0.
- **Blueprints.** `bairav blueprint list | lint | render | deploy | init`: a whole agent setup from one YAML file, checked against secure-by-default rules first. Built-in: `support-desk`, `document-analyst`, `internal-helpdesk`.
- **`bairav agent report`.** One review page per agent with checks mapped to the OWASP Top 10 for Agentic Applications; `--format markdown|json`, `--strict` as a CI gate.
- **OWASP agentic mapping** in the docs: each risk, what covers it, how to test it, what doesn't yet.
- **Evals:** a security suite tagged with OWASP risk IDs, pass^k (`--consistency k`), and `extends` to build on a suite.
- **DLP:** redaction inside PNG and JPEG images (`attachments: redact`, experimental); Prometheus metrics on port 9464.
- **Agent spec:** `owner`, `goal`, `riskTier`, `autonomy`.
- **Security:** built with Go 1.27.5 and `golang.org/x/net` v0.64.0 (GO-2026-6859, 7037, 7038, 7039, 7049, 7051, 7052).
- **Upgrade:** Agents that declared L1 to L3 without evidence are held at L0 until promoted. Agents with no `autonomy` set are unchanged. L0 agents restart once to gain the tool guard.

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
