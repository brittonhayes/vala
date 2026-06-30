# SPEC-0018 · Threat Intelligence & Web Enrichment

> vala reaches the open web and the canonical vulnerability and ATT&CK sources
> directly — `web_search` for general lookups, `threat_intel` for structured
> CVE / KEV / OSV / ATT&CK records — feeding the scope and intel stages with
> evidence it treats as untrusted.

| Field | Value |
|---|---|
| **ID** | SPEC-0018 |
| **Status** | Draft |
| **Updated** | 2026-06-30 |
| **Source of truth** | `internal/tools/web_search.go`, `internal/tools/threat_intel.go`, `internal/intel/` |
| **Depends on** | SPEC-0003, SPEC-0004, SPEC-0007, SPEC-0011 |

## 1. Purpose & scope

This spec defines two read-only tools that bring outside intelligence into the
hunt:

1. **`web_search`** — a general web search/extraction tool that queries one or
   more configured backends and returns ranked, structured results.
2. **`threat_intel`** — a curated tool over the canonical security sources
   (NVD/CVE, CISA KEV, OSV, MITRE ATT&CK) returning normalized records, not raw
   HTML.

They feed stage 1 (**scope & prioritize** — what is being exploited in the wild
right now) and the intel artifacts of [SPEC-0004](SPEC-0004-hunting-workflow.md)
(`record_intel`). Everything they return is **untrusted external data** under
[SPEC-0011](SPEC-0011-permissions-and-safety.md).

It does **not** define MCP evidence sources (the data lake vala hunts *in* —
[SPEC-0007](SPEC-0007-evidence-and-mcp.md)), the brain that stores derived intel
([SPEC-0002](SPEC-0002-brain-and-persistence.md)), or any automatic ingestion —
these tools retrieve; the agent decides what becomes an artifact.

## 2. Definitions

- **Backend** — a web search/extraction provider `web_search` can query (e.g. an
  API-keyed search API, or a keyless fetch-and-extract path).
- **Source** — a canonical security database `threat_intel` reads: `cve`
  (NVD), `kev` (CISA Known Exploited Vulnerabilities), `osv` (OSV.dev), `attack`
  (MITRE ATT&CK).
- **Normalized record** — a source's result mapped to a small stable shape
  (id, title, summary, severity/score, references, dates) regardless of source.
- **Site-aware extraction** — turning a fetched page into clean Markdown,
  preserving headings, anchors, and link targets, rather than returning raw HTML.

## 3. Requirements

### Shared

- **R-0018-01** Both tools MUST be `ReadOnly() == true`: they only observe
  external state and therefore bypass the permission gate
  ([SPEC-0011](SPEC-0011-permissions-and-safety.md)) like other read tools.
- **R-0018-02** Both tools' output MUST be presented to the model as untrusted
  data and MUST NOT be treated as operator guidance; the system prompt's
  untrusted-data framing ([SPEC-0011](SPEC-0011-permissions-and-safety.md))
  applies unchanged.
- **R-0018-03** Every returned item MUST carry its **source URL/identifier** so
  the agent can cite it in a Finding or intel artifact
  ([SPEC-0004](SPEC-0004-hunting-workflow.md)) and an operator can verify it.
- **R-0018-04** Network egress MUST be bounded: a per-call timeout, a capped
  result count, and a capped extracted-content size, so a single call cannot
  stall a hunt or flood the context. Failures (timeout, non-200, no backend
  configured) MUST return a clear error `Result`, never a Go error that aborts
  the turn (R-0003-05).
- **R-0018-05** Secrets (search API keys) MUST follow the existing convention:
  read from a named environment variable, never persisted to `.vala.json`
  ([SPEC-0009](SPEC-0009-configuration.md)).

### `web_search`

- **R-0018-06** `web_search` MUST accept a `query` and optional `max_results`
  and return ranked results each with title, URL, and a snippet; it MUST accept
  an optional direct `url` to fetch-and-extract a specific page instead of
  searching.
- **R-0018-07** When extracting a page, `web_search` MUST return cleaned
  Markdown with headings, anchors, and link targets preserved (site-aware
  extraction), truncated to the content cap with a marker when over it.
- **R-0018-08** `web_search` MUST support an ordered list of backends and, on a
  backend failure or empty result, MAY advance to the next configured backend;
  with **no** backend configured it MUST return a clear "no web search backend
  configured" error rather than appearing to silently find nothing.

### `threat_intel`

- **R-0018-09** `threat_intel` MUST accept a `source` (`cve` | `kev` | `osv` |
  `attack`) and a query appropriate to it (a CVE id, a package + ecosystem, an
  ATT&CK technique id or keyword) and return normalized records (R-0018-10).
- **R-0018-10** A normalized record MUST include at least: `id`, `title`,
  `summary`, a severity or score when the source provides one (e.g. CVSS, KEV
  due-date), `references`, and relevant dates. Source-specific extras
  (e.g. ATT&CK tactic, KEV `knownRansomwareCampaignUse`) MAY be included.
- **R-0018-11** `threat_intel` SHOULD prefer the canonical public APIs (NVD, the
  CISA KEV catalog, OSV.dev, the ATT&CK STIX/TAXII data) and SHOULD work without
  an API key where the source allows it, so the intel stage has a zero-config
  floor.
- **R-0018-12** `threat_intel` results SHOULD be shaped so the agent can hand
  them to `record_intel` with minimal transformation — an ATT&CK technique to a
  TTP artifact, a CVE/KEV entry to an indicator/intel artifact
  ([SPEC-0004](SPEC-0004-hunting-workflow.md)).

