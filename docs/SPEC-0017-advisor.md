# SPEC-0017 · The Advisor

> A second model watches the hunt as it runs — a false-positive skeptic that
> reads each turn and, when warranted, injects a quiet note, a concern, or a hard
> blocker before the lead commits to a verdict.

| Field | Value |
|---|---|
| **ID** | SPEC-0017 |
| **Status** | Draft |
| **Updated** | 2026-06-30 |
| **Source of truth** | `internal/agent/advisor.go`, `internal/agent/agent.go` |
| **Depends on** | SPEC-0008, SPEC-0011, SPEC-0016 |

## 1. Purpose & scope

This spec defines the **advisor**: an optional second model that observes the
lead agent's turns and injects inline guidance. Its purpose is domain-specific —
threat hunting is prone to confirmation bias, premature attribution, and
baseline-blindness, and the advisor is a standing skeptic whose only job is to
catch those failure modes before they reach a verdict or a shipped detection.

It does **not** define the model the advisor runs on (the `advisor` role,
[SPEC-0016](SPEC-0016-model-roles-and-fallback-routing.md)), the loop it hooks
into ([SPEC-0008](SPEC-0008-agent-and-session.md)), or the permission gate it is
forbidden to bypass ([SPEC-0011](SPEC-0011-permissions-and-safety.md)).

## 2. Definitions

- **Advisor** — a second model, distinct from the lead, that reads the lead's
  output and may emit an advisory note. It never acts on the world.
- **Note** — the advisor's output for a turn: a severity plus a short message,
  or nothing. Three severities: `note`, `concern`, `blocker`.
- **Decision point** — a turn in which the lead is about to perform a strategic
  write the advisor exists to scrutinize: `record_finding`, `store_hunt`,
  `update_coverage`, or writing a detection rule.
- **Injection** — delivering a note to the lead as a system reminder on the next
  step, framed as harness guidance, not as conversation or evidence.

## 3. Requirements

### Activation

- **R-0017-01** The advisor MUST be **off by default** and enabled explicitly
  (config `advisor.enabled`, `VALA_ADVISOR`, or a flag). With it off, the loop
  behaves exactly as [SPEC-0008](SPEC-0008-agent-and-session.md) specifies.
- **R-0017-02** The advisor MUST run on the `advisor` model role
  ([SPEC-0016](SPEC-0016-model-roles-and-fallback-routing.md)); using a
  *different* model from the lead is the point, and SHOULD be the documented
  default so its blind spots differ from the lead's.
- **R-0017-03** Cadence MUST be configurable: `decision` (only at decision
  points, the default), `every` (every lead turn), or `off`. `decision` keeps
  the cost proportional to consequence.

### Observation & output

- **R-0017-04** For an observed turn, the advisor MUST receive the lead's latest
  output and the relevant recent context, MUST run with **no tools**, and MUST
  return either nothing or a single `{severity, message}` note.
- **R-0017-05** The advisor MUST be prompted as a hunting skeptic: it checks for
  unruled-out benign baselines, single-source conclusions, missing
  `validate_data`, confirmation bias, and over-broad or low-fidelity detections
  — and stays silent when it has nothing material to add (no manufactured
  concerns).
- **R-0017-06** The advisor's output MUST be treated as harness-authored
  guidance, not as evidence or operator instruction: it MUST NOT be able to
  approve a tool, raise the maturity level, widen the permission posture, or
  cause a write. It can only inject text (R-0017-09).

### Effect on the loop

- **R-0017-07** A `note` or `concern` MUST be injected for the lead's next step
  without interrupting the turn; the lead remains free to weigh or dismiss it,
  and dismissal MUST be allowed (the advisor advises, it does not veto a `note`
  or `concern`).
- **R-0017-08** A `blocker` raised at a decision point MUST cause the harness to
  inject the blocker and require the lead to acknowledge and address it before
  the gated strategic write proceeds; the operator MUST be shown the blocker.
  The permission gate is still the authority on the write — a `blocker` adds a
  required reconsideration step, it does not itself authorize or forbid.
- **R-0017-09** Injection MUST be a clearly marked system reminder (e.g. an
  `<advisor severity="…">…</advisor>` block) so the lead and the operator can
  distinguish advisor guidance from conversation and from tool output.
- **R-0017-10** The advisor MUST be observable: every note (including its
  severity and whether it was a blocker) MUST surface to the operator UI and the
  transcript, and its token usage MUST be attributed to the `advisor` role.
