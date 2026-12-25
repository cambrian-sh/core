# Boot graph goldens

`default.golden` and `all_on.golden` pin the object graph `app` assembles at boot
(`TestPg_BootGraphCharacterization`, Postgres via `PG_TEST_DSN`; ENG-1123).

Regenerate only for an intended wiring change:

    go test ./app/ -run TestPg_BootGraph -count=1 -update-boot-graph

A golden change must name its cause: the commit that changes the graph updates the
goldens in the same change, and its message (or the ticket log) names every added,
removed or changed line and the change that caused it. A diff you cannot attribute
to a landed change is a wiring regression, not a golden to regenerate.

History of golden updates:

- ENG-3115: `+ StudyObjects: authz.scopedObjects` (KernelServices, both goldens): the study layer's
  object reads, whose point-in-time reads also admit never-retracted candidate links (ADR-0185 D2).
- ENG-2708: `+ PlatformScoringRun: *pyrun.PlatformRunner` (KernelServices, both goldens): the
  platform scoring run, the only run that stages held-back data (ADR-0165 D5), handed to premium's
  platform scorer.
- ENG-2609: `+ ActionTypes: *postgres.PgActionTypeStore` (KernelServices, both goldens): the
  store of declared action types (migration 0091) premium's action executor reads (ADR-0169 D1).
- ENG-2525: `+ ActionRecords: *postgres.PgActionRecordStore` (KernelServices, both goldens):
  the one ADR-0154 action record handed to premium's action executor (ADR-0169 D13).
- ENG-2513: `+ ontology-change-relay start=true stop=true` (lifecycles, both goldens) and
  `Lifecycles` len 10 -> 11 (default), 11 -> 12 (all_on): the ADR-0168 D1 ontology change relay, a
  kernel lifecycle started after the plugins' own so the reactive engine has replayed its journal.
- ENG-2102: `+ runTrace: nil` (Kernel, default) and `+ runTrace: *runtrace.Writer`
  (Kernel, all_on): the kernel holds the run-trace file so Shutdown can close it.
- ENG-2241: `- ArtifactOutputDir: string(set)` (ToolExecutor, both goldens): the
  "_artifacts" promotion to the run ledger and data/outputs went with the native
  tool.py handler, its only producer (finishing ENG-1421).