## 4. Behavior & interfaces

### Tools

```jsonc
// web_search — search …
{ "query": "GuardDuty DeleteDetector exploited in the wild 2026", "max_results": 5 }
// … or extract one page
{ "url": "https://www.cisa.gov/known-exploited-vulnerabilities-catalog" }

// threat_intel
{ "source": "kev",    "query": "since:2026-06-01" }
{ "source": "cve",    "query": "CVE-2026-12345" }
{ "source": "osv",    "query": "pkg:pypi/requests@2.31.0" }
{ "source": "attack", "query": "T1562.001" }     // Impair Defenses: Disable or Modify Tools
```

```jsonc
// threat_intel normalized record (cve)
{ "id": "CVE-2026-12345",
  "title": "…",
  "summary": "…",
  "score": { "cvss": 9.8, "severity": "critical" },
  "references": ["https://nvd.nist.gov/vuln/detail/CVE-2026-12345", "…"],
  "dates": { "published": "2026-06-10", "modified": "2026-06-20" },
  "source": "nvd" }
```

### Configuration

Web search backends layer through the standard config
([SPEC-0009](SPEC-0009-configuration.md)); `threat_intel` sources are built in
and keyless by default.

```jsonc
{
  "web_search": {
    "backends": [
      { "name": "tavily", "api_key_env": "TAVILY_API_KEY" },
      { "name": "fetch" }                       // keyless fetch-and-extract fallback
    ],
    "timeout_seconds": 20,
    "max_results": 5,
    "max_content_bytes": 200000
  }
}
```

| Key | Env | Default | Meaning |
|---|---|---|---|
| `web_search.timeout_seconds` | `VALA_WEB_SEARCH_TIMEOUT` | 20 | Per-call egress timeout |
| `web_search.max_results` | — | 5 | Result cap |
| `web_search.max_content_bytes` | — | 200000 | Extracted-content cap |

With no `web_search.backends` configured, `web_search` MAY still offer the
keyless `fetch` path for an explicit `url`, but a bare `query` returns the
"no backend configured" error (R-0018-08).

### Where they fit the loop

- **Stage 1 (scope):** `threat_intel source=kev` and `web_search` surface what is
  actively exploited, weighting the backlog toward live threats
  ([SPEC-0012](SPEC-0012-coverage-and-feedback.md)).
- **Deep-dive / intel:** an ATT&CK lookup grounds a hypothesis in a technique id;
  a CVE/KEV record becomes a cited intel artifact via `record_intel`.

Because results are untrusted, the agent must corroborate them against the
operator's own evidence ([SPEC-0007](SPEC-0007-evidence-and-mcp.md)) before a
Finding asserts anything about the environment — web intel scopes the hunt; it is
never itself proof a behavior occurred in the estate.

## 5. Acceptance criteria

- **A-0018-01** (R-0018-01) Both tools report `ReadOnly() == true` and run
  without a permission prompt.
- **A-0018-02** (R-0018-03) Every `web_search` and `threat_intel` item carries a
  source URL/identifier.
- **A-0018-03** (R-0018-04) A call exceeding the timeout returns an error
  `Result`, not a Go error; oversized extracted content is truncated with a
  marker.
- **A-0018-04** (R-0018-06, R-0018-07) `web_search` with a `query` returns
  ranked title/URL/snippet results; with a `url` it returns cleaned Markdown
  preserving headings and links.
- **A-0018-05** (R-0018-08) With no backend configured, a `query`-form
  `web_search` returns the "no backend configured" error rather than an empty
  success.
- **A-0018-06** (R-0018-09, R-0018-10) `threat_intel source=cve query=CVE-…`
  returns a normalized record with id, summary, CVSS, references, and dates.
- **A-0018-07** (R-0018-11) `threat_intel source=kev` and `source=attack` return
  results with no API key configured.

## 6. Non-goals

- **No automatic ingestion.** These tools retrieve; turning a result into a
  brain artifact is an explicit `record_intel`/`remember` step the agent takes
  ([SPEC-0004](SPEC-0004-hunting-workflow.md)).
- **No treating web content as estate evidence.** Web/intel results scope and
  inform; proof that a behavior occurred comes from the operator's evidence
  sources ([SPEC-0007](SPEC-0007-evidence-and-mcp.md)).
- **No bundled, always-on threat feed.** Sources are queried on demand; vala
  ships no proprietary intel and no background polling.
- **No write/POST to any external service.** Both tools are strictly read-only
  (no submitting samples, no enrichment that uploads operator data).

## 7. Open questions

- Should `threat_intel` cache canonical-source responses (the KEV catalog, ATT&CK
  data) locally with a TTL to cut latency and rate-limit pressure?
- Should `web_search` backends support the same fallback-chain semantics as model
  roles ([SPEC-0016](SPEC-0016-model-roles-and-fallback-routing.md)), or is
  best-effort advance enough?
- Should there be a `source: epss` for exploit-prediction scoring alongside CVSS?

## 8. References

- [SPEC-0007](SPEC-0007-evidence-and-mcp.md) — the in-estate evidence these complement.
- [SPEC-0004](SPEC-0004-hunting-workflow.md) — `record_intel`, the artifact sink.
- [SPEC-0011](SPEC-0011-permissions-and-safety.md) — untrusted-data handling.
- [SPEC-0012](SPEC-0012-coverage-and-feedback.md) — threat-weighted scoping.
- External: NVD, CISA KEV catalog, OSV.dev, MITRE ATT&CK.
