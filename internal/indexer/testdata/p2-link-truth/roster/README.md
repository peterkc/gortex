# P2 roster v2 — source labels before Product observation

Base `2210e449d095719c06d7bfe31daf02e1c0afc79b`. See `../OWNERSHIP.md` (SHA `347a7c12db8c54e76c6707c8e2ff1c64bc6592be83c5d8546e92ae486ef3bdca`). The v1 seal is unchanged. No Product output or fresh compiler results were used.

24 roots, 117 files, 187 candidate labels. Core: 167 labels (113 positive, 52 ambiguous/negative, two outside). Separable TS compiler slice: 20 (17 positive, one ambiguous, two outside). All 37 P2 kinds have a positive label and wrong-target candidate. 35 have an explicit ambiguity. `annotated` and `param_of` each have one counted outside-coverage site instead: a synthetic annotation name cannot prove a runtime binding, and the duplicate invalid Go owner cannot prove unique graph ownership. The two TS field-capability sites are outside because the historical properties are variables, not fields. These proposed outside dispositions need review; none earns credit.

The `matches` cohort has one unique within-repository GET pair (consumer symbol to provider symbol), one dynamic-path ambiguity, two skipped pairs (empty symbol and self-pair), and one two-provider ambiguity. The two-provider control requires withholding: both providers compete at the same specificity level, although native Match enumerates both pairs. Judge ambiguity separately at each level; a service-level counterpart does not make a method-level pair ambiguous. Service-level fan-out (one service-level consumer to every provider, or one registration provider to every consumer) is outside b2 coverage because it is not a method-level match. This HTTP-only fixture has zero sites of either shape, so neither can count as a miss or contradiction. Score at Contracts and reopened Search. Cross-repository pairs are not scored. Current Product has no Matches. EF Core labels use the explicit Fluent mapping and forbid the stale attribute target. No fixtures are executed. `arg_of` expects the formal parameter after lift; `returns_to` expects the callee as the source. Generator sites select recorded line zero. For products that record a different anchor, bind the selection to pinned source before Product output. Missing required links are RED, not outside by hindsight.

All labels are source expectations. Go verification is CI-only. The TypeScript compiler still needs separate approval. No Go, CI, Native, or shared checkout mutation was performed.

## Exact-byte repeat-key fixture

`fixtures/gp/flow.go.txt` stores the original Go source bytes. The job
verifies its SHA-256 and writes it as `gp/flow.go` in a fresh fixture root.
The Go compiler witness and Product checkout use that prepared root and
check the pinned bytes before use. The repeat-key probe needs multiple statements
on each selected line; gofmt would split those statements and remove the
same-line collision. The fixture envelope does not change that evidence.
