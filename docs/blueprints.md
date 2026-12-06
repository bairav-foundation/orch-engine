# Blueprints: a whole agent setup from one file

A blueprint describes an agent and everything around it in one YAML file: its models, its tools (MCP servers), its DLP policy, its network limits, the eval suites it must pass and its autonomy level. You bring the agent image; the blueprint brings the rest, secure by default.

```bash
bairav blueprint list
bairav blueprint deploy support-desk --set image=ghcr.io/acme/support-bot:1.4
```

That creates a DLPPolicy, a Model, a Skill and an Agent, labelled with the blueprint's name. The agent starts at **L0**: it can only call tools its MCP server marks read-only ([autonomy](production.md#agents-owner-goal-risk-autonomy)).

## Built-in blueprints

| Blueprint | For | Risk | Starts at |
|---|---|---|---|
| `support-desk` | customer support reading orders through a CRM tool; DLP for global and Indian identifiers, redaction inside images | medium | L0 |
| `document-analyst` | reading uploaded documents (PDFs, screenshots) with no tools; global, Indian and UK packs plus an IBAN rule | high | L0 |
| `internal-helpdesk` | a small internal Q&A agent; uploads are scanned | low | L0 |

`bairav blueprint list` shows each one's parameters. Your agent image must answer `POST /v1/chat/completions` and `GET /health` (change the port and path in the blueprint if yours differ).

## Commands

```bash
bairav blueprint lint support-desk --set image=ghcr.io/acme/bot:1      # check only
bairav blueprint deploy support-desk --set image=ghcr.io/acme/bot:1 --dry-run
bairav blueprint deploy support-desk --set image=ghcr.io/acme/bot:1 --set namespace=support
bairav blueprint render support-desk --set image=ghcr.io/acme/bot:1 > bot.yaml   # plain Kubernetes YAML
bairav blueprint init --from support-desk > my-agent.yaml                      # start your own
bairav blueprint deploy ./my-agent.yaml --set image=ghcr.io/acme/bot:1
```

- `deploy` pins each model to a commit and file SHA-256 (as `model deploy` does; `--no-pin` to skip), creates what's missing and updates what the same blueprint created earlier. It won't touch a resource with the same name that some other blueprint, or no blueprint, created.
- Re-deploying keeps the operator's status and any autonomy evidence from `bairav agent promote`.
- `render` prints ordinary Kubernetes YAML for GitOps (Argo CD, Flux) or `kubectl apply -f -`. A rendered blueprint needs no Orch Engine CLI, only the operator.

## Secure-by-default checks

Every blueprint is checked before it deploys. Errors stop the deploy; warnings are printed. Each rule names the [OWASP agentic risk](owasp-agentic.md) it guards against.

| Rule | Level | Risk |
|---|---|---|
| A medium- or high-risk agent needs a DLP policy | error | |
| A medium- or high-risk agent needs `egress: {mode: restricted}` | error | ASI01 |
| A high-risk agent must read or block uploads (`attachments: redact`, `scan` or `block`) | error | |
| A high-risk agent can't start above L1 | error | ASI09 |
| Autonomy above L0 needs eval suites | error | ASI10 |
| Autonomy above L0 without `builtin:security` | warning | ASI01 |
| Above L0, the agent still starts at L0 until promoted | warning | ASI10 |
| No owner, or no goal | warning | ASI10, ASI01 |
| Open egress on a low-risk agent; an allow rule of `0.0.0.0/0` | warning | ASI01 |
| A remote MCP server over plain `http://` | warning | ASI04 |

There are shape checks too: names must be lowercase DNS names, a Skill needs exactly one of `image` or `url`, regexes must compile, and a misspelled field (`egres:`) is an error rather than silently ignored.

## Earning autonomy

A blueprint records its eval suites and k on the Agent. `bairav agent promote` uses them unless you pass `--suite`:

```bash
bairav agent promote support-desk --to L1 --dry-run   # runs basics, security, privacy, each case k=3 times
bairav agent promote support-desk --to L1
```

Only a clean pass^k (every case, every run) is recorded. Until then the operator holds the agent at L0, whatever `autonomy:` says.

## Writing your own

```yaml
apiVersion: blueprints.bairavs.com/v0
kind: Blueprint
name: order-bot
description: Answers order questions. Read-only CRM tool.
parameters:
  - name: image
    description: your agent's image
    required: true
  - name: namespace
    default: default
spec:
  namespace: {{ .namespace }}
  agent:
    image: {{ .image }}           # name defaults to the blueprint's
    owner: support-platform
    goal: Answer order questions from the CRM without exposing customer data.
    riskTier: medium              # low | medium | high
    autonomy: L0                  # L0 | L1 | L2 | L3
    egress:
      mode: restricted
      allow:
        - cidr: 203.0.113.7/32    # your CRM API
          ports: [443]
  models:
    - name: order-model
      repo: Qwen/Qwen2.5-1.5B-Instruct-GGUF
  skills:
    - name: crm
      image: ghcr.io/acme/crm-mcp:2.1   # or url: https://mcp.example.com/sse
  dlp:
    packs: [global-safe]
    attachments: redact           # defaultAction redact, direction both
    customRules:
      - label: ORDER_TOKEN
        regex: 'ord_tok_[A-Za-z0-9]{24}'
        action: block
  evals:
    suites: [builtin:security, ./order-cases.yaml]
    consistency: 3
```

Parameters are Go templates: `{{ .name }}` anywhere in `spec`. Every blueprint can also use `{{ .bairav_version }}`, the release your CLI is from (`latest` for dev builds). `--set` for a parameter the blueprint doesn't declare is an error, as is a required one left unset.

Left out, these default: namespace `default`, agent name = blueprint name, port `8000`, health path `/health`, autonomy `L0`, DLP policy name `<blueprint>-dlp`, Skill transport `sse` and port `3000`, eval consistency `3`.

## The format

`blueprints.bairavs.com/v0` is an open, plain format: one YAML file, readable without Orch Engine. While it's `v0` fields may change between minor releases; changes will be in the release notes with the steps to move.
