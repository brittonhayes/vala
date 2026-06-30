# SPEC-0016 · Model Roles & Fallback Routing

> vala routes work to a model by **role** — a deep model for verdicts, a cheap
> model for fan-out, a watcher for the advisor — and survives a provider's rate
> limits by falling through an ordered chain.

| Field | Value |
|---|---|
| **ID** | SPEC-0016 |
| **Status** | Draft |
| **Updated** | 2026-06-30 |
| **Source of truth** | `internal/llm/router.go`, `internal/llm/registry.go`, `internal/config/config.go` |
| **Depends on** | SPEC-0008, SPEC-0009 |

## 1. Purpose & scope

This spec defines **model roles** and **fallback routing**: a layer over the
provider abstraction ([SPEC-0008](SPEC-0008-agent-and-session.md)) that lets
different parts of the harness use different models, and lets any role recover
from a quota or transient failure by advancing through an ordered list of
provider/model entries.

It does **not** add new wire protocols (still Anthropic Messages and
OpenAI-compatible, [SPEC-0008](SPEC-0008-agent-and-session.md)) and does not
define what each consumer does with its model — subagents
([SPEC-0015](SPEC-0015-subagents-and-parallel-execution.md)), the advisor
([SPEC-0017](SPEC-0017-advisor.md)), and compaction
([SPEC-0008](SPEC-0008-agent-and-session.md)) own their own behavior.

## 2. Definitions

- **Role** — a named slot the harness resolves to a model: `default`, `smol`,
  `slow`, `plan`, `triage`, `advisor`, `compact`.
- **Binding** — the provider/model (and optional overrides) a role resolves to.
- **Router** — the component that, given a role, returns a ready `llm.Provider`,
  honoring fallback.
- **Fallback chain** — an ordered list of bindings for a role; the router
  advances to the next on a retryable failure.
- **Retryable failure** — a transport or provider error the router may recover
  from by failing over: HTTP 429, 5xx, quota/credit-exhausted, or a connection
  error. A 4xx other than 429 (e.g. 400, 401, 403) is **not** retryable.

## 3. Requirements

### Roles

- **R-0016-01** The harness MUST resolve every model call through a named role.
  The `default` role MUST always exist; an unconfigured role MUST resolve to
  `default`, so role configuration is purely additive and existing single-model
  configs keep working unchanged.
- **R-0016-02** The harness MUST consume roles as follows, each falling back to
  `default` when unset: the lead loop uses `default`; subagents
  ([SPEC-0015](SPEC-0015-subagents-and-parallel-execution.md)) use `smol`; the
  advisor ([SPEC-0017](SPEC-0017-advisor.md)) uses `advisor`; compaction
  ([SPEC-0008](SPEC-0008-agent-and-session.md)) uses `compact`; plan mode uses
  `plan`; backlog scoring uses `triage`. `slow` is an opt-in deep-reasoning
  binding a consumer MAY request for a single high-stakes call (e.g. the verdict
  at stage 6).
- **R-0016-03** A binding MUST be expressible compactly as `"provider/model"`
  and richly as an object with per-binding overrides (`max_tokens`, `thinking`,
  `base_url` via a `providers` entry). Both forms MUST resolve through the
  existing provider registry ([SPEC-0009](SPEC-0009-configuration.md)).

### Routing & fallback

- **R-0016-04** The router MUST return a usable `llm.Provider` for a role, or a
  clear error naming the role and the missing credential/provider when none can
  be constructed.
- **R-0016-05** On a **retryable** failure (per §2) from a binding, the router
  MUST advance to the next binding in that role's chain; on a **non-retryable**
  failure it MUST surface the error without failing over (so a bad request or
  bad key is not masked by silently switching models).
- **R-0016-06** When a chain is exhausted, the router MUST return the last
  error, annotated with the chain it tried, rather than a bare provider error.
- **R-0016-07** Failover MUST be observable: the harness MUST emit an event
  naming the role, the binding that failed, the reason, and the binding it
  advanced to, so an operator can see when a hunt ran on a fallback model.
- **R-0016-08** Failover MUST preserve the conversation: because providers are
  stateless and the caller owns history ([SPEC-0008](SPEC-0008-agent-and-session.md)),
  the same messages MUST be replayable against the next binding without loss.

### Configuration & control

- **R-0016-09** Roles and chains MUST be configurable in `.vala.json`/user
  config under `models` (role → binding) and `fallback` (role → ordered
  bindings), layered by the standard config precedence
  ([SPEC-0009](SPEC-0009-configuration.md)).
- **R-0016-10** The top-level `provider`/`model` fields MUST remain the
  definition of the `default` role for backward compatibility; an explicit
  `models.default` overrides them.
- **R-0016-11** The operator MUST be able to inspect resolved roles at runtime
  (a `/model` REPL command lists each role, its binding, and its chain) and the
  session banner MUST be able to show at least the `default` binding.

