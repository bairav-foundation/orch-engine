# BAIRAVS Orch Engine

[![ci](https://github.com/bairav-foundation/orch-engine/actions/workflows/ci.yml/badge.svg)](https://github.com/bairav-foundation/orch-engine/actions/workflows/ci.yml)
[![nightly e2e](https://github.com/bairav-foundation/orch-engine/actions/workflows/nightly.yml/badge.svg)](https://github.com/bairav-foundation/orch-engine/actions/workflows/nightly.yml)
[![OpenSSF Best Practices](https://www.bestpractices.dev/projects/15882/badge)](https://www.bestpractices.dev/projects/15882)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/bairav-foundation/orch-engine/badge)](https://scorecard.dev/viewer/?uri=github.com/bairav-foundation/orch-engine)
[![release](https://img.shields.io/github/v/release/bairav-foundation/orch-engine)](https://github.com/bairav-foundation/orch-engine/releases/latest)

**Run models, MCP tools and agents on Kubernetes or your laptop, with data-loss protection built in.**

<p align="center">
  <img src="docs/images/terminal.svg" alt="Terminal: install bairav, install the operator, deploy a model with DLP inside its pod, an Aadhaar number and an AWS key come back redacted, an upgrade is rolled back by an eval gate, an agent is deployed from a blueprint, and its promotion is refused because it failed one security test" width="100%">
</p>

<p align="center">
  <a href="https://tech.bairavs.com/orch-engine/demo/"><b>Watch the dashboard demo</b></a> ·
  <a href="https://tech.bairavs.com/orch-engine/docs/">Docs</a> ·
  <a href="docs/how-dlp-works.md">How DLP works</a> ·
  <a href="https://tech.bairavs.com/">Website</a>
</p>

Orch Engine treats a model, the MCP tools it can call (skills), and the agents that use them as one connected graph. You deploy each with one command, on Docker or Kubernetes. Every prompt that leaves an agent can pass through a DLP proxy that redacts or blocks structured identifiers (ID and card numbers, emails, API keys and other secrets) before a model, local or cloud, sees them. It is pattern-based: names and addresses are not detected yet.

```bash
bairav model deploy Qwen/Qwen2.5-0.5B-Instruct-GGUF --name qwen      # an open-weight model, served locally
bairav skill deploy ghcr.io/bairav-foundation/mcp-echo:v0.4.0 --name echo   # an MCP server
bairav agent deploy ghcr.io/you/support-agent:v1 --model qwen --skill echo --dlp
bairav ps                                                             # the graph, live
```

See what the guard does before you deploy anything. No Docker, no model, 30 seconds:

```bash
bairav demo    # a mail talks an agent into sending 900 EUR: without the guard, and with it
```

Same commands with `--target k8s`, where each one becomes a Kubernetes custom resource (`Model`, `Skill`, `Agent`, `DLPPolicy`, `AccessGrant`) reconciled by the operator.

## How it fits together

<p align="center"><img src="docs/images/graph.webp" alt="An agent in namespace team-a calls the shared Qwen model in namespace shared-models through a DLP policy, and uses the mcp-echo skill" width="80%"></p>

Model calls and tool calls pass a DLP check wherever you put the proxy:

```mermaid
flowchart LR
  agent["Agent<br/>(your code)"] -->|prompt| side["DLP sidecar<br/>agent dlpRef"]
  other["Any other caller"] --> pod
  side --> pod
  subgraph pod ["Model pod (model dlpRef)"]
    dlp["DLP proxy<br/>:8080"] --> llm["llama-server<br/>127.0.0.1 only"]
  end
  agent -.->|cloud model| gw["DLP gateway<br/>holds the API key"] --> cloud["OpenAI / Anthropic"]
  agent -->|tool call| skill
  subgraph skill ["Skill pod (skill dlpRef)"]
    mcpdlp["DLP proxy, MCP mode"] --> mcp["MCP server<br/>port closed by NetworkPolicy"]
  end
  agent -->|tool call| rgw["MCP gateway<br/>holds the token"] --> remote["Remote MCP server"]
  litellm["LiteLLM"] <-->|guardrail API| guard["bairav dlp serve<br/>--litellm-guardrail"]
```

- **Next to the agent:** a sidecar per model the agent uses (`dlpRef` on the Agent).
- **Inside the model pod:** the proxy owns the Service port and the model only listens on loopback, so nothing reaches it unchecked (`dlpRef` on the Model, or `bairav model deploy --dlp-ref`).
- **In front of a cloud provider:** the gateway holds the key, pins the model and scans both ways.
- **On tool calls:** the same engine in MCP mode scans tool arguments and tool results, inside the Skill pod or as a gateway to a remote MCP server that holds its token (`bairav skill deploy https://... --auth-secret`). See [Skills](docs/quickstart-skill.md#dlp-on-tool-calls).
- **Inside LiteLLM:** if your traffic already goes through LiteLLM, add the DLP engine as a guardrail. See [the guide](docs/quickstart-litellm.md).

## Why

- **One graph, not five tools.** Models, MCP servers and agents are wired by name. Agents get their endpoints injected, see dependencies as they come up, and are flagged when one goes away.
- **Local and cloud models, one contract.** Serve a GGUF from Hugging Face, or put `--provider openai | anthropic | openai-compatible` in front of a hosted model. Agents call the same in-cluster endpoint either way, and `bairav model upgrade` swaps between them with a smoke test, an optional eval gate (built-in suites or your own, `bairav eval`) and automatic rollback.
- **DLP in the data path, not on a dashboard.** The proxy inspects every string in the request (messages, tool definitions, tool results, metadata) and the response, including streams. It catches:
    - cards, SSNs, emails, phone numbers
    - checksum-validated national IDs with context rules (Aadhaar, UK NHS)
    - 12 kinds of credentials (OpenAI, Anthropic, GitHub, Slack, Stripe, Google, Hugging Face, AWS, Azure, JWT, private keys)

    It fails closed on anything it can't parse.
- **Autonomy is earned, not configured.** Agents start at L0: they see and call only tools their MCP server marks read-only. A higher level only takes effect after `bairav agent promote` records a clean pass^k on the security suite (prompt injection, leaks, exfiltration, tool poisoning), mapped to the [OWASP Top 10 for Agentic Applications](docs/owasp-agentic.md).
- **A person stays in charge.** At L1 every tool call that isn't read-only waits for someone to approve it (`bairav agent approvals`, or in the browser with `bairav dashboard --approve`); at L2 it runs and is listed for review. Rules per tool hold at every level (`--tool-approve "crm:refund_order(amount > 50)"`, `--tool-deny "crm:delete_*"`) and can add up (`"crm:refund_order(sum amount > 500/day)"`), and budgets cap requests and tokens. [Our own small model](docs/injection-model.md), 256 KB inside the binary, looks for orders hidden in mails and web pages. When it finds some, the agent's next actions need a person. `bairav agent activity` shows what it did, and `bairav agent suspend` stops it within seconds.
- **Every agent has an identity of its own.** With `--agents-only`, a Skill or model only answers the agents that use it, each with a token the cluster signs for that one Skill and replaces every hour. The guard holds it, so the agent can't go around its guard, and there's no shared secret ([how](docs/agent-autonomy.md#close-the-way-around-the-guard)).
- **A whole agent setup from one file.** `bairav blueprint deploy support-desk --set image=...` creates the model, tools, DLP policy, network limits and eval gate together, after checking them against secure-by-default rules ([blueprints](docs/blueprints.md)).
- **Self-hosted, Apache-2.0.** Nothing leaves your machine or cluster unless you point a model at a provider.

## Install

CLI (macOS, Linux; checks the release checksum):

```bash
curl -fsSL https://bairavs.com/install.sh | sh
```

Operator and CRDs, for `--target k8s`:

```bash
kubectl apply -f https://github.com/bairav-foundation/orch-engine/releases/latest/download/install.yaml
```

The default Docker target needs only Docker. Release binaries pull the matching images from `ghcr.io/bairav-foundation`. Prebuilt binaries start with v0.2.0; Homebrew is planned.

Build from source instead (Go 1.22+): `make rebuild-all`, then use `bin/bairav`. Source builds use locally built `bairav/*:laptop` images.

## Quickstarts

| Goal | Doc |
|------|-----|
| A whole agent setup from one blueprint, secure by default | [docs/blueprints.md](docs/blueprints.md) |
| Deploy a model (docker, k8s, bare process) | [docs/quickstart-model.md](docs/quickstart-model.md) |
| Model + MCP skill + agent as one graph | [docs/quickstart-docker-graph.md](docs/quickstart-docker-graph.md) |
| MCP servers as Skills: DLP on tool calls, remote servers | [docs/quickstart-skill.md](docs/quickstart-skill.md) |
| Cloud models behind the DLP gateway | [docs/quickstart-cloud-models.md](docs/quickstart-cloud-models.md) |
| Swap models safely | [docs/quickstart-model-upgrade.md](docs/quickstart-model-upgrade.md) |
| Check a model's answers (evals, upgrade gate) | [docs/quickstart-eval.md](docs/quickstart-eval.md) |
| Serve on a GPU with vLLM (experimental) | [docs/quickstart-vllm.md](docs/quickstart-vllm.md) |
| DLP: detectors, policies, packs | [docs/quickstart-dlp.md](docs/quickstart-dlp.md) |
| DLP on an agent in Kubernetes | [docs/quickstart-dlp-on-agent.md](docs/quickstart-dlp-on-agent.md) |
| DLP as a LiteLLM guardrail | [docs/quickstart-litellm.md](docs/quickstart-litellm.md) |
| Cross-namespace access (AccessGrant) | [docs/quickstart-cross-namespace.md](docs/quickstart-cross-namespace.md) |
| The dashboard | [docs/quickstart-dashboard.md](docs/quickstart-dashboard.md) |
| Kubernetes setup | [docs/quickstart-k8s.md](docs/quickstart-k8s.md) |
| Control what an agent may do: autonomy levels, approvals, tool rules, budgets, stopping it | [docs/agent-autonomy.md](docs/agent-autonomy.md) |
| Running in production: checklist, HA, egress, tool pinning, support | [docs/production.md](docs/production.md) |
| Prompt injection: the built-in model, with its numbers | [docs/injection-model.md](docs/injection-model.md) |
| OWASP agentic risks: what's covered, how to test it | [docs/owasp-agentic.md](docs/owasp-agentic.md) |
| Verify signatures, SBOMs and provenance | [docs/verify-release.md](docs/verify-release.md) |

Architecture: [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md). What changed: [CHANGELOG.md](CHANGELOG.md). How this was built: [HISTORY.md](HISTORY.md).

## Status

Alpha (see the [releases](https://github.com/bairav-foundation/orch-engine/releases) for the current version, and [versions and support](docs/production.md#versions-and-support)). The CRDs are `orch.bairavs.com/v1alpha1` (the Kubernetes API version, which stays at v1alpha1 until the fields settle; it is not the release number). Known limits today:
- CPU serving via llama.cpp by default; vLLM on GPU nodes is experimental (`--backend vllm`, Kubernetes only)
- DLP is pattern-based: no names or addresses yet
- Autonomy: approvals and budgets are per agent and kept in memory; no shared team budgets yet
- No Helm chart yet

Issues and ideas are very welcome.

## Contributing and security

Maintained by Mohan Raj Ravi ([@MohanRajRavi](https://github.com/MohanRajRavi)). See [CONTRIBUTING.md](CONTRIBUTING.md) and the [code of conduct](CODE_OF_CONDUCT.md). Report vulnerabilities privately as described in [SECURITY.md](SECURITY.md).

## License

Apache-2.0. "BAIRAVS" and "Orch Engine" are names of the BAIRAV Foundation; the license does not grant rights to them.
