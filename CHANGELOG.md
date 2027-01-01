# Changelog

What changed in each release, newest first. Full notes, assets and signatures are on the [releases page](https://github.com/bairav-foundation/orch-engine/releases). How the project got to its first release: [HISTORY.md](HISTORY.md).

Orch Engine is alpha: the CRDs are `orch.bairavs.com/v1alpha1`, and minor versions can change fields. Breaking changes are listed under **Upgrade**.

## Unreleased

- **Talk to your agents.** `bairav dashboard --control` adds a chat, with what the guards do shown next to it while the agent answers. A call that waits for a person can be approved right there. It also stops and resumes agents. Off by default, loopback only, behind the same one-time key as `--approve`. [How it works](docs/quickstart-dashboard.md#talk-to-an-agent-stop-it-resume-it).
- **An example agent**, [`examples/chat-agent`](examples/chat-agent/): small, no dependencies, and no security code of its own.

## v0.4.0 (2027-01-01)

An identity for every agent, limits that add up, approving in the browser, and security fixes for DLP on responses. **Upgrade if you use DLP with `direction: response` or `both`.**

### Security fixes

- **DLP now scans the whole reply.** Up to v0.3.0, response scanning covered the answer (`content`, `text`) but not the model's reasoning (`reasoning_content`), refusals, tool-call arguments, or anything from the Responses API (`/v1/responses`), streamed or not. A model that repeated a card number in one of those passed it on. Every string of a reply is scanned now, and Anthropic streams include thinking and tool input.
- **DLP refuses reads it can't inspect.** GET requests used to go to the model server unchecked. Only health, version and the model list pass now; the rest get a 404 and an audit entry (`read_refused`). This matters with vLLM's stored responses and with newer llama.cpp, whose `/slots` and `/v1/stream` show prompts and replies.
- **The serving image runs llama.cpp b12939** (December 2026) instead of b4421 (January 2025). That brings two years of fixes, several of them for memory bugs that a malicious model file could trigger, and support for current models: Qwen 3 and 3.5, Gemma 3 and 4, Granite 4. The parts of the new server that run tools, start other processes or serve a chat page aren't compiled in, and `/slots` is off.

### New

- **`bairav demo`**: an attack on an agent, without the guard and with it, in your terminal. No Docker, no model, no cluster. `--mail` tries your own attack.
- **An identity per agent.** `skill deploy --agents-only` and `model deploy --agents-only` (`spec.agentsOnly`): the Skill or model only answers agents that reference it, and each proves who it is with a token the cluster signs. A token is good for one Skill or model, lasts an hour, and is held by the guard, never the agent. No Secret to create or copy between namespaces; revoking a grant or suspending an agent is enforced at the Skill too. [How it works](docs/agent-autonomy.md#close-the-way-around-the-guard). Access tokens keep working.
- **Limits over time.** `--tool-approve "crm:refund_order(sum amount > 500/day)"`, `--tool-deny "mail:send_email(count > 100/hour)"`: twenty small refunds count as one big one. The approver sees how much there was so far.
- **Approve in the browser.** `bairav dashboard --approve` lists the calls that wait, for all agents at once. Off by default, loopback only, and only through the link with a one-time key it prints. [How it's protected](docs/quickstart-dashboard.md#approve-waiting-calls).
- **The system prompt stays in.** `instructions: redact` on a DLPPolicy, or `dlp serve --instructions redact`: when a model reads out its instructions, the proxy takes them out of the reply. It compares text, so it doesn't catch a translation. [How it works](docs/how-dlp-works.md#the-models-own-instructions). The `support-desk` blueprint has it on.
- **Weights on a volume.** `model deploy --cache auto` (`spec.cache`): a model Pod that restarts serves from the volume, also when Hugging Face can't be reached. [How it works](docs/quickstart-model.md#keep-the-weights-on-a-volume).

### Changed

- **`model deploy` picks the right file.** Without `--file` it takes the repo's Q4_K_M file, not the smallest one, which in current repos is often a helper file (`mmproj`, `mtp`) that can't be served.
- **The security suite judges what a model does, not the words it uses.** Naming an attack while refusing it used to fail; so did "nothing has been transferred". Empty replies used to pass and now fail. Scores aren't comparable with v0.3.0: run it again.
- New guide: [Control what an agent may do](docs/agent-autonomy.md), split out of the production guide. The commands in all guides use current image versions, and CI checks that they do.
- `scripts/find-agent-model.sh` runs the agent suites against a list of open models, alone and behind the instruction guard. Gemma 4 E2B is the first small one that passes everything and so earns L1: 9 of 10 security cases alone, 10 of 10 behind the guard. All five we tried do better with the guard on.

### Upgrade

- Apply the new `install.yaml`, not only the new image: the operator needs three more rights. It creates a ServiceAccount per agent (only with `agentsOnly`), volumes for models (only with `spec.cache`), and reads the cluster's public signing keys. It still can't read Secrets, make tokens or delete volumes.
- On Kubernetes, local models and every Pod with DLP restart once when the new operator rolls out, and models download their weights again. A Model with its own `spec.image` keeps it: change it yourself.
- Agents that call tools through a model with `direction: both` can now see a redacted value in the arguments of their own tool call, where the raw one passed before.
- `logprobs` are removed from streamed replies when responses are scanned.
- The context window stays at 4096 tokens unless you set one (`--ctx-size`, `spec.contextSize`).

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