## 4. Behavior & interfaces

### Config shape

```jsonc
{
  "provider": "anthropic",            // still defines role "default" …
  "model": "claude-opus-4-8",         // … unless models.default overrides it

  "models": {
    "default": "anthropic/claude-opus-4-8",
    "smol":    "anthropic/claude-haiku-4-5",
    "slow":    { "provider": "anthropic", "model": "claude-opus-4-8", "thinking": true },
    "triage":  "anthropic/claude-haiku-4-5",
    "advisor": "openai/gpt-5",
    "compact": "anthropic/claude-haiku-4-5"
  },

  "fallback": {
    "default": ["anthropic/claude-opus-4-8", "openrouter/anthropic/claude-opus-4"],
    "smol":    ["anthropic/claude-haiku-4-5", "groq/llama-3.3-70b"]
  }
}
```

A role with no `fallback` entry has a single-binding chain (just its `models`
entry, or `default`'s). A binding string `provider/model` reuses the provider
registry ([SPEC-0009](SPEC-0009-configuration.md)); a model id that itself
contains slashes (e.g. OpenRouter's `anthropic/claude-opus-4`) is split on the
first slash only, so `openrouter/anthropic/claude-opus-4` → provider
`openrouter`, model `anthropic/claude-opus-4`.

### Router interface

```go
// Router resolves a role to a ready Provider, applying fallback on retryable
// failures. It is the single seam the agent, subagents, advisor, and compaction
// obtain their Provider through.
type Router interface {
    // For returns a Provider for the role (or default when unconfigured).
    For(role string) (llm.Provider, error)
    // Bindings reports the resolved chain for a role, for /model and the banner.
    Bindings(role string) []Binding
}
```

A role's `llm.Provider` returned by `For` wraps the chain: its `Complete`
attempts the active binding and, on a retryable error, advances and retries,
emitting the failover event (R-0016-07). `Model()`/`Provider()` report the
binding currently in force.

### Roles at a glance

| Role | Consumer | Why a distinct model helps |
|---|---|---|
| `default` | Lead loop | The workhorse; balanced capability/cost |
| `smol` | Subagents, fan-out | Cheap, parallel evidence sweeps |
| `slow` | Opt-in verdict/deep reasoning | Maximum capability for the decision that matters |
| `plan` | Plan mode | Reasoning-tuned planning |
| `triage` | Backlog scoring | Cheap, high-volume prioritization |
| `advisor` | The watcher ([SPEC-0017](SPEC-0017-advisor.md)) | A *different* model catches the lead's blind spots |
| `compact` | Summarization | Cheap, long-context summarizer |

## 5. Acceptance criteria

- **A-0016-01** (R-0016-01, R-0016-10) With no `models` block, every role
  resolves to the top-level `provider`/`model`; adding `models.smol` changes
  only the `smol` role.
- **A-0016-02** (R-0016-03) Both `"anthropic/claude-haiku-4-5"` and the object
  form resolve to the same provider, with the object form's `max_tokens` /
  `thinking` applied.
- **A-0016-03** (R-0016-05) A binding returning HTTP 429 fails over to the next
  in the chain; a binding returning HTTP 400 surfaces the error without
  failover.
- **A-0016-04** (R-0016-06) An exhausted chain returns the final error annotated
  with every binding attempted.
- **A-0016-05** (R-0016-07) A failover emits an observable event naming the
  failed and the next binding.
- **A-0016-06** (R-0016-08) The same history that failed on binding A produces a
  valid completion on binding B with no message loss.
- **A-0016-07** (R-0016-11) `/model` lists each role with its resolved binding
  and chain.

## 6. Non-goals

- **No new wire protocols.** Bindings reuse the two existing protocols.
- **No round-robin credential rotation.** A single key per binding; key rotation
  across many credentials is a future spec.
- **No automatic role selection by heuristic.** A consumer names its role
  explicitly; the harness does not guess that a turn "looks hard" and silently
  upgrades to `slow`.
- **No cross-provider response translation beyond the existing neutral
  `Message`/`Block` surface** ([SPEC-0008](SPEC-0008-agent-and-session.md)).

## 7. Open questions

- Should `slow` be auto-selected for the stage-6 verdict, or always opt-in?
- Should fallback remember a tripped binding for a cool-down window rather than
  retrying it from the top of the chain on every call?
- Should per-binding rate-limit backoff be configurable, or fixed?

## 8. References

- [SPEC-0008](SPEC-0008-agent-and-session.md) — the `Provider` surface roles resolve to.
- [SPEC-0009](SPEC-0009-configuration.md) — config layering and the provider registry.
- [SPEC-0015](SPEC-0015-subagents-and-parallel-execution.md) — the `smol` consumer.
- [SPEC-0017](SPEC-0017-advisor.md) — the `advisor` consumer.
