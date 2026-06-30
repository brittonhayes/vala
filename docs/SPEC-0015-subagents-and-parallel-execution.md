# SPEC-0015 · Subagents & Parallel Execution

> The lead agent runs independent tool calls concurrently and spawns isolated
> sub-hunters with the `task` tool, each returning a schema-validated result the
> lead merges — fan-out for the hunt loop's deep-dive stage.

| Field | Value |
|---|---|
| **ID** | SPEC-0015 |
| **Status** | Draft |
| **Updated** | 2026-06-30 |
| **Source of truth** | `internal/agent/agent.go`, `internal/agent/task.go`, `internal/tools/task.go` |
| **Depends on** | SPEC-0003, SPEC-0008, SPEC-0011, SPEC-0016 |

## 1. Purpose & scope

This spec defines two related additions to the agent runtime
([SPEC-0008](SPEC-0008-agent-and-session.md)):

1. **Parallel tool execution** — running the independent `tool_use` blocks of a
   single assistant turn concurrently instead of one at a time.
2. **Subagents** — the `task` tool, which spawns an isolated worker agent with
   its own conversation, a restricted tool surface, and a focused brief, and
   returns a structured result the lead agent consumes.

Together they make the hunt loop's **execute & deep-dive** stage
([SPEC-0001](SPEC-0001-overview-and-hunt-loop.md)) a fan-out: one sub-hunter per
data source or per hypothesis, queried in parallel, each reporting back findings
the lead reconciles into one verdict.

It does **not** define the model role each subagent uses (that is
[SPEC-0016](SPEC-0016-model-roles-and-fallback-routing.md)), the advisor that
watches turns ([SPEC-0017](SPEC-0017-advisor.md)), or the permission gate itself
([SPEC-0011](SPEC-0011-permissions-and-safety.md)).

## 2. Definitions

- **Lead agent** — the top-level agent driving the operator's session.
- **Subagent** — an agent the lead spawns with `task`: its own history, system
  brief, tool surface, and step budget, with no access to the lead's history.
- **Fan-out** — issuing several independent subagents (or tool calls) that run
  concurrently and join before the lead's next step.
- **Brief** — the natural-language objective and inputs the lead hands a
  subagent; the subagent's only context besides its system prompt.
- **Structured result** — a subagent's return value: a JSON object validated
  against a declared schema, not free prose the lead must re-parse.

## 3. Requirements

### Parallel tool execution

- **R-0015-01** When a single assistant turn requests more than one `tool_use`
  block, the agent MUST execute them concurrently and join before appending the
  `tool_result` blocks for the next step.
- **R-0015-02** `tool_result` blocks MUST be appended in the same order as the
  `tool_use` blocks that produced them, regardless of completion order, so the
  conversation is deterministic.
- **R-0015-03** Concurrency MUST be bounded by a configurable limit
  (`MaxParallelTools`, default 8); excess calls queue rather than oversubscribe.
- **R-0015-04** Each parallel call MUST be gated independently
  ([SPEC-0011](SPEC-0011-permissions-and-safety.md)); a denial of one MUST NOT
  cancel its siblings, and MUST return the standard explanatory error result.
- **R-0015-05** Cancellation of the turn's context MUST cancel every in-flight
  call; a panic in one call MUST be recovered and returned as an error result
  without taking down the others or the loop.

### The `task` tool

- **R-0015-06** The toolbox MUST register a `task` tool that spawns one subagent
  per call with: a `brief` (objective), an optional `agent` archetype id, and an
  optional `expect` schema describing the result shape.
- **R-0015-07** A subagent MUST run the same bounded tool-use loop as the lead
  ([SPEC-0008](SPEC-0008-agent-and-session.md)) with its **own** fresh history
  seeded only by its system brief; it MUST NOT receive the lead's transcript.
- **R-0015-08** A subagent's tool surface MUST be a restricted subset: read-only
  and evidence tools by default. It MUST NOT be exposed any tool that writes
  strategic brain state (`open_hunt`, `store_hunt`, `update_coverage`,
  `queue_hunt`, `link_artifacts`, `remember`) or spawns further subagents
  (`task` is not re-entrant by default), so a sub-hunter gathers and reports but
  never decides.
- **R-0015-09** Because a subagent runs non-interactively, it MUST operate under
  an effective `auto` posture over its restricted surface and MUST NOT be able to
  trigger an operator permission prompt; any call outside its allowed surface
  MUST be refused as a tool-not-available error, not escalated to the operator.
- **R-0015-10** A subagent MUST be bounded by its own step budget
  (`SubagentMaxSteps`, default 20) and return a partial structured result with a
  `truncated` marker rather than an unbounded loop on exhaustion.
- **R-0015-11** When `expect` is supplied, the subagent's return value MUST be
  validated against it; on failure the subagent MUST be asked once to repair the
  shape, and a still-invalid result MUST be surfaced to the lead as an error
  result, never as silently malformed JSON.
- **R-0015-12** Multiple `task` calls in one turn MUST fan out under the same
  `MaxParallelTools` bound (R-0015-03) and MUST be isolated from one another: no
  shared history, no shared mutable state.
