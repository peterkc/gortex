# Token savings

Gortex tracks how many tokens it saves compared to naive file reads — per-call, per-session, and cumulative across restarts:

- **Per-call:** two shapes of call book an observation server-side. The per-call value is deliberately not echoed in responses (agents don't act on it and it would burn tokens on every reply); it lands in the ledger.
  - **Read-family** — `read_file`, `get_file_summary`, `get_editing_context`, `get_symbol_source`, `batch_symbols` (with `include_source`), `smart_context`: tokens actually returned vs the *one* full file the response stands in for.
  - **Retrieval** — `explore`, `context_closure`, `prefetch_context`, `get_repo_outline`, `get_artifact`, the `search_*` family, the relations family (`find_usages`, `get_callers`, `get_dependencies`, `get_dependents`, `find_implementations`, …), the trace family (`get_call_chain`, `flow_between`, `taint_paths`, `walk_graph`, …), `nav`, `suggest_pattern`: tokens returned vs the *set* of whole files the page cites. These are the calls that replace a grep-then-read sweep, so their counterfactual is the files the caller would otherwise have opened.

- **Session-level:** `graph_stats` returns a `token_savings` object with `calls_counted`, `tokens_returned`, `tokens_saved`, `efficiency_ratio`.
- **Cumulative (cross-session):** `graph_stats` also returns `cumulative_savings` when persistence is wired — includes `first_seen`, `last_updated`, and `cost_avoided_usd` per model — Anthropic (Opus/Sonnet/Haiku), OpenAI (GPT-5, GPT-4.1, GPT-4o, o3/o4-mini), Google Gemini (3.x and 2.5), DeepSeek, and Zhipu GLM (5.x and 4.5/4.6/4.7 tiers). Backed by the machine-global sidecar database (`~/.gortex/sidecar.sqlite` — the same file that holds notes/memories): `savings_totals` carries top-line + per-repo + per-language aggregates and `savings_events` one session-tagged row per call, powering the windowed buckets and the per-tool breakdown. The daemon commits observations in batches. Non-daemon accounting uses the drop queue described below.

## Accounting delivery

The daemon writes through its shared authored record service. Every non-daemon
CLI or savings producer publishes to `<DataDir>/authored/drops/`, even when the
daemon is running. A cache-directory override does not redirect these writers.
No accounting write opens a socket or starts a daemon.

A producer gives each logical write one UUIDv7 ID and checksum. A publication
retry keeps that ID. Equal content with distinct IDs remains distinct writes.
The producer writes and closes a file in `tmp/`, then renames it into `new/` on
the same filesystem. Publication uses **no file or directory sync**. A published
file survives a killed producer, but a power loss can lose the newest queued
events. Observations still buffered by the producer retain their flush-window
loss limit. A queued file is not yet imported.

At startup and while serving, the daemon imports many complete files in one
synced transaction. It commits events, sequences, totals and ID/checksum markers
before removing the files. Producer timestamps stay unchanged. Timestamp then
UUIDv7 ID defines event order, not directory or import order. UUIDv7 is monotonic
within one producer, not a causal clock across processes.

Replay has no second effect, including after file deletion, delayed republish or
savings reset. Markers remain for the database lifetime. This intentionally adds
one retained marker per imported write. The `new/` queue is uncapped and can grow
while no daemon runs. Reports see committed data, so they can lag queued work.
All four reports show the pending count without importing it.

Invalid, conflicting or torn files move by rename into unique `bad/` evidence.
The importer does not follow symlinks or nested input and never retries `bad/`.
Doctor shows one aggregate quarantine diagnostic. Quarantined evidence has no
automatic expiry. Only regular `tmp/` files older than 36 hours are removed.
An uncertain database commit blocks import until owner reopen/reconciliation.
Queue or import failures remain visible without failing the accounted tool.

Each drop uses the existing 64 MiB authored-file limit. One import cycle selects
at most 64 files and 64 MiB of encoded input. These work bounds do not cap or
silently discard pending files.

## Read-only reports

`gortex tools receipt`, `savings`, `gain` and `doctor` read committed authored
records through one direct-or-socket route. When the daemon owns the canonical
authored root, a report uses only a socket that confirms that same root.
Otherwise it takes temporary exclusive ownership, opens data read-only, and
closes the data handle before releasing ownership. Reports never start a daemon,
create a missing store, import a legacy ledger or drain pending observations.
Missing, held, corrupt and permission-denied stores remain visible errors.
Doctor keeps its other diagnostics and marks unavailable authored data with its
cause instead of reporting zero savings.

All four reports show pending drops without parsing or importing them.
Savings JSON and the receipt include `pending_drops`; gain includes it at the
top level and in its history section. Doctor reports `accounting_drops.pending`
and one quarantine diagnostic. `gain --no-history` skips history queries and
rendering, but still checks report selection and shows pending drops.

`savings --cache-dir DIR` and `gain --cache-dir DIR` select `DIR/authored` for
a direct read-only report. If a daemon holds it, they refuse rather than using
the default socket or changing the accounting write root. `savings --reset`
requires the matching daemon service. Combining `--cache-dir` and `--reset`
refuses before opening anything. Reset keeps lifetime drop replay markers.

### What the retrieval baseline deliberately does not claim

A retrieval page names more files than its caller would have opened, and naming a file twice does not save reading it twice. Two limits keep the number honest, and both under-report on purpose — the ledger's failure mode must be "Gortex looks worse than it is", never "Gortex invented savings":

- **Once per session, per file.** A file's whole-file baseline is credited at most once per MCP session, whichever call surfaces it first — read-family or retrieval. A repeated search over the same corner of the repo books nothing. This bounds everything a session can ever claim to the cost of reading its repo once.
- **Capped per call.** At most 8 distinct cited files are credited by any single call. A 50-hit `find_usages` page does not mean the caller would have opened 50 files; it would have opened the few hits it cared about, and we cannot know which.

A call that credits no new file books nothing at all, rather than a zero-baseline row: we did not measure that call's counterfactual, so we do not assert one. Reading a whole file through `read_file` still books `saved = 0` — it displaces nothing — which is why a healthy ledger shows read_file at 0% next to the retrieval tools that carry the real savings.

`gortex savings` renders a three-bucket dashboard:

```text
Gortex Token Savings
====================
Cost avoided:   $168.69 (claude-opus-4) across 1,878 calls · 11,246,094 tokens saved

Today       ████████░░░░░░░░   50.0%  saved 9,200 / 18,400 tokens   $0.14
Last 7 days ██████████░░░░░░   62.5%  saved 60,100 / 96,200 tokens  $0.90
All time    ███████████████░   93.3%  saved 11,246,094 / 12,050,716 tokens  $168.69
```

```bash
# Three-bucket dashboard with USD on top
gortex savings

# Per-tool breakdown inside each bucket
gortex savings --verbose

# Headline a single model (fuzzy match: "opus" → claude-opus-4)
gortex savings --model opus

# Bucket "Today" by UTC instead of local time
gortex savings --utc

# Machine-readable output (mirrors the dashboard structure: buckets[].per_tool, cost_avoided_usd, etc.)
gortex savings --json

# Ask the running daemon to wipe cumulative totals and event history
gortex savings --reset

# Override pricing (JSON array of {model, usd_per_m_input})
GORTEX_MODEL_PRICING_JSON='[{"model":"mycorp","usd_per_m_input":5}]' gortex savings
```

Token counts use **tiktoken (`cl100k_base`)** — the tokenizer Claude and GPT-4 actually use — via `github.com/pkoukk/tiktoken-go` with an embedded offline BPE loader, so no runtime downloads. The BPE is lazy-loaded on first call. If init fails for any reason, the package falls back to the legacy `chars/4` heuristic so metrics stay usable.