- ENG-1421: `Handler: *proc.ProcessHandler` -> `Handler: nil` (ToolExecutor, both
  goldens): the native tools/*tool.py process handler was deleted with its
  discovery; tools come only from MCP (and kernel tools / local: steps keep their
  own paths), so the executor has no default handler.
- ENG-117: `+ untrustedOutput: *domain.UntrustedOutputGuard` (ToolExecutor, both
  goldens), the MCP response injection scan built from execution.tools.output_scan
  (default on) and passed as ToolExecutorControls.UntrustedOutput.
- ENG-531: `+ ruleOfTwo: *domain.RuleOfTwoGate` (ToolExecutor, both goldens), the
  Rule-of-Two gate built by `app/rule_of_two.go` from execution.tools.rule_of_two
  (default on) and passed to `NewToolExecutor` as a constructor control.
- ENG-2232: `+ freeQueryOpen: false` (ToolExecutor, both goldens), the free-query
  guard's constructor control (ToolExecutorControls.FreeQueryOpen), false because
  execution.tools.free_query.require_explicit_grant defaults to true.
- ENG-2379: `+ sandboxedRun: *pyrun.Runner` (Kernel, both goldens). Shutdown closes the sandboxed run,
  which stops its long-running workers.
- ENG-2358: `+ SandboxedPythonRun: *pyrun.Runner` (KernelServices, both goldens), the
  one sandboxed Python run (ADR-0164 D4) composed by `app/sandboxed_python_run.go`
  from the managed Python env, the tiered sandbox and the staged-inputs stager.
- ENG-2355: `+ RuleBudgets: app.RuleBudgets` (KernelServices, both goldens), mirroring
  execution.rules (ADR-0163 D7) with its defaults for the premium rule store and runner.
- ENG-2169: `+ PipelineDrainerSliceTasks: int=64` and `+ PipelineDrainerWorkers: int=4`
  (KernelServices, both goldens), mirroring execution.pipelines.drainer_slice_tasks /
  drainer_workers for the premium drainers (round-robin per pipeline, bounded workers).
- ENG-2117: `KernelTools len=9` -> `len=10` and `+ company_records *records.tool`
  (both goldens), the read-only company-records kernel tool wired by
  `wireCompanyRecords` (execution.tools.company_records, default on).
- ENG-2164: `+ PythonEnv` (KernelServices), added by a0d6c62 (ENG-2137, plugin
  daemon spawns wait until the Python env is ready) without regenerating the goldens.
- ENG-2138: `+ Heartbeats` and the `daemon-heartbeat-watch` lifecycle (65bfdf5,
  ENG-1348); `+ Derivations` (a202b04, ENG-2122).
- ENG-2135: `+ serving` (Kernel) and `+ Serving` (KernelServices) — the "kernel is
  serving" signal closed right before GRPC.Serve, which plugins' boot-time daemon
  spawns wait on through `KernelServices.AwaitSpawnReady`.
- ENG-1654: `+ DeadLetterRetrier` (Kernel, the late-bound `deadLetterRetrierHolder`) and
  `+ RegisterDeadLetterRetrier` (KernelServices) — the premium reactive engine registers the
  replay behind RetryWatchDeadLetter (failed deliveries only).
- ENG-1657: `+ DeliveryIntents` (Kernel) — the ADR-0090 delivery service with its journal,
  which the operator plane lists and resolves (ListDeliveryIntents / ResolveDeliveryIntent).
- ENG-2011: `KernelTools len=10` -> `len=11` and `+ request_python_package *pypackages.Tool`
  (both goldens), the ADR-0157 D7.9 runtime package request tool wired by
  `wirePythonPackageTool` when the per-agent package service exists.
- ENG-2012: `+ PythonPackages` (Kernel, the `pypackages.Admin` operator seam of the sandbox Python
  lifecycle, contract 0119) and the `python-env-gc` lifecycle (ADR-0157 D7.12: the env root's GC,
  run once the env is ready and after each generation switch or instance release).
- ENG-2350: `+ MayReadClassified: func(context.Context, domain.PrincipalRef, []string) bool`
  (KernelServices, both goldens): the row fence for plugin-owned classified records
  (`authz.MayReadClassifiedFunc`), first used by the premium rule store (ADR-0163 D9).
- ENG-2326: `+ SourceCoverage *postgres.PgSourceCoverageStore` (KernelServices, both goldens) —
  the ADR-0161 D7 source history coverage store the ingress studio drafts into and Arm reads.
- ENG-2327: `+ Conformance *postgres.PgConformanceStore` (KernelServices, both goldens) — the
  ADR-0161 D3 conformance storage port the premium characteristic evaluator writes.
- ENG-2480: `+ StageEvidenceContentBatch: func(context.Context, [][]uint8) ([]domain.CID, error)`
  (KernelServices, both goldens) — `evIngestor.StageMany`, the page-at-a-time twin of
  StageEvidenceContent: a history fill stages a page of bodies in one content-store commit.
- ENG-2376: `+ Datasets: app.DatasetsSettings` (KernelServices, both goldens) — the
  ADR-0165 `execution.datasets` values (link staging cap, events-per-parameter threshold)
  handed to the premium datasets and models packages.
- ENG-2585: `+ KnowledgeBridge *knowledgecommit.Service` (KernelServices, both goldens) — the
  one ADR-0166 knowledge-commit bridge (the same service as the agent plane's ProposeKnowledge),
  so a plugin proposes candidates with span citations and submits one review per knowledge set.
- ENG-2366: `KernelTools len=11 -> 12`, `+ run_python *exploratory.Tool` (both goldens) — the agents'
  exploratory code on the sandboxed Python run (ADR-0164 D4/D6), replacing the Docker code sandbox.
- ENG-2559: `+ OntologyPackages *ontology.Ontology` (KernelServices, both goldens) — the live
  ontology the ADR-0172 package manager installs through, recording pack@version on the
  declarations it writes (ADR-0172 D11).
- ENG-2565: `+ IdentifierDetector: identifiers.Detector` (KernelServices, both goldens) — the
  one personal-identifier detector the outbound identifier guard runs, handed to plugins so the
  ADR-0172 D7 package promotion check reuses it instead of a second set of patterns.
- ENG-2498: `+ StepToolScope: *domain.StepToolLeases` (KernelServices, both goldens) — the step
  tool scope an ADR-0167 agent_form step binds its lease into; the tool executor's per-lease
  ceiling holds the step to its block's tools (owner decision 2026-11-22).
- ENG-2651: `+ SessionContent: *domain.RuleOfTwoGate` (KernelServices, both goldens) — the reader of
  what an agent session consumed, by connected source; the Rule-of-Two gate is now built before
  plugin Build so plugins and the tool executor share its tracker.
- ENG-2757: `+ OutboundIdentifierGuard: *domain.OutboundIdentifierGuard` (KernelServices, both
  goldens) — the kernel's configured outbound identifier guard (nil when off), now built before
  plugin Build so a plugin's own outbound path (a study's data request) and the tool executor run
  the same guard.
- ENG-2822: `+ UnknownToolCalls: *domain.UnknownToolCalls` (Kernel, both goldens) — lists and
  resolves tool calls whose outcome is unknown over the durable action record, for the operator
  plane (ListUnknownToolCalls / ResolveUnknownToolCall).
- ENG-2760: `+ LLMLeaseUsage: func(string) (domain.LeaseTokenUsage, bool)` (KernelServices, both
  goldens) — a plugin reads what a lease used before it releases it (study cost budgets).
- ENG-2939: `+ RunLedgerReader: *app.ledgerReaderHolder` (KernelServices, both goldens) — the
  enforced run-ledger reader holder the sandboxed run already uses, handed to plugins so the premium
  source snapshot writer reads back the Parquet parts it sealed (ADR-0180 D4).
- ENG-2940: `+ RunLedgerExpiry: *app.ledgerExpiryHolder` (KernelServices, both goldens) — the
  ledger store's narrow dataset-entry expirer, so the premium source snapshot sweep expires the
  parts and manifest of a snapshot nothing pins (ADR-0180 D6).
- ENG-2967: `+ SearchMemory: func(context.Context, domain.PrincipalRef, domain.MemorySearchQuery) ([]domain.MemoryHit, error)`
  (KernelServices, both goldens) — the principal-bound memory search seam (ADR-0182 D9): the memory
  stack's read-only recall pass read as the given principal, for premium novelty checks.
- ENG-2968: `+ Embed: func(context.Context, domain.PrincipalRef, []string) (domain.EmbedResult, error)`
  (KernelServices, both goldens) — the versioned embed seam (ADR-0182 D10): the kernel's embedder
  with its identity, for the platform's novelty-check similarity scores.
- ENG-3254: `+ Calendar: *domain.Calendar` (KernelServices, both goldens) — the kernel's one
  calendar, whose DeclaredZone reports the operator's organisation.timezone, so a study's anchor
  grid takes the declared zone (owner decision 2026-11-30).
- ENG-3359: `+ HistoryLoads: authz.scopedHistoryLoads` (KernelServices, both goldens) — the fenced
  history-load read (Substrate.HistoryLoadsSeam): per source and property of a kind, the values from
  declared history loads, so the study catalogue and answerability say what a dataset admits (ADR-0192 D4).
- CAMBR-DF79: `+ RegisterDocumentRouter: func(domain.DocumentRouter)` (KernelServices, both
  goldens) — the graph-head seam for documents that arrive on /v1/ingest; without a registered head
  they enter the kernel's built-in head, domain.FixedDocumentHead (ADR-0380, ENGINE-REQ-4).
- CAMBR-FT123: `+ SpendMeter: *llm.SpendMeter` (Kernel, both goldens) — the one spend ledger (ADR-0131),
  carried on the Kernel so a spend-budget config write applies to the running meter and wakes the
  derivation jobs that wait on a budget (ADR-2112, owner decision CAMBR-QN49).