- **R-0015-13** The lead MUST receive each subagent's structured result as a
  `tool_result`, and the harness MUST emit observability events for subagent
  start, completion, and token usage attributed to the subagent's model role.

## 4. Behavior & interfaces

### Parallel loop

The step body of [SPEC-0008](SPEC-0008-agent-and-session.md)'s loop changes only
in how it runs the turn's tool calls:

```
for block in resp where block is tool_use:
    spawn runToolUse(block)        # bounded by MaxParallelTools
join all                          # context-cancellable, panic-safe
append tool_results in tool_use order
```

A single tool call still runs inline; the concurrency path engages only for two
or more calls, so the common case is unchanged.

### `task` tool

```jsonc
// input
{
  "brief":  "Query CloudTrail in Scanner for GuardDuty DeleteDetector in the last 24h; report each call as a finding.",
  "agent":  "sub-hunter",          // optional archetype; default "sub-hunter"
  "expect": {                       // optional JSON Schema for the result
    "type": "object",
    "properties": {
      "findings": { "type": "array", "items": { "$ref": "#/$defs/finding" } },
      "summary":  { "type": "string" }
    },
    "required": ["findings"]
  }
}

// result (Content is the validated JSON; Card summarizes for the TUI)
{ "findings": [ { "what": "...", "evidence": "...", "confidence": "high" } ],
  "summary": "3 DeleteDetector calls by svc-deploy, all outside change windows",
  "truncated": false }
```

Archetypes are named subagent presets — system brief template plus tool subset —
discovered like skills ([SPEC-0014](SPEC-0014-modes-and-skills.md)). The built-in
`sub-hunter` archetype is read-only + evidence tools with a brief framing it as a
single-data-source investigator that returns findings and never writes the brain.

### Isolation model

A subagent is the security analog of Pi's worktree-isolated worker: it cannot
mutate shared state, so siblings cannot conflict and a bad sub-hunter cannot
corrupt the brain. The lead is the only writer; it reads the structured results,
reconciles them, and performs the strategic writes (`record_finding`,
`store_hunt`) itself under the operator's interactive gate.

### Configuration

New knobs (defaults in parentheses), defined alongside the rest in
[SPEC-0009](SPEC-0009-configuration.md):

| Key | Env | Default | Meaning |
|---|---|---|---|
| `max_parallel_tools` | `VALA_MAX_PARALLEL_TOOLS` | 8 | Max concurrent tool/subagent calls per turn |
| `subagent_max_steps` | `VALA_SUBAGENT_MAX_STEPS` | 20 | Per-subagent loop bound |

Subagents draw their model from the `smol` role by default
([SPEC-0016](SPEC-0016-model-roles-and-fallback-routing.md)), making fan-out
economical.

## 5. Acceptance criteria

- **A-0015-01** (R-0015-01, R-0015-02) A turn with three independent `read`
  calls runs them concurrently and appends results in request order; total wall
  time is bounded by the slowest, not the sum.
- **A-0015-02** (R-0015-03) With `max_parallel_tools=2`, a turn requesting five
  calls never has more than two running at once.
- **A-0015-03** (R-0015-04) Denying one of several parallel calls returns its
  explanatory error result while the others complete normally.
- **A-0015-04** (R-0015-07, R-0015-08) A `task` subagent cannot see the lead's
  prior messages, and a brief instructing it to call `store_hunt` yields a
  tool-not-available error from inside the subagent.
- **A-0015-05** (R-0015-10) A subagent that loops to its step budget returns a
  structured result with `truncated: true` rather than erroring the lead's turn.
- **A-0015-06** (R-0015-11) A subagent that returns a result violating `expect`
  is asked to repair once; a second violation surfaces as an error result to the
  lead.
- **A-0015-07** (R-0015-12) Two `task` calls in one turn run concurrently and
  neither observes the other's history or partial output.

## 6. Non-goals

- **No re-entrant subagent trees by default.** `task` is not in a subagent's
  surface (R-0015-08); arbitrarily deep recursion is out of scope until a depth
  bound is specified.
- **No shared scratchpad between siblings.** Coordination is via the lead, not
  inter-subagent messaging.
- **No filesystem worktree isolation.** Isolation here is conversational and
  tool-surface based; OS-level workspace isolation (Pi's `pi-iso`) is not in
  scope for a read-mostly hunting harness.
- **Model role selection** belongs to
  [SPEC-0016](SPEC-0016-model-roles-and-fallback-routing.md).

## 7. Open questions

- Should the lead be able to stream subagent progress into the TUI, or only see
  the final structured result?
- Should a depth-bounded re-entrant `task` be allowed for a "supervisor"
  archetype that itself fans out?
- Should subagent token budgets be enforced (a hard token cap) in addition to a
  step budget?

## 8. References

- [SPEC-0008](SPEC-0008-agent-and-session.md) — the loop these extend.
- [SPEC-0001](SPEC-0001-overview-and-hunt-loop.md) — the deep-dive stage this fans out.
- [SPEC-0011](SPEC-0011-permissions-and-safety.md) — the gate each call consults.
- [SPEC-0016](SPEC-0016-model-roles-and-fallback-routing.md) — the `smol` role subagents use.
