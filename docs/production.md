# Running in production

What to set up before Orch Engine carries real traffic, what it already does for you, and what it doesn't do yet. Orch Engine is **alpha**: read [Versions and support](#versions-and-support) first.

## Checklist

| | What | How |
|---|---|---|
| ☐ | Kubernetes 1.28 or later | The CRDs use CEL validation rules; older API servers reject them |
| ☐ | Install from a verified release | [Verify what you install](verify-release.md); deploy images by digest |
| ☐ | Operator HA | On by default from v0.2.1: two replicas, leader election, a PodDisruptionBudget |
| ☐ | A CNI that enforces NetworkPolicy | Calico, Cilium, or k3s' default. Without it, the policies below are created but do nothing |
| ☐ | DLP inside every shared Model | `bairav model deploy ... --dlp-ref <policy>`: the model then listens on localhost only, so no caller skips DLP |
| ☐ | DLP and tool pinning on every Skill | `--dlp-ref` on image Skills (remote Skills always have the proxy), then `bairav skill approve <name>` |
| ☐ | Screenshots and PDFs | If people paste images of customer data: `attachments: redact` on the DLPPolicy (reads images and PDFs, blacks out hits in images, experimental), `scan` (blocks on a hit) or `block` ([details](how-dlp-works.md#images-pdfs-and-audio)) |
| ☐ | Pinned models | Default from v0.2.1: `model deploy` pins the commit and file SHA-256. Don't use `--no-pin` in production |
| ☐ | Restricted egress for Agents and Skills | `--egress restricted` plus `--egress-allow` for what they really need |
| ☐ | Cross-team access by grant only | `bairav grant`; review grants like you review IAM |
| ☐ | Audit log shipped somewhere you keep | DLP containers write JSON lines to stdout: collect them with your log pipeline |
| ☐ | Your own images run as non-root | See [Pod security](#pod-security) |
| ☐ | Every Agent has an owner, a risk tier and `autonomy: L0` until promoted | [Agents](#agents-owner-goal-risk-autonomy), or start from a [blueprint](blueprints.md) |
| ☐ | Your OWASP agentic risks reviewed | [OWASP mapping](owasp-agentic.md): what's covered, how to test it, what isn't |

## Operator

From v0.2.1 the operator runs **two replicas with leader election**: one reconciles, the other takes over within seconds if the leader's Pod or node fails (`kubectl -n bairav-system get lease bairav-operator-leader` shows the current leader). They prefer different nodes, and a PodDisruptionBudget (`minAvailable: 1`) keeps one running during node drains.

If the operator is down, nothing that's already running stops: Models, Skills and Agents are ordinary Deployments and Services. You just can't deploy or change anything until it's back.

Sizing: each operator replica requests 100m CPU and 128 MiB and is limited to 256 MiB, which is plenty for hundreds of resources. Its metrics are on port 8081 (`/metrics`, Prometheus format) and health on 8082.

## Agents: owner, goal, risk, autonomy

Every Agent can say who answers for it, what it's for, how bad a mistake would be, and how far it may act on its own:

```bash
bairav agent deploy ghcr.io/acme/support-bot:1.4 --target k8s --model qwen --skill crm \
  --owner support-platform --goal "answer order questions from the CRM" --risk medium --autonomy L0
```

| Autonomy | Meaning |
|---|---|
| `L0` (default) | suggests only: may call read-only tools |
| `L1` | acts, with approval for each action |
| `L2` | acts; every action is recorded for review after |
| `L3` | acts unattended, within a budget |

This is OWASP's "least agency": no more autonomy than the job needs.

**Autonomy is earned.** From v0.3.0 a level above L0 only takes effect with eval evidence. `bairav agent promote` runs the agent's suites (the built-in security suite unless you name others), every case k times, and raises the level only if every case passed every time:

```bash
bairav agent promote support-bot --to L1               # k=3; L2 needs k=5, L3 k=10
bairav agent promote support-bot --to L1 --dry-run     # evaluate, change nothing
bairav agent promote support-bot --to L0               # demote, no evidence needed
```

The evidence (level, suites, k, score, time, a SHA-256 of the full report, the kube context that ran it) goes into the annotation `orch.bairavs.com/autonomy-evidence`. The operator reads it: a declared level without passing evidence for that level (or higher) is **held at L0**. `kubectl get agents` shows the effective level in the AUTONOMY column, and the `AutonomyEnforced` condition says why.

**L0 is enforced.** For an Agent at L0 the operator puts a tool guard in front of each Skill (a sidecar on `127.0.0.1:9300`, `9301`, …; the agent's skill URLs point at it). The guard only lists and allows tools the MCP server marks read-only (`annotations.readOnlyHint: true`). Other tools are hidden from `tools/list`, and calling one anyway returns JSON-RPC error `-32003` naming the tool and how to promote. Both are in the audit log (`mcp_autonomy_hidden`, `mcp_autonomy_blocked`) and in `bairav_dlp_tool_calls_blocked_total{reason="autonomy"}`.

Limits, said plainly:

- An Agent with no `autonomy` set isn't managed: nothing is enforced, so existing agents keep working. Set `--autonomy L0` to opt in.
- L1 to L3 are recorded and need evidence, but approvals (L1), review logs (L2) and budgets (L3) aren't enforced yet; that comes next. Above L0 the agent calls tools as before.
- `readOnlyHint` is the MCP server's own claim: review it when you approve a Skill. The guard is sticky, so a tool it has once seen without the mark stays blocked even if the server re-labels it later (until the agent's Pod restarts).
- Anyone who can edit the Agent can write the evidence annotation. Limit `update` on `agents.orch.bairavs.com` with RBAC, and check the `by` and `report` fields in review.
- The guard sits on the agent's path to the Skill. With restricted egress the agent can still reach the Skill's Pod directly; per-agent identity on Skills is planned.

The quickest way to get all of this right at once is a [blueprint](blueprints.md).

**Review an agent** with `bairav agent report NAME -n NAMESPACE`. One page shows:

- who owns the agent and what it's for;
- its declared and effective autonomy, and the evidence behind it;
- what guards each model and tool, and whether they're pinned;
- its egress and its upload handling;
- a list of checks, each tagged with the [OWASP agentic risk](owasp-agentic.md) it covers, and coverage per risk, including the ones nothing checks.

Gaps are things to fix before the agent carries real data; warnings are worth a look.

```bash
bairav agent report support-desk -n support                       # terminal
bairav agent report support-desk -n support --format markdown     # paste into a PR or ticket
bairav agent report support-desk -n support --strict              # exit 1 on a gap: a CI or release gate
```

## DLP metrics

Every DLP container serves Prometheus metrics on its own port (`9464`, named `metrics`; an Agent's per-Model sidecars use `9464`, `9465`, … named `metrics-1`, `metrics-2`, …), separate from the port callers use, so callers never see them. They're counts only, never data: label values are detector names, actions and attachment kinds.

| Metric | What |
|---|---|
| `bairav_dlp_requests_total{outcome}` | requests decided: `pass` (nothing found), `redact`, `block`, `audit_only` |
| `bairav_dlp_hits_total{side,label}` | hits by detector, found in the `request`, the `response` or an `attachment` |
| `bairav_dlp_attachments_total{kind,outcome}` | images, PDFs, audio, files: `scanned`, `uninspected` or `blocked` |
| `bairav_dlp_ocr_failures_total` | images or PDFs OCR couldn't read (each one was blocked) |
| `bairav_dlp_audit_write_failures_total` | audit records that couldn't be written |
| `bairav_dlp_request_duration_seconds` | histogram: time per request, upstream included |
| `bairav_dlp_ocr_duration_seconds` | histogram: time to read one image or PDF |

With the Prometheus Operator, a PodMonitor selecting `app.kubernetes.io/managed-by: bairav-operator` and port `metrics` picks them up. Locally: `bairav dlp serve --metrics-listen :9464`. A Skill's DLP proxy also serves metrics, but its NetworkPolicy only opens the proxy port: allow your Prometheus to `9464` to scrape it.

## Models

- **Memory.** A GGUF model needs roughly its file size in RAM, plus the context (KV cache). `bairav model fit REPO --memory cluster` shows what each file needs. Set `resources` on the Model to at least that, or the node will evict the Pod under pressure.
- **Upgrades.** `bairav model upgrade` with the default `surge` strategy runs old and new side by side until the new one is Ready, so plan memory for both. Add `--eval builtin:basics` (or your own `--eval suite.yaml`) so a worse model is rolled back automatically ([Upgrade a model](quickstart-model-upgrade.md)).
- **Pinning.** `bairav model deploy` resolves the revision to a commit and records the file's SHA-256. The serving container checks the hash on every start: a changed or tampered file is downloaded again or refused. Re-run `model deploy` (or `model upgrade`) to move to a newer version on purpose.
- **Restarts re-download.** Weights live in the Pod (emptyDir) and are downloaded again after a restart. A persistent cache is planned; until then, budget the download time and Hugging Face bandwidth.

## Network

**Restricted egress** (`spec.egress.mode: restricted`, or `--egress restricted` on `agent deploy` / `skill deploy`) gives the workload a NetworkPolicy that allows only:

- DNS (port 53),
- the Pods of its own Models and Skills, in their namespaces,
- the IP ranges you list in `spec.egress.allow` (`--egress-allow 203.0.113.7/32:443`).

Everything else outbound is dropped, so a compromised agent or tool can't send data or stolen credentials anywhere. NetworkPolicy works on IP ranges, not hostnames: for a SaaS API, use its published ranges or send it through an egress proxy and allow the proxy. A remote Skill's gateway needs its MCP server's range in `allow`.

Redeploying without `--egress` keeps the current setting; pass `--egress open` to remove it.

**Inbound**: a Model with `dlpRef` only accepts traffic through its DLP proxy (the model itself listens on localhost). An image Skill with `dlpRef` gets a NetworkPolicy that leaves only the proxy's port open.

## MCP tools

MCP servers describe their tools to the model, and the model follows those descriptions. A server that changes a description after you started using it can steer your agent: "tool poisoning", or a "rug pull" when it happens later.

The MCP proxy (in front of every remote Skill, and every image Skill with a `dlpRef`) fingerprints each tool's name, description and input schema:

- **Without a pin** it trusts the first version it sees and blocks any later change for as long as it runs.
- **With a pin** (`bairav skill approve <name>`) only the approved tools, unchanged, get through; anything new or changed is held back until you review and approve again.

A held-back tool returns a JSON-RPC error (`-32002`) that names it and says how to approve, and every tool list the proxy sees is in its audit log.

## Pod security

What Orch Engine runs itself (the operator, the serving image, DLP proxies and gateways) runs as non-root, with no Linux capabilities, no privilege escalation, a RuntimeDefault seccomp profile, and a read-only root filesystem where the process allows it. Model, Skill and Agent Pods get **no Kubernetes service account token**: none of them call the Kubernetes API, and a token in a compromised Pod is a common way into a cluster.

**Your own images** (the agent, and image Skills' MCP servers) run as you built them. For the Pod Security "restricted" level, build them to run as a non-root user. A `securityContext` field on Agent and Skill is planned.

## Secrets

- Cloud provider keys live in a Secret that only the DLP gateway Pod reads; agents never see them, and the gateway removes any key a caller sends.
- A remote MCP server's token lives in a Secret read only by its gateway; agents can't swap in their own.
- Hugging Face tokens for gated models: `spec.hfTokenSecretRef` on the Model.

The operator itself has no permission to read Secrets: the kubelet resolves them into the Pods that reference them.

## Versions and support

- **Alpha.** The CRDs are `orch.bairavs.com/v1alpha1`. Fields can change between minor versions (0.2 → 0.3); patch releases (0.2.0 → 0.2.1) only add optional fields and fix bugs, so existing resources keep working. Breaking changes are listed in the release notes with the steps to move.
- **Supported versions:** the latest release gets fixes, including security fixes. Upgrade by applying the new `install.yaml` and installing the new CLI. The operator rolls first; workloads restart only when the new version changes their Pod template, and the release notes say when. **v0.2.1 does:** every Model, Skill and Agent Pod restarts once (new security settings), and models download their weights again, so upgrade in a quiet hour.
- **Security reports:** acknowledged within 3 days, fix or plan within 14 days for confirmed issues ([SECURITY.md](../SECURITY.md)).
- **Help:** [GitHub Discussions](https://github.com/bairav-foundation/orch-engine/discussions) for questions, issues for bugs. There's no paid support yet; for a production evaluation, write to hello@bairavs.com.
- **Testing:** every change runs the unit tests, `govulncheck` and lint in CI; every night a real k3d cluster runs the DLP and MCP smoke tests ([nightly workflow](../.github/workflows/nightly.yml)).

## Not there yet

Said plainly, so you can plan around it:

- No persistent model cache (weights re-download after a Pod restart).
- One replica per Model, no autoscaling.
- No `securityContext` override for your own agent and skill containers.
- DLP detects structured identifiers (IDs, card numbers, keys, emails), not names or addresses.
- DLP reads images and PDFs only with `attachments: scan` or `redact` (experimental); redaction blacks out hits in PNG and JPEG images, other formats with a hit are blocked. Audio and other files aren't read.
- Autonomy: only L0 is enforced; approvals, review logs and budgets for L1 to L3 are planned.
- vLLM support is experimental and not tested in CI (no GPU runner).
- No Helm chart yet: `install.yaml` is plain manifests.
