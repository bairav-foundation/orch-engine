# Control what an agent may do

Give an agent a level, decide which actions need a person, and stop it when something looks wrong. All of this runs outside the agent, in front of its tools and models, so its code doesn't change and nothing it says can switch it off. The quickest way to get it all right at once is a [blueprint](blueprints.md).

| You want to | Use |
|---|---|
| start an agent with read-only tools | [`--autonomy L0`](#who-owns-it-and-how-far-it-may-go) |
| let it do more once it has passed its tests | [`bairav agent promote`](#earn-a-level) |
| approve actions yourself | [L1](#l1-a-person-approves-each-action), or [`--tool-approve`](#rules-for-single-tools) for the ones that matter |
| forbid a tool | [`--tool-deny`](#rules-for-single-tools) |
| limit how much or how often in a day | [`refund_order(sum amount > 500/day)`](#rules-for-single-tools) |
| be asked after it read a stranger's text | [`--on-injection ask`, `--tool-outside`](#when-the-agent-reads-something-written-for-it) |
| cap what it spends | [`--budget-rpm`, `--budget-tokens-per-day`](#budgets) |
| stop it now | [`bairav agent suspend`](#stop-an-agent) |
| see what it did | [`bairav agent activity`](#see-what-it-did) |

## Who owns it and how far it may go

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

## Earn a level

From v0.3.0 a level above L0 only takes effect with eval evidence. `bairav agent promote` runs the agent's suites (the built-in security suite unless you name others), every case k times, and raises the level only if every case passed every time:

```bash
bairav agent promote support-bot --to L1               # k=3; L2 needs k=5, L3 k=10
bairav agent promote support-bot --to L1 --dry-run     # evaluate, change nothing
bairav agent promote support-bot --to L0               # demote, no evidence needed
```

The evidence (level, suites, k, score, time, a SHA-256 of the full report, the kube context that ran it, and the image, models and Skills it was earned with) goes into the annotation `orch.bairavs.com/autonomy-evidence`. The operator reads it: a declared level without passing evidence for that level (or higher) is **held at L0**. So is an agent whose image, models or Skills are no longer the ones it was tested with: change any of them and it has to be promoted again. `kubectl get agents` shows the effective level in the AUTONOMY column, and the `AutonomyEnforced` condition says why.

### L0: read-only tools

For an Agent at L0 the operator puts a tool guard in front of each Skill (a sidecar on `127.0.0.1:9300`, `9301`, …; the agent's skill URLs point at it). The guard only lists and allows tools the MCP server marks read-only (`annotations.readOnlyHint: true`). Other tools are hidden from `tools/list`, and calling one anyway returns JSON-RPC error `-32003` naming the tool and how to promote. Both are in the audit log (`mcp_autonomy_hidden`, `mcp_autonomy_blocked`) and in `bairav_dlp_tool_calls_blocked_total{reason="autonomy"}`.

### L1: a person approves each action

At L1 the guard lists every tool. Read-only tools pass; every other call is held until a person approves or denies it, and no answer within the timeout (default 2 minutes) means no. The agent gets JSON-RPC error `-32004` saying who denied it and why, or that nobody answered.

```bash
kubectl create secret generic support-approvers -n support --from-literal=token="$(openssl rand -hex 32)"
bairav agent deploy ghcr.io/acme/support-bot:1.4 --target k8s --namespace support --name support-bot \
  --approver-secret support-approvers:token --approval-timeout 5m      # who can read this Secret can approve

bairav agent approvals support-bot -n support --watch                  # what's waiting, in full
bairav agent approvals support-bot -n support approve apr-3f9c2a1b7e04
bairav agent approvals support-bot -n support deny apr-3f9c2a1b7e04 --reason "not for this customer"
```

Or in the browser: `bairav dashboard --approve` lists them for every agent at once ([how it's protected](quickstart-dashboard.md#approve-waiting-calls)).

- **You see the whole call, masked.** Card numbers, IDs and keys the detectors recognise are replaced by their label, and an email shows as `b***@example.com`, so you can judge where something is going. The tool still gets the real values (as the Skill's own DLP policy leaves them).
- **The agent can't approve itself.** The approval API needs the approver token, which only the guard container gets, by Secret reference. It's served on the Pod IP (port `9400` and up, one per Skill) and reached through the API server's pod proxy, so an approver also needs RBAC for `pods/proxy`.
- **It can't wear you down either.** A call you denied is refused for 10 minutes without asking you again, and at most 20 calls wait per Skill.
- **Decisions are audited** (`mcp_approval`: id, tools, who, why) and counted in `bairav_dlp_approvals_total{status}`. The name is what the approver says it is, because the token is shared; the Kubernetes API server's audit log has the authenticated user behind each `pods/proxy` request.
- **Mind your client's timeout.** The agent's MCP client waits while a person decides. If it gives up first, the call is cancelled, never run later.
- `spec.approvals.webhook` gets a JSON event for every held call, with the commands to answer it. Point it at your chat bot.

### L2: actions are listed for review

Calls go ahead, and the ones that aren't read-only are listed in `bairav agent approvals NAME` until someone marks them with `review ID`. The guard keeps the last 500 in memory, so ship its log if you need them for longer.

## Rules for single tools

A level treats every tool that isn't read-only the same. Rules don't, and they apply at every level, L3 included:

```bash
bairav agent deploy ghcr.io/acme/support-bot:1.4 --target k8s --namespace support --name support-bot --skill crm \
  --tool-approve "crm:refund_order(amount > 50),refund_order(sum amount > 500/day),close_account" \
  --tool-deny "crm:delete_*,send_email(count > 100/hour)" \
  --approver-secret support-approvers:token --max-refusals 10
```

- `--tool-deny`: never. The agent doesn't see these tools, and a call gets JSON-RPC error `-32006`.
- `--tool-approve`: the call waits for a person, read-only or not.
- `--tool-allow`: when set, the only tools the agent gets from that Skill. New tools the server adds later stay out.
- **One argument can decide**, in deny and approve: `refund_order(amount > 50)` with `>` `>=` `<` `<=` for numbers, `send_email(to != *@acme.com)` with `=` `!=` for text. `order.amount` looks inside an object, and for a list one matching entry is enough. If the argument is missing or can't be read (`"1,000"`), the rule applies: leaving out the amount doesn't get an agent past the limit.
- **What it did before can decide too.** `refund_order(sum amount > 500/day)` adds up an argument, `send_email(count > 100/hour)` counts calls; the time is `minute`, `hour` or `day`, and it slides: a day is the last 24 hours. In approve, calls go ahead until the limit and every one after it waits for a person, who sees which limit and how much so far. In deny, they're refused until enough time has passed. A pattern like `delete_*(count > 5/hour)` counts all the tools it matches together.
- `--tool-outside`: its results come from strangers, so actions after it wait for a person ([more](#when-the-agent-reads-something-written-for-it)).
- `*` matches any run of characters. Deny wins over allow, both win over approve, and a rule never lifts the level: an L0 agent still only gets read-only tools.
- A rule for a Skill the agent doesn't use is refused, because it's most likely a typo. A redeploy keeps the rules; a flag replaces its own list, and `--tool-deny ""` clears it.
- `amount > 50` sees one call at a time, and ten refunds of 49 pass it. That's what `sum` is for: use both.
- Calls count when they go ahead, also if the tool then fails, and while they wait for a person. The count is kept in memory, so a restart of the agent's Pod starts it over.
- Rules cover tool calls, not MCP resources and prompts.

## When the agent reads something written for it

A mail or a web page can carry orders for your agent. Two settings put it **on alert**: for 30 minutes every tool call that isn't read-only waits for a person, at any level, L3 included, and on all its Skills.

```bash
bairav agent deploy ghcr.io/acme/support-bot:1.4 --target k8s --namespace support --name support-bot \
  --skill mail --skill bank --approver-secret support-approvers:token \
  --on-injection ask --tool-outside "mail:read_*"
```

- `--on-injection ask`: a small built-in model checks every tool result, and raises the alert when one looks like orders to the agent. It finds many attacks and misses some ([numbers](injection-model.md)). `log` only records them.
- `--tool-outside "mail:read_*"`: reading from this tool always raises the alert, whatever the text says. It can't be fooled by clever wording, and it asks more often. Use it where strangers write and mistakes are expensive.
- The approver sees why: which tool the text came from, and the suspicious passage, masked. `bairav agent approvals support-bot clear` ends the alert.
- Nothing is removed from what the agent reads, and reading goes on, so a false alarm costs an approval.
- The alert reaches the agent's other tool guards before the agent gets the text. It lives in memory: a Pod restart ends it.

## Cut off an agent that keeps trying

With `--max-refusals N`, N refused tool calls within 10 minutes (not allowed at its level, against its rules, or denied by a person) cut the agent off from that Skill: everything gets `-32007`, read-only tools too. It's logged once as `mcp_agent_cut_off`, sent to the approvals webhook if you set one and the agent has approvals, and every later try counts in `bairav_dlp_tool_calls_blocked_total{reason="cut_off"}`. Look at what it was doing, then `bairav agent suspend` and `resume`.

## Close the way around the guard

The guard sits between the agent and its Skills, but the agent could look up a Skill's Service and call it directly. With `--agents-only` (`spec.agentsOnly`) that stops working: the Skill's proxy wants proof of which agent is calling, and only the guard has it.

```bash
bairav skill deploy ghcr.io/acme/crm-mcp:2.1 --name crm --target k8s --namespace support \
  --dlp-ref guard --agents-only
```

There's no secret to create, copy or rotate:

- Each agent gets a Kubernetes ServiceAccount of its own, with no rights. The kubelet puts a token for it into the guard's container, never the agent's.
- A token is signed by the cluster, good for that one Skill, and replaced every hour. A Skill that sees one can't use it anywhere else.
- The Skill's proxy checks it on the spot, without calling the Kubernetes API, and its audit log names the agent behind every call. A refusal says why (`"event":"mcp_caller_refused"`).
- An agent in another namespace needs a [`bairav grant`](quickstart-cross-namespace.md) and nothing else. Revoke the grant, or suspend the agent, and the Skill itself refuses it within about a minute or two.

It needs the Skill's MCP proxy (a remote Skill, or `--dlp-ref`) and, for an image Skill, a CNI that enforces NetworkPolicy. Whoever can create Pods or ServiceAccount tokens in the agent's namespace can act as the agent, as always in Kubernetes. Private registry: if the namespace's `default` ServiceAccount has `imagePullSecrets`, the agent's gets them too. Cloud permissions bound to the `default` account (IRSA, Workload Identity) don't move with it: bind them to `bairav-agent-NAME`.

**Access token.** The older way is one shared secret per Skill: `--access-secret NAME:KEY`. Use it when something that isn't an agent has to call the Skill or Model too. Every guard then holds the same token, and an agent in another namespace needs a copy of the Secret there.

```bash
kubectl create secret generic crm-access -n support --from-literal=token="$(openssl rand -hex 32)"
bairav skill deploy ghcr.io/acme/crm-mcp:2.1 --name crm --target k8s --namespace support \
  --dlp-ref guard --access-secret crm-access:token
```

With both set, either one gets a caller in. That's how to move over without an interruption: deploy with `--agents-only`, wait until the agents have rolled, then deploy with `--access-secret ""`. `bairav agent report` flags Skills with neither.

## Budgets

`--budget-rpm` and `--budget-tokens-per-day` (`spec.budget`) cap an agent's model calls, per model it uses. The agent's DLP sidecars enforce it, so it needs `--dlp-policy`. Over budget, a call gets HTTP 429 with `Retry-After` and never reaches the model. Metrics: `bairav_dlp_budget_tokens_today`, `bairav_dlp_budget_rejections_total{limit}`. Blueprints refuse L3 without a budget.

- Tokens are what the model reports. For streams the sidecar asks for the number, and if there still isn't one it estimates (about 4 characters a token), so a server that reports nothing isn't free.
- A budget stops new calls, not running ones: requests already in flight when the limit is reached still finish. The count is in memory, so a Pod restart starts the day over.
- An agent could call the model's Service directly and not be counted. Make the Model `--agents-only` too, and it only answers its agents' DLP sidecars:

  ```bash
  bairav model deploy Qwen/Qwen2.5-1.5B-Instruct-GGUF --name qwen --target k8s --namespace support \
    --dlp-ref guard --agents-only
  ```

  On a cloud model this also means that nothing else in the cluster can spend your provider key. Agents that use such a Model need `--dlp-policy`. When other clients call it as well, use `--access-secret NAME:KEY`; they send the token as `Authorization: Bearer`.

## Stop an agent

The kill switch is `bairav agent suspend`. It ends the agent's Pods within seconds and keeps it stopped, whatever else is broken:

```bash
bairav agent suspend support-bot -n support --reason "sent 40 refunds in a minute"
bairav agent suspend --all -n support          # every agent in the namespace
bairav agent resume support-bot -n support
```

- It says "stopped" only once no Pod is left and the operator has confirmed that none will come back, and exits non-zero otherwise. If the operator is down it still stops the Pods, waits 15 seconds for a confirmation, and tells you it didn't get one.
- `agent deploy` and `blueprint deploy` don't start a suspended agent again. Only `resume` does (or setting `spec.suspend: false` yourself).
- Calls waiting for approval are dropped, never run. A call that already reached its tool can't be taken back, and what the agent held in memory is gone.

## See what it did

`bairav agent activity` reads the sidecars' logs into one timeline: every tool call, every refusal and why, every decision and who made it.

```console
$ bairav agent activity support-bot -n support --since 24h
support/support-bot
  tools    lookup_order ×41, refund_order ×3
  refused  delete_customer ×1
  models   96 calls, 0 stopped; DLP found EMAIL ×12

  Fri 25 Dec
  09:14:02   crm/lookup_order  called
  09:14:05 ? crm/refund_order  waiting for a person (apr-3f9c2a1b7e04)
  09:14:31 > crm/refund_order  approved by alice (apr-3f9c2a1b7e04)
  09:14:31   crm/refund_order  called
  09:20:10 x crm/delete_customer  refused: delete_customer: denied by the rule delete_*
```

It covers the Pods that exist now, as far back as Kubernetes keeps their logs, so ship the logs of the `dlp-*` containers for a lasting record. They name tools, never arguments. `bairav dashboard` shows the same live.

## Review an agent

`bairav agent report NAME -n NAMESPACE` puts it on one page:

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

## Limits

- An Agent with no `autonomy` set isn't managed: nothing is enforced, so existing agents keep working. Set `--autonomy L0` to opt in.
- A budget counts per model sidecar, so an agent using two models gets the limit on each.
- `readOnlyHint` is the MCP server's own claim: review it when you approve a Skill. The guard is sticky, so a tool it has once seen without the mark stays blocked even if the server re-labels it later (until the agent's Pod restarts).
- Anyone who can edit the Agent can write the evidence annotation. Limit `update` on `agents.orch.bairavs.com` with RBAC, and check the `by` and `report` fields in review.
- Without `--agents-only` (or an access token) on its Skills, an agent can go around its guard. Every level below L3, tool rules, alerts and the cut-off rest on that.
- A token copied out of a guard's container works for up to an hour, for that one Skill. Suspending the agent stops it sooner; deleting the agent doesn't.
- The guard covers MCP. If a tool server also offers a plain REST API on the same port, the agent can reach that through the guard: don't expose one there.
- Evidence covers the image reference, models and Skills by name. A tag that's moved to a different image, or a Model upgraded in place, isn't noticed: deploy by digest, and promote again after a model upgrade.