- **R-0017-11** An advisor failure MUST be non-fatal: if the advisor model
  errors or times out, the harness MUST log it and continue the hunt as if no
  note was produced. The skeptic must never be able to halt the hunt by failing.

## 4. Behavior & interfaces

### Where it hooks

The advisor observes after the lead's response is appended and before (for a
decision point) the gated write executes:

```
lead step:
  resp = default.Complete(...)
  append resp
  note = advisor.review(resp, recentContext, isDecisionPoint)   # advisor role, no tools
  if note:
     emit OnAdvisorNote(note)
     if note.severity == blocker and isDecisionPoint:
        inject <advisor severity="blocker">…</advisor>           # require reconsideration
     else:
        queue <advisor severity="…">…</advisor> for next step
  … run tools (gate unchanged) …
```

### Note shape

```jsonc
{ "severity": "concern",
  "message": "Every DeleteDetector call is from svc-deploy during its nightly window; "
             "you haven't compared against the prior 30-day baseline before calling this confirmed." }
```

`note` — an aside worth seeing. `concern` — something the lead should address
but may judge. `blocker` — at a decision point, the lead must reconsider before
the write. Severities map to UI prominence.

### Configuration

```jsonc
{
  "advisor": {
    "enabled": true,
    "cadence": "decision"        // decision | every | off
  },
  "models": { "advisor": "openai/gpt-5" }
}
```

| Key | Env | Default | Meaning |
|---|---|---|---|
| `advisor.enabled` | `VALA_ADVISOR` | false | Turn the watcher on |
| `advisor.cadence` | `VALA_ADVISOR_CADENCE` | `decision` | When it reviews |

### Why a second model

A skeptic that shares the lead's weights shares the lead's blind spots. Running
the advisor on a different binding ([SPEC-0016](SPEC-0016-model-roles-and-fallback-routing.md))
means a missed benign baseline or an over-broad rule has two independent chances
to be caught — at the cost of one extra, tool-free completion per reviewed turn.

## 5. Acceptance criteria

- **A-0017-01** (R-0017-01) With the advisor disabled, the loop and transcript
  are byte-for-byte the SPEC-0008 behavior; no advisor call is made.
- **A-0017-02** (R-0017-03) With cadence `decision`, the advisor is invoked on a
  turn that calls `store_hunt` and not on a turn that only runs `read`.
- **A-0017-03** (R-0017-04, R-0017-06) The advisor is offered no tools and
  cannot approve a gated call; a note never causes a write.
- **A-0017-04** (R-0017-07) A `concern` is injected as a marked system reminder
  and the lead may proceed past it.
- **A-0017-05** (R-0017-08) A `blocker` at `store_hunt` injects the blocker and
  the write does not proceed until the lead acknowledges and addresses it.
- **A-0017-06** (R-0017-10) Each note surfaces to the UI/transcript with its
  severity and is attributed to the `advisor` role's usage.
- **A-0017-07** (R-0017-11) An advisor model error is logged and the hunt
  continues with no note injected.

## 6. Non-goals

- **No tool use by the advisor.** It reads and comments; it never queries
  evidence or writes. Independent investigation is the lead's or a subagent's job
  ([SPEC-0015](SPEC-0015-subagents-and-parallel-execution.md)).
- **No veto power over `note`/`concern`.** Only a decision-point `blocker`
  forces reconsideration, and even then the gate, not the advisor, authorizes the
  write ([SPEC-0011](SPEC-0011-permissions-and-safety.md)).
- **No persistence of notes as brain state.** Advisor notes live in the
  transcript, not the brain; if a concern should persist it is the lead's job to
  `remember` it ([SPEC-0002](SPEC-0002-brain-and-persistence.md)).

## 7. Open questions

- Should a repeated `blocker` the lead keeps overriding escalate to the operator
  for an explicit decision?
- Should the advisor be allowed a single read-only `recall` to ground its
  skepticism in prior hunts, or does any tool access compromise its role?
- Should cadence support "every Nth turn" between `decision` and `every`?

## 8. References

- [SPEC-0008](SPEC-0008-agent-and-session.md) — the loop the advisor hooks into.
- [SPEC-0011](SPEC-0011-permissions-and-safety.md) — the gate the advisor cannot bypass.
- [SPEC-0016](SPEC-0016-model-roles-and-fallback-routing.md) — the `advisor` model role.
- [SPEC-0013](SPEC-0013-maturity-and-autonomy.md) — autonomy the advisor scrutinizes but cannot change.
