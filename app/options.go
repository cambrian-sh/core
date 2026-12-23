package app

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"

	"github.com/cambrian-sh/core/domain"
	subnetwork "github.com/cambrian-sh/core/internal/substrate/network"
)

// Options carries the injection hooks the composition root (Run / bootstrapKernel)
// uses to wire optional or proprietary components. OSS defaults are inert (no
// tracing, no agent-call logging, no reactive engine); a downstream (premium)
// binary supplies real implementations and reuses the same bootstrap. ADR-0057 (Model C).
//
// This is the OSS-exported extension surface. Keep it minimal — additions here are
// public API.
type Options struct {
	// TraceWrapper wraps every acquired generator at the Provider's Acquire
	// chokepoint (ADR-0042). OSS default: identity. Premium: a Langfuse wrapper.
	// A nil value disables wrapping.
	TraceWrapper func(g domain.Generator, subsystem string) domain.Generator

	// AgentCallLogger records agent-initiated LLM calls (GenerateViaModelStream).
	// OSS default: nil (the call site nil-checks it). Premium: a Langfuse logger.
	AgentCallLogger subnetwork.AgentCallLogger

	// NewSignalReceiver, when non-nil, builds the reactive SignalReceiver (+ watch
	// CRUD handler) from the OSS capability bundle. OSS default: nil → the Watcher is
	// used (LTM enrichment + Planner dispatch). The premium binary injects a function
	// that constructs the ReactiveEngine. ADR-0032 / ADR-0057.
	NewSignalReceiver func(KernelServices) (domain.SignalReceiver, domain.WatchConfigHandler)

	// NewCredentialSource, when non-nil, builds the outbound-credential provider
	// (ADR-0141): the domain.CredentialSource the MCP connector asks for a
	// per_user / either server's credential on every call. OSS default: nil →
	// no per-user accounts (those servers fail closed; shared servers use the
	// config-stored credential as always). Premium injects its accounts plugin.
	NewCredentialSource NewCredentialSourceFunc

	// Entitlements decides which plugins may activate (ADR-0082 D3). It is consulted at
	// the single chokepoint in applyPlugins, BEFORE a plugin registers, so an unentitled
	// plugin contributes nothing at all. nil ⇒ every declared plugin activates: the OSS
	// default, since the OSS build ships no paid plugins and so gates nothing. A premium
	// binary supplies a licence-backed provider once billing launches.
	//
	// Tier-3 never-pluggable: a plugin must NOT be able to set this (self-granting).
	Entitlements EntitlementProvider

	// Plugins is the compile-time plugin set (ADR-0074). Each plugin's Register declares
	// its contributions (signal receiver, extra gRPC services, trace wrapper, lifecycle
	// hooks…) which are folded into the effective Options at boot. Plugins coexist with
	// the directly-set fields above. OSS default: empty (no plugins).
	Plugins []Plugin

	// Authorizer is the access-control DECISION POINT (ADR-0085). OSS default: nil,
	// which the composition root replaces with domain.AllowAllAuthorizer — the
	// correct semantics for a single-tenant, unscoped open-source deployment. A
	// premium policy plugin supplies a real one, which fails CLOSED.
	//
	// Tier-1 replace-one (ADR-0074): at most one plugin may own the decision. The
	// ENFORCEMENT POINTS that consult it are not pluggable at all — a missing
	// plugin must mean "no policy", never "no check".
	Authorizer domain.Authorizer

	// IngressResolver answers which principals are registered ingresses and what
	// surface the kernel stamps on sessions they open (ADR-0090 D2/D3). nil — the
	// OSS default — means nothing is an ingress and every surface stays
	// transport-derived, which is exactly the behaviour before ADR-0090.
	//
	// It is separate from Authorizer on purpose: the Authorizer DECIDES using a
	// surface, this SUPPLIES one. Folding them would let a decision point choose
	// its own inputs.
	IngressResolver domain.IngressResolver

	// IdentityResolver answers "who is this external sender?" on the inbound path
	// (contract 0077).
	//
	// nil means the surface IS the identity: a policy links to "chat:telegram", so
	// every sender who finds the bot has the same reach and "@unknown_4471" is
	// governed by the same rule as a named colleague — not because they are
	// different people, but because nobody is.
	IdentityResolver domain.IdentityResolver

	// RuleEvaluator answers core references to rules (ADR-0163 D10): premium
	// registers its evaluator (Registry.SetRuleEvaluator). nil means the OSS
	// default, domain.FailClosedRuleEvaluator: every answer unknown, so a
	// precondition that references a rule blocks.
	RuleEvaluator domain.RuleEvaluator

	// ObjectModelValues answers the model values object reads carry
	// (ADR-0165 D13): premium's models plugin registers its source
	// (Registry.SetObjectModelValueSource). nil means the OSS default,
	// domain.NoObjectModelValues: no read carries a model value.
	ObjectModelValues domain.ObjectModelValueSource

	// NewAuthenticator, when non-nil, builds the Authenticator every operator-plane
	// interceptor and the HTTP admin routes resolve bearers through (ADR-0142 D1).
	// It receives the principal registry and the OSS default (local accounts plus
	// the one configured OIDC issuer), so it may wrap or replace it. nil ⇒ the OSS
	// default. Tier-1 replace-one (Registry.SetAuthenticator).
	NewAuthenticator NewAuthenticatorFunc

	// ApprovalRoleHolders, when non-nil, is the source of role:<name> approval
	// rules (ADR-0142 D18, Registry.SetApprovalRoleHolders), injected into the
	// hub at construction behind a fail-closed indirection. nil ⇒ the OSS
	// default domain.StoredApprovalRoles.
	ApprovalRoleHolders ApprovalRoleHoldersSource

	// ApprovalPeople, when non-nil, gates person:<id> approval rules on the
	// person being active (ADR-0142 D18, Registry.SetApprovalPeople), injected
	// into the hub at construction behind a fail-closed indirection. nil ⇒ the
	// OSS default domain.AllPeopleActive.
	ApprovalPeople ApprovalPeopleSource

	// RoleMappingOwner names the plugin that maps identity-provider groups and
	// roles to Cambrian roles (ADR-0142 D15; Registry.DeclareRoleMappingOwner).
	// When set, a non-empty identity.oidc.role_map fails the boot. Empty in plain
	// OSS core, which keeps the static role map.
	RoleMappingOwner string

	// PolicyAdmin is the policy ADMINISTRATION surface behind the operator plane's
	// scope/vocabulary/explain RPCs. nil in OSS ⇒ those RPCs return Unimplemented,
	// the same shape as WatchConfigHandler.
	PolicyAdmin domain.PolicyAdmin

	// ExtraServices, when non-nil, is invoked with the kernel's gRPC server AFTER the
	// core services (Orchestrator, Health, OperatorConsole) are registered and BEFORE
	// Serve, letting a downstream (premium) binary mount ADDITIONAL gRPC services that
	// it defines in its OWN proto — so the OSS operator contract stays untouched
	// (ADR-0073). Any service mounted here inherits the server-level operator auth
	// interceptors, so it is authenticated exactly like the OperatorConsole plane, not
	// a bypass. OSS default: nil (no extra services). ADR-0057 (Model C) / ADR-0073.
	ExtraServices func(*grpc.Server)

	// AgentGRPCServices mounts premium-owned gRPC services on the AGENT plane
	// (ADR-0118 D3), keyed by fully-qualified gRPC service name (e.g.
	// "cambrian.premium.substrate.SubstrateRetrieval"). Declaring the name is
	// what routes auth: these services are exempt from the operator bearer,
	// stamped SurfaceAgent, and have the caller principal seeded from
	// x-agent-id metadata by the kernel's interceptors — exactly as trustworthy
	// as the rest of the agent plane (the SEC-03 residual applies equally). No
	// premium service name is ever hardcoded in OSS; the declaration IS the
	// registration. OSS default: nil. Plugins contribute through
	// Registry.AddAgentGRPCService.
	AgentGRPCServices map[string]func(*grpc.Server)

	// OperatorMethodRoles classifies premium operator-plane methods for the
	// operator role gate, keyed by FULL method name
	// ("/cambrian.premium.accounts.AccountsAdmin/StartAccountConnect"). Core names
	// no premium method: the plugin that serves a method declares its class
	// (Registry.DeclareOperatorMethodRoles); this field is the directly-set form,
	// merged with the plugins' declarations (a disagreement fails the boot). OSS
	// default: nil — every premium method follows the fail-closed naming rule.
	OperatorMethodRoles map[string]OperatorMethodRole

	// ApprovalClasses route approvals raised under a plugin's own action class
	// (e.g. premium's domain-knowledge reviews to the set's area owner). Core's
	// shipped approval policy names no premium class: the plugin declares its
	// rows (Registry.DeclareApprovalClass); this field is the directly-set form,
	// merged with the plugins' declarations. Layered over the shipped rows and
	// under the operator's approvals config. OSS default: nil — an undeclared
	// class falls to the "*" row (operator).
	ApprovalClasses []domain.ApprovalClassRule

	// SubstrateConsultant, when non-nil, is consulted by the fact-lane retrieval
	// path AFTER final assembly (ADR-0118 D5): it answers the modelled part of a
	// query exactly through the SCOPED substrate seam and returns citations that
	// ride a synthetic, non-displacing result row. Any error or refusal fails
	// open to the ordinary answer. OSS default: nil — the call site is a nil
	// check and kernel behaviour is bit-identical. Plugins contribute through
	// Registry.SetSubstrateConsultant.
	SubstrateConsultant domain.SubstrateConsultant

	// DecisionObserver, when non-nil, receives a value-copy record of every completed
	// retrieval (ADR-0103 D3). It observes AFTER assembly and cannot influence, delay
	// or fail a query — retrieval reads fail open, and a provenance lane must not be
	// able to invert that. OSS default: nil, which leaves the emit site a nil check
	// and kernel behaviour bit-identical. Plugins contribute through
	// Registry.AddDecisionObserver; this field is the directly-set equivalent.
	DecisionObserver domain.DecisionObserver
	// AgentActivityObserver receives agent tool activity (which tool, which args,
	// and its outcome) keyed by the caller's session token. Operator-facing and
	// append-only; see domain.AgentActivity for why it is not ProgressUpdate.
	AgentActivityObserver domain.AgentActivityObserver
	// LoginObserver receives every operator Login attempt, success or failure
	// (ADR-0130 1f). Observation only: the login limiter runs without it.
	// Plugins contribute through Registry.AddLoginObserver; this field is the
	// directly-set equivalent. OSS default nil.
	LoginObserver domain.LoginObserver
	// OperatorRefusalObserver hears each operator-plane role refusal of a
	// signed-in caller (ADR-2108). Observation only: the role gate refuses the
	// call without it. Plugins contribute through
	// Registry.AddOperatorRefusalObserver; this field is the directly-set
	// equivalent. OSS default nil.
	OperatorRefusalObserver domain.OperatorRefusalObserver
	// LinkObserver hears every link a person confirms, and every confirmed link
	// a person retracts, in the operator review lane, after it is durable
	// (ENG-2419, ENG-2433; the characteristic evaluator re-judges the linked
	// objects). Observation only. Plugins contribute through
	// Registry.AddLinkObserver; this field is the directly-set equivalent. OSS
	// default nil.
	LinkObserver domain.LinkObserver
	// LedgerCitationObserver hears every run-ledger entry recorded with read
	// citations, after it is durable (ADR-0165 D5: the premium exposure ledger
	// detects agent reads overlapping held-back evaluation data). Observation
	// only. Plugins contribute through Registry.AddLedgerCitationObserver;
	// this field is the directly-set equivalent. OSS default nil.
	LedgerCitationObserver domain.LedgerCitationObserver

	// Hooks are plugin-declared ADR-0139 D11 lifecycle hooks, run with the
	// operator's execution.hooks in one chain (priority, then name). A hook can
	// only narrow a decision, never widen it. Plugins contribute through
	// Registry.AddHook; this field is the directly-set equivalent. OSS default nil.
	Hooks []domain.Hook
	// FinalAnswerChecks decide whether the single-agent lane's final answer may
	// end a run (domain.FinalAnswerCheck; ENG-3236): every check must accept, a
	// refusal goes back to the agent, and a check error refuses. Plugins
	// contribute through Registry.AddFinalAnswerCheck; this field is the
	// directly-set equivalent. OSS default nil (no checks).
	FinalAnswerChecks []domain.FinalAnswerCheck
	// ToolCallRecorders see every attempted tool call before the executor
	// decides it, with its raw arguments and lineage (domain.ToolCallRecorder;
	// ENG-3244); a recording error refuses the call. Plugins contribute through
	// Registry.AddToolCallRecorder. OSS default nil (none).
	ToolCallRecorders []domain.ToolCallRecorder
	// OntologyDraftChecks run on every agent-drafted ontology change before it
	// reaches its approver; their findings are stored with the draft and
	// shown to the approver, never a condition of it (domain.OntologyDraftCheck;
	// ENG-3462). Plugins contribute through Registry.AddOntologyDraftCheck.
	// OSS default nil (none).
	OntologyDraftChecks []domain.OntologyDraftCheck
	// RequestIntakes run when a single-agent request starts, before its agent's
	// first step (domain.RequestIntake; ENG-3271); an error refuses the
	// request. Plugins contribute through Registry.AddRequestIntake. OSS
	// default nil (none).
	RequestIntakes []domain.RequestIntake
	// HookObserver receives every hook invocation record (the D7 event-log seam).
	// Observation only; must return promptly. Plugins contribute through
	// Registry.AddHookObserver. OSS default nil (invocations are still logged).
	HookObserver domain.HookObserver

	// EvidenceTransformers are the transformation-stage consumers of the
	// evidence outbox (ADR-0108 D3). Plugins contribute through
	// Registry.AddEvidenceTransformer; empty means the outbox consumer never
	// starts, which is correct — a consumer with no consumers is the unwired
	// trap with a ticker.
	EvidenceTransformers []domain.EvidenceTransformer

	// ErasureParticipants erase a plugin's own evidence-keyed rows inside the ADR-0137
	// erase transaction, before the evidence rows go (S7: premium ingress studio).
	// Plugins contribute through Registry.AddErasureParticipant. OSS default nil.
	ErasureParticipants []domain.ErasureParticipant
	// InputsRepairedParticipants mark a plugin's own records built on object
	// reads (premium's method citations) when a mapping repair replaces the
	// rows behind them, inside the retirement transaction, as run-ledger
	// entries are marked (ADR-0161 D10). Plugins contribute through
	// Registry.AddInputsRepairedParticipant. OSS default nil.
	InputsRepairedParticipants []domain.InputsRepairedParticipant
	// ErasureObserver receives every executed erasure's content-free receipt after
	// commit (ADR-0137 D8: the premium signed receipt). Plugins contribute through
	// Registry.AddErasureObserver (fanned into one). OSS default nil — the OSS record
	// is the memory_erasures row itself.
	ErasureObserver domain.ErasureObserver
	// ErasureTailSteps are plugin steps of the ADR-0137 D7 async tail (records a plugin
	// keeps outside Postgres that derive from erased ones, e.g. the premium reactive
	// engine's dead letters), queued once per executed request and run by the erasure
	// worker. Plugins contribute through Registry.AddErasureTailStep. OSS default nil.
	ErasureTailSteps []domain.ErasureTailStep

	// KnowledgeKinds and ResolutionAuthorities feed the ADR-0110 kind
	// registry, validated as a unit at boot: a malformed spec, a duplicate
	// kind, or a policy nobody registered refuses to start rather than
	// falling back silently.
	KnowledgeKinds        []domain.KindSpec
	ResolutionAuthorities []domain.ResolutionAuthority

	// RelationSpecs declare the link verbs of the identity plane (five-planes
	// step 2; FIVE-PLANES-BUILD.md amendment S3), validated at boot by
	// NewRelationRegistry over the built-in seeds `same_as` and
	// `preceded_and_shares_entities`. Plugins contribute through
	// Registry.AddRelationSpecs; this field is the directly-set equivalent.
	// Empty is a working deployment — the seeds are what the kernel's own
	// lanes need, and a verb nobody declared is refused at the write rather
	// than admitted at some default.
	RelationSpecs []domain.RelationSpec
}

// DatasetsSettings is execution.datasets as KernelServices hands it to plugins
// (ADR-0165), with defaults applied, so no plugin imports internal/config.
type DatasetsSettings struct {
	// MaxStagedBytes caps the dataset parts one sandboxed call stages by link.
	MaxStagedBytes int64
	// EventsPerParameterThreshold: events per model parameter at or above it →
	// rolling-origin evaluation; below it → the small-data path (ADR-0165 D5).
	EventsPerParameterThreshold float64
}

// KernelServices is the OSS-provided capability bundle handed to every plugin's Build phase
// (ADR-0082 D7/D12). Every field is an interface — a plugin depends on these, never on the
// kernel stacks. This is the spike-validated seam (ADR-0057 D14).
//
// It is deliberately GENERIC: nothing here is reactive-specific except two leftovers.
// WatchStore and Journal still carry reactive vocabulary because replacing them with the
// namespaced PluginStore (ADR-0082 D7) requires domain.WatchConfig to leave the OSS domain
// package — which is blocked until the watch RPCs move to a premium-owned proto (D8).
// Until then they remain, documented as debt rather than silently tolerated.
type KernelServices struct {
	// Principals is the principal registry (ADR-0142 D3): the ONE store of record
	// for persons. Premium's referenced-principal import writes through it, and its
	// PrincipalDirectory answers registry ∪ legacy references during migration.
	Principals domain.PrincipalRegistry

	Manager    ReactiveAgentDispatcher // direct dispatch + daemon lifecycle
	Dispatcher domain.StepDispatcher   // selection + invocation (the Dispatcher)
	// Ingestor is the full-fidelity memory write (ADR-0104 D3): one write path, so
	// a lane that receives content puts it in the brain rather than beside it.
	// nil ⇒ this deployment has no ingestion pipeline, and a caller must say so
	// rather than silently detecting over content nobody stored.
	Ingestor ReactiveMemoryIngestor
	// Documents resolves a reference to its content, scope-enforced by the kernel.
	// nil ⇒ this deployment cannot resolve references, and an action that needs one
	// must say so rather than proceeding without evidence.
	Documents ReactiveDocumentReader
	// SearchMemory searches principal-serving memory AS the given principal
	// (ADR-0182 D9): the memory stack's read-only recall pass
	// (QueryService.SearchMatches) over MemoryStack.Reader(), with the
	// principal's read predicate resolved by the kernel's Authorizer and carried
	// on the context into the store's query. It takes a principal, never a
	// predicate; no predicate refuses with domain.ErrQueryDenied. nil when the
	// deployment has no memory stack.
	SearchMemory func(ctx context.Context, principal domain.PrincipalRef, q domain.MemorySearchQuery) ([]domain.MemoryHit, error)
	// Embed turns texts into vectors with the kernel's configured embedder,
	// the one memory is written with, and returns the embedder's identity
	// (provider, model, dimensions) so every score computed from the vectors
	// records it (ADR-0182 D10). It writes nothing; a zero principal is
	// refused. nil when the kernel has no embedder.
	Embed   func(ctx context.Context, principal domain.PrincipalRef, texts []string) (domain.EmbedResult, error)
	Planner ReactivePlanner // plan generation for start_plan actions
	// PlanExecutor runs a generated plan through the kernel's real DAG executor —
	// the Orchestrator.Execute path, with its per-step ADR-0018 budget leases,
	// session/run persistence and checkpoints (PREM-0032 start_plan). Late-bound:
	// it answers an error until the server exists, which is after plugin Build
	// but before anything fires. nil only in a kernel built without one; a plugin
	// must then refuse start_plan rather than accept it and run nothing.
	PlanExecutor  domain.PlanExecutor
	LLM           domain.Generator      // LLM condition evaluation
	WatchStore    ReactiveWatchStore    // WatchConfig persistence (BBolt) — being retired
	PipelineStore ReactivePipelineStore // authored pipeline persistence (BBolt)
	EventBus      domain.EventBus       // daemon-crash subscription, emit_event
	// Journal is the durable-execution surface (REACT-01 / ADR-0061): signal
	// journal + per-watch ack cursor + exactly-once idempotency + dead-letter.
	// May be nil — a nil journal leaves the engine in its pure in-memory mode
	// (today's behavior), so OSS builds and existing tests are unaffected.
	Journal ReactiveJournal
	// AcquireLLMToken provisions a managed-LLM session token (ADR-0018) for a
	// direct-dispatch consumer that dispatches an agent OUTSIDE the planner/DAG path —
	// where tokens are normally issued (server.go:493). The ADR-0080 chat manager needs
	// this: without a `_session_token_id` on the handoff Context, the dispatched agent's
	// GenerateViaModelStream call is rejected UNAUTHENTICATED. Returns the token id and a
	// release func to call when the turn completes. Nil when no gateway is configured.
	//
	// The lease it returns is AGENT-UNBOUND. Under ADR-0139 D8 an agent may present only a
	// lease bound to itself, so this lease is usable in-process and by non-agent
	// principals only (a plan-level budget, say). A consumer that hands the lease to an
	// agent uses AcquireAgentLLMToken instead, or binds it itself.
	AcquireLLMToken func(ctx context.Context, tokenLimit int, ttl time.Duration) (tokenID string, release func(), err error)
	// AcquireAgentLLMToken is AcquireLLMToken with the lease bound to agentID at mint, so
	// the agent the consumer dispatches can spend under it and no other agent can
	// (ADR-0139 D8, T-20261104-leases-minted-with-no-agentid-are-usable-by-any). An empty
	// agentID is an error. Nil gateway ⇒ ("", no-op, nil), as for AcquireLLMToken.
	AcquireAgentLLMToken func(ctx context.Context, agentID string, tokenLimit int, ttl time.Duration) (tokenID string, release func(), err error)
	// LLMLeaseUsage reports the tokens the model calls under a lease minted by
	// AcquireLLMToken / AcquireAgentLLMToken used so far (ENG-2760; ADR-0167 D14
	// study cost budgets). Read it BEFORE calling the lease's release: a
	// released lease is gone and reports ok=false, as does an unknown lease or
	// a kernel with no gateway. Never nil in a running kernel.
	LLMLeaseUsage func(tokenID string) (usage domain.LeaseTokenUsage, ok bool)

	// StepToolScope bounds one agent step's lease to that step's tools
	// (ADR-0167 agent_form, test I1; owner decision 2026-11-22, ENG-2498): a
	// plugin mints the step's lease with AcquireAgentLLMToken, binds the step's
	// tools here, hands the lease to the agent on a fresh instance
	// (domain.WithDedicatedInstance) and forgets it when the step ends. It is a
	// source of the tool executor's per-lease ceiling, so a call outside the
	// list is refused and logged by the kernel. Never nil in a running kernel.
	StepToolScope domain.StepToolScope

	// Agents lists registered agents, so a plugin can tell a real principal from
	// one that only a policy link mentions (contract 0074 ListPrincipals).
	//
	// Read-only by construction — the port carries GetAllAgents and nothing else,
	// because a plugin that could MUTATE the registry could mint principals for
	// itself, and the whole value of the orphan check is that it compares against
	// a set the plugin does not control.
	Agents domain.AgentLister

	// RegisterAgent adds ONE agent definition to the live registry, so a plugin
	// that gains a new unit at runtime does not need a restart to run it.
	//
	// This is a deliberate narrowing of the read-only rule above, not a
	// repeal of it. The seam is bounded at construction, in buildPlugins:
	//
	//   - the id must sit in the plugin's OWN namespace ("<plugin-id>_…"), so a
	//     plugin cannot mint a principal that policy elsewhere refers to;
	//   - System is forced false, so no privilege can be granted this way.
	//
	// What it deliberately does NOT do is register an INGRESS. A new agent has
	// no surface until an operator registers one on the access plane (ADR-0090
	// D2), so the reach a plugin can grant itself here is exactly none: it can
	// create a unit that runs, not a door that traffic arrives through.
	//
	// nil in tests and in any kernel built without a registry — a plugin must
	// degrade to "this takes effect on the next start" rather than panic.
	RegisterAgent func(domain.AgentDefinition) error

	// RegisterPipelineLister contributes the operator console's reactive-pipeline
	// read surface (contract 0087, ADR-0114 D33/D34).
	//
	// A plugin registers rather than the kernel reaching into it, because the
	// authored pipelines live in the plugin that authors them and the console has
	// no business knowing that package exists.
	//
	// nil in a kernel built without an operator plane — a plugin must degrade to
	// "nothing is listed" rather than panic.
	RegisterPipelineLister func(domain.PipelineLister)

	// RegisterPipelineDryRunner contributes the shadow-run surface (contract
	// 0088).
	//
	// Separate from the lister, and singular where that one aggregates. Listing
	// is a union — every source contributes rows and the console shows them all.
	// A dry run names ONE pipeline and asks what it would do, so a second
	// contributor could only answer about a pipeline it does not own. Last
	// registration wins, and in practice only the reactive plugin registers one.
	//
	// nil in a kernel built without one — the RPC then refuses by name rather
	// than reporting that nothing would happen.
	RegisterPipelineDryRunner func(domain.PipelineDryRunner)

	// RegisterPipelineAuthor contributes the canvas read surface (contract
	// 0089): read one authored revision, and compile a graph without storing it.
	//
	// Singular for the same reason as the dry runner — both name ONE pipeline,
	// where listing is a union over every source.
	//
	// nil in a kernel built without one — the RPCs then refuse by name rather
	// than answering with an empty graph a canvas would draw.
	RegisterPipelineAuthor func(domain.PipelineAuthor)

	// RegisterPipelineWriter contributes the draft-save surface (contract 0090).
	//
	// Separate from RegisterPipelineAuthor, matching the separate port: the read
	// surface's guarantee is that it cannot write, and a build can legitimately
	// have one without the other.
	RegisterPipelineWriter func(domain.PipelineWriter)

	// RegisterPipelineLifecycle contributes the transition surface (contract
	// 0093): draft → validated → published → armed, and back to published,
	// which is the pause. Separate from the writer for the same reason the
	// writer is separate from the author — this surface cannot edit a graph,
	// only move a revision through gates the registry already holds.
	RegisterPipelineLifecycle func(domain.PipelineLifecycle)

	// RegisterIngressLister contributes the list of ADR-0090 registered
	// ingresses, so surfaces that describe ingresses can name them all rather
	// than only the ones a particular plugin authored.
	//
	// nil in a kernel with no registry — a plugin degrades to "none registered".
	RegisterIngressLister func(domain.IngressLister)

	// RegisterIngressSchemaDeclarer contributes the schema half of the
	// ADR-0090 registry (ADR-0117): recording what a registered ingress's
	// items carry, so a plugin that owns an entry point can declare its
	// payload contract instead of the deployment inferring it from captures.
	RegisterIngressSchemaDeclarer func(domain.IngressSchemaDeclarer)

	// RegisterIngressDeregistrar contributes the WRITE half of the ADR-0090
	// registry — withdrawing an entry organ when the plugin that owns it removes
	// it. Separate from the lister for the same reason the interfaces are
	// separate: listing and withdrawing are different powers.
	RegisterIngressDeregistrar func(domain.IngressDeregistrar)

	// RegisterIngressRegistrar contributes the CREATE half of the ADR-0090
	// registry. It existed only as an admin RPC, so a deployment could arm five
	// ingresses and register none — every surface then falls back to
	// transport-derived and no policy can be scoped to an entry point at all.
	// The absence is invisible: the registry looks correctly empty.
	RegisterIngressRegistrar func(domain.IngressRegistrar)

	// RegisterIngressPipelineRetirer contributes the removal of a pipeline armed
	// for an entry organ that has been withdrawn.
	RegisterIngressPipelineRetirer func(func(ctx context.Context, agentID string) error)

	// RegisterTurnRouter contributes the seam that shapes what happens around an
	// admitted conversational turn.
	//
	// Reached only AFTER admission — the ingress daemon authenticated the sender
	// at its external surface, and the kernel has already applied the namespace,
	// the identity binding, blocked senders and the stranger policy. A router
	// cannot see or skip any of it (ADR-0090 D2).
	//
	// nil ⇒ turns run directly, which is every deployment's behaviour today.
	RegisterTurnRouter func(domain.TurnRouter)

	// RegisterDocumentRouter contributes a graph head for documents that arrive
	// on a data entry point (/v1/ingest), reached only after admission
	// (ADR-0380, CAMBR-DF79). nil, or a router that answers "not mine" ⇒ the
	// document enters the kernel's built-in head, domain.FixedDocumentHead.
	RegisterDocumentRouter func(domain.DocumentRouter)

	// RegisterPrincipalSchedules contributes the store of principal-owned recurring
	// tasks (T-20261106-the-assistant-cannot-set-up-a-recurring-task): the premium
	// reactive plugin implements it on its schedule watches (the ONE scheduler).
	// The kernel then serves the agent-plane ProposeScheduledTask /
	// ListScheduledTasks / ManageScheduledTask (approval-gated, owner = the lease's
	// run principal) and the operator ListScheduledTasks, and advertises
	// "scheduled-tasks". nil in a kernel built without a registry.
	RegisterPrincipalSchedules func(domain.PrincipalSchedules)

	// RegisterStreamRegistry contributes the contract-0074 stream liveness
	// source (T-20261101-contract-0074-watch-liveness-is-never-wired): the premium
	// reactive engine reports whether each watch's source stream is live,
	// unavailable or quarantined and how many watches hold it, and ListWatches
	// shows it. Replace-one: a second registration replaces the first. Nothing
	// registered ⇒ every watch reports "unknown" / refcount -1, as before.
	RegisterStreamRegistry func(domain.StreamRegistry)

	// RegisterDeadLetterRetrier contributes the replay behind OperatorConsole
	// RetryWatchDeadLetter (ENG-1654, owner decision 2026-11-20 option C): the
	// premium reactive engine re-submits a FAILED-DELIVERY dead letter to its watch
	// under the recorded idempotency key; expired signals stay delete-only.
	// Replace-one. Nothing registered ⇒ RetryWatchDeadLetter is Unimplemented and no
	// entry is listed as retryable.
	RegisterDeadLetterRetrier func(domain.WatchDeadLetterRetrier)

	// RunOwnedTurn runs ONE chat turn for a principal, in a conversation that
	// principal owns (created if absent, refused if someone else holds it). The run
	// principal is therefore the owner (ADR-0139 D14): their notes, per-user
	// credentials and read scope apply. A scheduled task's action calls it at each
	// firing. Errors when the chat lane is off; nil only in tests.
	RunOwnedTurn func(ctx context.Context, t domain.OwnedTurn) (domain.Message, error)

	// RegisterPrincipalDirectory contributes the directory that answers "is this a
	// principal the deployment knows?" (T-20261106-conversations-cannot-be-opened-as-a-given).
	// The premium policy plugin implements it; the operator plane consults it before
	// letting an operator open a conversation on a principal's behalf, and refuses
	// act-for when none is registered.
	RegisterPrincipalDirectory func(domain.PrincipalDirectory)

	// IngressTraffic reports who has come through an entry point, from the
	// durable conversation record.
	//
	// The console's "recent inbound" list was built from the access-decision
	// journal, which cannot answer the question it asks: the journal is in-memory
	// and only records when something ASKS the decision point, so a turn that
	// answers a greeting leaves no trace. The panel was empty for exactly the
	// traffic it existed to show. Decisions remain the right source for what
	// POLICY did, and ride along as an overlay.
	IngressTraffic domain.IngressTrafficLister

	// Ingresses is the registered entry-point registry, READ-ONLY.
	//
	// A plugin that mints entry points needs to know whether the surface its
	// traffic will arrive on has actually been registered. A bot with no
	// registration is not broken — it polls, it receives, it answers — but its
	// traffic arrives with NO POLICY attached to the door it came through, and
	// that is the one state a console must never render as healthy.
	//
	// Read-only by construction: registering an ingress MINTS A SURFACE and stays
	// an operator action on the access plane (ADR-0090 D2), because a plugin that
	// could grant itself a surface could widen its own reach.
	Ingresses domain.IngressResolver

	// SetProgressSink installs the ADR-0098 progress channel onto the chat lane.
	// A plugin calls this during Build to start receiving "what is happening now"
	// snapshots; without one the kernel's emission sites are inert.
	//
	// Handed over as a function rather than the service itself so a plugin gets the
	// ONE capability it needs and no access to the turn path around it.
	// nil when the chat lane is not wired (no conversation store, no pool).
	SetProgressSink func(domain.ProgressSink)

	// DeliverProgress sends one supersedable progress snapshot to whatever ingress
	// carries a conversation (ADR-0098 D2). It resolves and re-authorises the address
	// itself, so a plugin never handles delivery addresses.
	//
	// Best-effort: callers are expected to drop the error. nil when there is no
	// ingress delivery path.
	DeliverProgress func(ctx context.Context, conversationID, text string, final bool) error

	// WorkerConsent is the ADR-0127 CL-2 consent/ladder prompt hub. A
	// conversation-surface plugin (Telegram, chat console) subscribes through
	// Watch to render "approve <tool> on <machine>?" / "which machine?" prompts
	// and parking notices, and answers through Submit. The kernel-side gate is
	// fail-closed: with nothing subscribed, every prompt-requiring contributed
	// step refuses with a recorded decision. nil in tests and in kernels built
	// without the lane — a plugin must degrade rather than panic.
	WorkerConsent domain.WorkerConsentHub

	// Approvals is THE addressed approval hub (ADR-0142 D11). A plugin raises
	// approvals addressed to people (Raise; e.g. premium account confirmation),
	// registers the effect of its async kinds (HandleKind), and — stage 2 —
	// installs the hierarchy resolver for relationship rules (SetRelationships).
	// nil in tests and kernels built without it.
	Approvals *domain.AddressedHub

	// SessionContent reads what the calling session has consumed: the source
	// classes and the connected-source names of every item the kernel handed
	// it — memory recalls, company records, objects, tool results (ENG-2651).
	// The session is the kernel-resolved taint scope on the call's ctx (an
	// ExecuteTool-dispatched published tool, an agent-plane gRPC call), never a
	// request field, so an agent cannot declare its own inputs. Never nil from
	// the kernel; an untracked answer (Tracked false) means the provenance is
	// unknown. nil in a KernelServices{} built by a test.
	SessionContent domain.SessionContentReader

	// ActionRecords is the ONE durable action record (ADR-0154 D1; states of
	// ADR-0169 D5): the record premium's action executor drives through
	// proposed, approved, dispatched and on (ADR-0169 D13). The same Postgres
	// table the hub's approval recovery and the tool plane's idempotency use,
	// so an action has one record whichever path touches it. nil when there is
	// no database or migration 0046 is missing; a plugin must then refuse to
	// execute actions rather than keep a record of its own.
	ActionRecords domain.ActionRecordStore

	// ActionTypes is the store of declared action types (ADR-0169 D1; owner
	// decision 2026-11-22 on ENG-2609): per namespace, versioned, immutable
	// per version, saved through ActionType.Validate. Premium's executor
	// reads the (id, version) an action runs under from it; the package
	// installer declares a package's action types with their pack@version.
	// nil when there is no database or migration 0091 is missing; a plugin
	// must then refuse to run actions rather than keep declarations of its own.
	ActionTypes domain.ActionTypeStore

	// SQL is the kernel's Postgres pool, handed to plugins that own their own
	// tables (the policy plugin's agent_scopes / policy objects). nil when no
	// Postgres is configured — a plugin must degrade rather than panic.
	//
	// It is deliberately the concrete pool rather than an interface: a plugin that
	// owns tables owns their schema and their queries, and pretending otherwise
	// would mean re-exporting half of pgx through a seam nobody benefits from.
	SQL *pgxpool.Pool

	// AgentExists reports whether an agent is registered. The policy plugin needs
	// it to tell "registered but unprofiled" (unrestricted) apart from "unknown
	// principal" (fail-closed) — a distinction that decides whether a query
	// returns everything or nothing.
	AgentExists func(agentID string) bool

	// SessionScopes reads the non-forgeable per-session caller term from the
	// persisted session record. The policy plugin composes it with the rest; the
	// kernel never interprets it. nil when no session store is available.
	SessionScopes SessionScopeReader

	// Knowledge is the substrate's typed item/resolution boundary (ADR-0106).
	// A plugin that produces or consumes knowledge items goes through THIS port
	// — never SQL against substrate tables, which is the retrofit debt the
	// boundary exists to prevent (memo §18 phase-2 note). nil when no Postgres
	// is configured.
	Knowledge domain.KnowledgeStore

	// KnowledgeBridge is the kernel's one knowledge-commit bridge (ADR-0166 D2,
	// D3; ENG-2585): candidates with span citations, and one review per
	// knowledge set committed atomically on a person's approval. It is the
	// service the agent plane's ProposeKnowledge drives, so a plugin's
	// proposals and reviews get the same actor stamping, evidence checks and
	// approval handler. Always set by the composition root (boot refuses to
	// start without the bridge).
	KnowledgeBridge KnowledgeBridge

	// DeregisterIngress removes an entry organ's registration (ADR-0090).
	//
	// A plugin that OWNS an entry point — a Telegram bridge, say — must be able
	// to withdraw it when the operator deletes it. Without this, deleting a bot
	// stopped its daemon and forgot its token while leaving the registration
	// behind, so the console kept listing an armed pipeline for a bot that no
	// longer existed and nothing in the system disagreed.
	//
	// nil in a build with no ingress registry: a plugin then degrades to "the
	// registration outlives the bot", which is what shipped.
	DeregisterIngress func(ctx context.Context, agentID string) error

	// DeclareIngressSchema records what an ingress's items carry (ADR-0117),
	// on its EXISTING registration. The plugin that owns the entry point is
	// the one party that knows its payload contract a priori — a Telegram
	// bridge does not need fifty captures to learn it forwards `text`. Errors
	// name their constraint (an unregistered agent among them); nil-safe in a
	// build with no registry, where declaring is a no-op rather than a fault.
	DeclareIngressSchema func(ctx context.Context, agentID string, fields []domain.IngressSchemaField) error

	// RegisterIngress declares an entry organ, at the moment it becomes one.
	//
	// Arming is that moment: it is when the outside world can first reach the
	// ingress, and it is already an operator-gated act, so no new authority is
	// created by registering there. What the caller must NOT do is name an
	// arbitrary surface — an ingress registers itself under a surface derived
	// from its own id, or a new entry point could be dressed in an existing
	// one's policy.
	//
	// nil-safe in a build with no registry, where registering is a no-op rather
	// than a fault — the same degradation as its three siblings.
	RegisterIngress func(ctx context.Context, reg domain.IngressRegistration) error

	// RetireIngressPipeline removes the pipeline armed for an entry organ that
	// has been removed.
	//
	// Paired with DeregisterIngress rather than folded into it: the registration
	// and the pipeline are owned by different plugins, and a single call would
	// make one of them responsible for the other's storage.
	RetireIngressPipeline func(ctx context.Context, agentID string) error

	// TracePipelinePayloads mirrors execution.llm.trace_pipeline_payloads so a
	// plugin can honour it without reading kernel config directly.
	TracePipelinePayloads bool

	// PipelineDrainerEnabled mirrors execution.pipelines.drainer_enabled.
	//
	// Off by default, and deliberately not a side effect of upgrading: turning a
	// drainer on for the first time does not resume a paused system, it starts
	// one. Whatever is already queued executes immediately, against the plan
	// revision each run was PINNED to rather than any correction made since —
	// which on a deployment that had never drained meant hundreds of runs, some
	// belonging to an ingress that had been deleted.
	PipelineDrainerEnabled bool
	// PipelineDrainerSliceTasks and PipelineDrainerWorkers mirror
	// execution.pipelines.drainer_slice_tasks / drainer_workers (ENG-2169): a
	// pipeline's share of one drainer turn (round-robin fairness across
	// sources) and how many claimed tasks a drainer runs at once.
	PipelineDrainerSliceTasks int
	PipelineDrainerWorkers    int

	// RuleBudgets mirrors execution.rules (ADR-0163 D7, ENG-2355), defaults
	// filled in: the bounds the premium rule store checks at save and every
	// rule evaluation runs under.
	RuleBudgets RuleBudgets

	// RuleEvaluator is the kernel's rule evaluator port (ADR-0163 D10): the
	// one a plugin registered through Registry.SetRuleEvaluator, else the OSS
	// default domain.FailClosedRuleEvaluator. Never nil.
	RuleEvaluator domain.RuleEvaluator

	// RunLedger records entries in the run ledger (ADR-0145 D1) for a plugin
	// that produces a recorded decision outside a tool call or plan step — a
	// pipeline's rule-reference step (ADR-0163 D8, ADR-0161 D10 citations).
	// The kernel's classifying writer, bound once the ledger is wired (after
	// plugin Build); with the ledger off (execution.ledger.enabled false) every
	// Record fails with domain.ErrRunLedgerUnavailable. Never nil.
	RunLedger domain.LedgerWriter

	// RunLedgerReader reads run-ledger entries for a plugin that must read
	// back what it sealed there: a source snapshot's Parquet parts, which a
	// study re-run reads instead of the live source (ADR-0180 D4). It is the
	// ENFORCED reader (authz.EnforcingLedger): the caller's scope predicate
	// on ctx fences every read, absent and forbidden answer the same nil.
	// Bound with the tool plane after plugin Build, like RunLedger; unbound
	// or with the ledger off, every read fails with
	// domain.ErrRunLedgerUnavailable. Never nil.
	RunLedgerReader domain.LedgerReader

	// RunLedgerExpiry ends the retention of dataset-kind ledger entries early
	// (ADR-0180 D6): the premium source snapshot sweep expires the parts and
	// manifest of a snapshot nothing pins any more. Only dataset_part and
	// dataset_manifest entries are touched. Bound with the tool plane after
	// plugin Build; unbound or with the ledger off it fails with
	// domain.ErrRunLedgerUnavailable. Never nil.
	RunLedgerExpiry domain.LedgerDatasetExpirer

	// SandboxedPythonRun is the kernel's one sandboxed Python run (ADR-0164 D4,
	// ENG-2358): decision-grade methods and exploratory analysis code, offline,
	// at a kernel-only tier that refuses on a host that cannot enforce it, under
	// execution.methods' per-run limits and bounded queue, inputs only as a
	// staged snapshot. Never nil: a kernel without a managed Python environment
	// refuses every run with the reason.
	SandboxedPythonRun domain.SandboxedPythonRun

	// PlatformScoringRun is the platform scoring run (ADR-0165 D5, I3;
	// ADR-0157 D6.3; owner decision 2026-11-24, ENG-2708 option A): the same
	// contained run at the first-party tier, and the only run that stages
	// held-back evaluation data (platform-only ledger entries). It is for the
	// platform's own scoring run only — never handed to an agent tool or a
	// method — and a call-site test in premium keeps it there. Never nil: a
	// kernel without the sandboxed run refuses every score with the reason.
	PlatformScoringRun domain.PlatformScoringRun

	// Datasets are the execution.datasets values a plugin's dataset builder and
	// model lifecycle apply (ADR-0165 D2, D5): the per-call cap on dataset parts
	// staged by read-only link and the events-per-parameter threshold that
	// chooses the evaluation design (rolling-origin at or above it, the
	// small-data path below). Defaults applied.
	Datasets DatasetsSettings

	// Events is the substrate's typed event/observation boundary (ADR-0108 D2):
	// point lookups and history over stored rows, exact, nothing embedded.
	// nil when no Postgres is configured.
	Events domain.EventStore

	// Entities mints and reads the identity plane's handles (five-planes step 1).
	// Minting is cheap and idempotent by design: an entity asserts nothing beyond
	// its own existence, so a producer meeting an unseen id mints it rather than
	// dropping the row. nil when no Postgres is configured.
	Entities domain.EntityStore

	// Links is the assertion plane (five-planes step 2) and the enforcement point
	// for its three refusals — undeclared verb, trust ceiling, admissibility.
	// A plugin writes links through THIS seam rather than its own SQL precisely
	// so that a producer cannot exempt itself from them. nil when no Postgres is
	// configured.
	Links domain.LinkStore

	// IdentityScans is the read port the background identity producers scan the
	// substrate through (owner decision 2026-11-14, ENG-1393; ADR-0106 D4): paged,
	// namespace-confined scans of observations, entities, events and links, with
	// ADR-0147 D6 retirements and the access predicate applied inside. A plugin
	// reads substrate rows through THIS, never SQL against substrate tables. nil
	// when no Postgres is configured.
	IdentityScans domain.IdentityScanSource

	// SourceCoverage is the source history coverage store (ADR-0161 D7, D13:
	// core store, premium producer): per (source, kind, property) how much of
	// the property's past the source keeps, drafted by the plugin from its
	// connector and confirmed by a person before the mapping activates. nil
	// when no Postgres is configured.
	SourceCoverage domain.SourceCoverageStore

	// Conformance is the conformance storage port (ADR-0161 D3, D13: core
	// store, premium evaluator): append-only characteristic versions and the
	// evaluations that judge stored observations against them. nil when no
	// Postgres is configured.
	Conformance domain.ConformanceStore

	// Relations is the deployment's link-verb vocabulary (five-planes step 2,
	// D-W5-1): the built-in seeds plus whatever plugins and the config's
	// `relations` section declared, validated once at boot.
	//
	// It is here for the ONE plugin shape that needs it: a surface where a
	// HUMAN names a verb. The store already refuses an undeclared verb, but it
	// refuses at write time, per delivery, hours later and to nobody — so a
	// surface that takes a verb from an operator reads this and refuses while
	// the operator is still there. Nothing else should consult it; validation
	// belongs behind PutLink, where no producer can skip it.
	//
	// It is the LIVE vocabulary (ADR-0149 D2): ask it per use with the
	// namespace at hand (RelationsFor), never cache the registry it returns.
	// nil when this kernel has no identity plane.
	Relations domain.RelationSource

	// Ontology is the live declarations surface (ADR-0149 D2): a namespace's
	// current kinds and relations with their version, Apply (classified;
	// breaking refused; tightening reported, not retro-rejected), and the
	// violations report run AS a principal. Who may Apply is the caller's
	// decision to enforce — the substrate plugin exposes it only as an
	// Operator-only, audited RPC. nil when no Postgres is configured.
	Ontology domain.Ontology

	// OntologyPackages is the live declarations surface the package manager
	// installs through (ADR-0172 D3, D11): Apply with the change's
	// pack@version recorded on the declarations version it writes, and reads
	// of which package version declared each kind and relation in force.
	// Declarations rows are append-only, so removing a package keeps them and
	// their provenance. Who may install is the caller's decision to enforce
	// (the package manager's person approval). nil when no Postgres is
	// configured.
	OntologyPackages domain.OntologyPackages

	// OntologyRebuilds waits until no object-table rebuild an ontology change
	// started is pending (ENG-1114). Apply returns once the declarations are
	// in force; stale tables then rebuild in the background and reads that
	// depend on rows not yet recomputed answer domain.ErrObjectsRebuilding.
	// nil when no Postgres is configured.
	OntologyRebuilds domain.OntologyRebuilds

	// OntologyDrafts reads an agent-drafted ontology change in full for the
	// person deciding its ontology_change approval (ADR-0149 D2;
	// T-20261113-approvers-of-an-ontology-change-see-only-a-200): the change, its
	// classification, base version, proposer, the current spec under each name
	// it names, and a dry run against the current declarations. Read-only; the
	// substrate plugin serves it as an Operator-only RPC. nil when no Postgres
	// is configured.
	OntologyDrafts domain.OntologyDraftReader

	// Objects is the read side of the per-kind object tables (ADR-0149 D6, D7):
	// ListObjects (the closed objects query: filters, typed links, sort, keyset
	// paging, groups and metrics) and GetObject (one object page), run AS a
	// principal — the predicate resolves inside the kernel exactly as for
	// QueryKnowledge, and access is per property. nil when no Postgres is
	// configured.
	Objects domain.Objects

	// StudyObjects is Objects for the study layer only (ADR-0185 D2, owner
	// decision W2): its point-in-time reads (BatchAsOf, GetObjectAsOf, as-of
	// lists' link filters) also follow candidate links that were never
	// retracted, under the same scope fences, each returned with its state
	// and confidence. A plugin uses it for a study's dataset builds and
	// previews only; chat answers, list_objects, monitors, rules and actions
	// use Objects. nil when no Postgres is configured.
	StudyObjects domain.Objects

	// HistoryLoads reads, as a principal, how many of a kind's observations
	// from each source came in a declared history load and over what event
	// time span (ENG-3359; ADR-0192 D2, D4: a dataset admits them whatever the
	// source's coverage). The study layer's catalogue and answerability check
	// read it so what an agent reads matches what a dataset will admit. nil
	// when no Postgres is configured.
	HistoryLoads domain.ObjectHistoryLoads

	// EvidenceStore READS preserved evidence rows.
	//
	// The write half and the content fetch were both exposed; the row itself was
	// not, so a plugin holding an EvidenceID had no way to reach its content
	// hash — which is what turns an id into bytes. The outbox consumer does
	// exactly this walk internally; a lane that projects outside the outbox needs
	// the same one. nil when evidence capture is disabled.
	EvidenceStore domain.EvidenceStore

	// EvidenceIngest preserves one delivery as evidence under the ADR-0105
	// ordering contract (bytes → verify → atomic evidence+outbox). nil when
	// evidence capture is disabled — a plugin lane that needs the archive must
	// say so rather than silently detecting over content nobody preserved.
	EvidenceIngest func(ctx context.Context, raw domain.RawEvidence) (domain.EvidenceID, bool, error)

	// EvidenceIngestBatch is the batch form of EvidenceIngest (ADR-0162 D1,
	// ADR-0173 D2, ENG-2414): fn's b.Ingest runs EvidenceIngest's exact steps
	// with every evidence row and outbox item written in ONE transaction, and
	// b.Exec / b.Query run the plugin's own statements (its sidecars, its work
	// queue) in that same transaction, so a page of deliveries and the work it
	// creates commit together. fn's error rolls the batch back. nil when
	// evidence capture is disabled or the evidence store cannot batch — the
	// plugin then preserves one delivery at a time through EvidenceIngest.
	EvidenceIngestBatch func(ctx context.Context, fn func(ctx context.Context, b domain.EvidenceBatch) error) error

	// QueryKnowledge executes one closed knowledge query (ADR-0111) AS the given
	// principal (ADR-0118 D1). The seam takes a principal, never a predicate — a
	// seam accepting a *TagPredicate would let a plugin choose its own access
	// scope, which is a bypass with extra steps (the Documents precedent). Scope
	// resolves inside the kernel via the effective Authorizer: the OSS default
	// (AllowAllAuthorizer) reads unrestricted, a policy authorizer fails closed
	// (domain.ErrQueryDenied when the principal holds no read predicate).
	// "Cannot express safely" stays the only in-AST failure mode. This replaced
	// the raw QueryPlane seam, which was the substrate's one unguarded read
	// path. nil when no Postgres is configured.
	QueryKnowledge func(ctx context.Context, principal domain.PrincipalRef, q domain.KnowledgeQuery) (domain.QueryResult, error)

	// KnowledgeCatalog returns the substrate's names-and-counts surface
	// (domain.SubstrateCatalog: entities, predicates, event types, item kinds,
	// actors, overview counts) BOUND to the given principal's read predicate —
	// QueryKnowledge's discipline for the reads the closed AST has no shape for.
	// Every name and count is over rows that principal may read, owner fence
	// included, so "hidden" and "never existed" read the same (ADR-0128 D12).
	// A plugin needing substrate names uses this, never raw SQL over the
	// substrate tables (T-20261107-ask-knowledge-catalog-reads-entity-ids-and).
	// Denied principal ⇒ domain.ErrQueryDenied. nil when no Postgres is configured.
	KnowledgeCatalog func(ctx context.Context, principal domain.PrincipalRef) (domain.SubstrateCatalog, error)

	// MayReadClassified is the row fence for records a plugin keeps in its OWN
	// tables and classifies with tags (first: ADR-0163 D9 rule records, ENG-2350).
	// It takes a PRINCIPAL and the record's classification, never a predicate:
	// the kernel resolves the principal's read predicate from the effective
	// Authorizer and applies the one in-memory row test (internal/authz/rowfence),
	// so a plugin neither chooses its scope nor re-implements predicate
	// application (AGENTS.md §2.5). No read predicate ⇒ false (fail closed).
	// Always set by the composition root; a plugin finding it nil must refuse
	// its classified reads rather than return rows unfenced.
	MayReadClassified func(ctx context.Context, principal domain.PrincipalRef, classification []string) bool

	// IdentifierDetector is the ONE personal-identifier detector
	// (internal/identifiers), the same one the chat disclosure guard and the
	// outbound identifier guard run. A plugin that must refuse text carrying
	// personal identifiers uses it rather than a second set of patterns (first:
	// the package promotion check, ADR-0172 D7, ENG-2565). Always set by the
	// composition root.
	IdentifierDetector domain.IdentifierDetector

	// OutboundIdentifierGuard is the kernel's configured outbound identifier
	// guard (execution.tools.outbound_identifier_guard; ENG-917), the one the
	// tool executor runs over every call that can send outside. A plugin that
	// sends company text out on its own path (a study's data request, ADR-0167
	// D12) scans it with this guard, so the operator's kinds and its on/off
	// apply there too (ENG-2757). nil when the operator turned the guard off:
	// the plugin then scans nothing, as the executor does.
	OutboundIdentifierGuard *domain.OutboundIdentifierGuard

	// StageEvidenceContent makes one delivery's ORIGINAL bytes durable in the
	// content-addressed store before anything else touches them (ADR-0112 §6).
	// The raw-delivery lane sends the returned CID — never the body — through
	// the signal journal (ADR-0104's payload-as-reference rule), and the
	// ingest_raw action re-presents the bytes to EvidenceIngest, whose own Put
	// is idempotent under the same CID. nil when evidence capture is disabled —
	// a transport that needs the archive must refuse deliveries rather than
	// acknowledge what nothing preserved.
	StageEvidenceContent func(ctx context.Context, data []byte) (domain.CID, error)

	// StageEvidenceContentBatch is StageEvidenceContent for a page of bodies:
	// all of them durable before the call returns, in one content-store commit
	// when the store can batch (ENG-2480). cids[i] is what StageEvidenceContent
	// would return for bodies[i]; on error nothing of the page may be journaled.
	// For lanes that journal a page of deliveries at once (history fills); a
	// single delivery (a webhook) keeps StageEvidenceContent. Set whenever
	// StageEvidenceContent is.
	StageEvidenceContentBatch func(ctx context.Context, bodies [][]byte) ([]domain.CID, error)

	// FetchEvidenceContent resolves a staged CID back to the original bytes —
	// the read half of the raw-delivery lane. nil when evidence capture is
	// disabled.
	FetchEvidenceContent func(ctx context.Context, cid domain.CID) ([]byte, error)

	// ResolveNamedSecret reads ONE named credential (e.g. "ingress:<name>:secret",
	// the llm generator-key naming pattern) from the ADR-0101 store. ok=false
	// when no store is configured or the name is unset. The value must never
	// appear in specs, logs, previews, or errors — the caller holds it exactly
	// long enough to use it. Deliberately name-at-a-time with no list operation:
	// a plugin can use a credential it knows the name of, never enumerate the
	// deployment's secrets.
	ResolveNamedSecret func(name string) (value string, ok bool)

	// VerifyMachineToken checks a worker machine's ADR-0126 credential and
	// returns the owner principal bound to it at issuance (ADR-0127 CL-5). It
	// exists so a plugin can AUTHENTICATE with a machine token without ever
	// READING one: premium's machine_token_v1 ingress verifier calls it, and the
	// stored token never crosses this seam. ok=false when the store is off, the
	// token was never issued or has been revoked, it does not match, or the
	// client has no owner binding (not a worker).
	VerifyMachineToken func(machine, token string) (owner domain.PrincipalRef, ok bool)

	// GeneratorForModel returns a Generator that PREFERS the named generator
	// id per call, falling down the failover ladder when it is unhealthy or
	// unknown (ADR-0112 §15). Resolution happens on every Generate, so an
	// operator's model change needs no restart. nil when no LLM provider is
	// configured; an empty id behaves as the deployment default.
	GeneratorForModel func(modelID string) domain.Generator

	// Serving is closed once the kernel's gRPC server serves (ENG-2135): the
	// listener is bound early but Serve runs only after every service is
	// registered, and a daemon spawned before that dials into the backlog and
	// churns. A plugin that spawns a daemon at boot waits through
	// AwaitSpawnReady, which composes this with any other spawn precondition,
	// rather than on the channel itself. nil in tests (no gate).
	Serving <-chan struct{}

	// PythonEnv is the sandbox Python env's readiness (ENG-2137): on a fresh
	// install the env builds in the background for minutes after the kernel
	// serves, and a Python daemon spawned meanwhile is refused with
	// pyenv.ErrBuilding. AwaitSpawnReady waits on it after Serving, so a plugin
	// keeps calling the one gate. Zero value (tests, no managed env): no wait.
	PythonEnv PythonSpawnReadiness

	// StoreNamedSecret / ClearNamedSecret / NamedSecretStatus are the WRITE
	// half of the named-credential seam (ADR-0112 §13): encrypted set, clear,
	// and presence + last-four — never a read-back RPC anywhere above them.
	// The same name-at-a-time discipline: no enumeration. nil-safe like the
	// read half (errors when the store is off).
	StoreNamedSecret  func(name, value string) error
	ClearNamedSecret  func(name string) error
	NamedSecretStatus func(name string) (configured bool, lastFour string)

	// ResolveCredential asks the installed outbound-credential provider
	// (ADR-0141; premium accounts) for a consumer's credential — e.g. an
	// ingress poller's account (Purpose domain.CredentialPurposeIngress,
	// ServerID = the ingress id, Slot = the binding name, AccountID = the
	// spec's `account`, PrincipalID = the ingress owner for personal ingest).
	// Late-bound: answers ErrCredentialNotConnected until the provider is
	// built, and always in OSS. The provider decides ownership; the caller
	// never chooses whose account it gets beyond what its own definition names.
	ResolveCredential func(ctx context.Context, req domain.CredentialRequest) (domain.Credential, error)
	// OrgCredentials returns the provider's org-credential writer, or nil
	// (OSS, or before the provider is built): the one place a consumer's org
	// credential is written (ADR-0141 phase 2/3).
	OrgCredentials func() domain.OrgCredentialWriter

	// OperatorCaller, RunOperatorMutation and RecordAudit let a premium operator
	// plane behave like an OperatorConsole command (ADR-0142 stage 2; the same
	// seams app.CredentialServices hands the accounts provider): the
	// authenticated caller (principal id, whether it holds Operator), the
	// mutation contract (command_id + reason, deduped, audited with the caller
	// BEFORE apply runs) and an audit write for changes made outside an RPC (a
	// SCIM push, a directory reconcile). RunOperatorMutation answers an error
	// until the operator plane exists; RecordAudit queues (bounded) until then.
	OperatorCaller      func(ctx context.Context) (principal string, isOperator bool, ok bool)
	RunOperatorMutation func(ctx context.Context, commandID, reason, action, targetType, targetID string, apply func() error) (deduped bool, err error)
	RecordAudit         func(ctx context.Context, e domain.AuditEntry) error

	// Calendar is the kernel's one calendar (domain.Calendar): today in the
	// organisation's timezone, and that timezone when the operator declared
	// one (DeclaredZone). A study's anchor grid takes the declared zone
	// (ENG-3254). Nil in a kernel built without it: no zone is declared.
	Calendar *domain.Calendar
}

// SessionScopeReader returns the caller term persisted on a session record. It is
// re-derived SERVER-SIDE and never read from a handoff payload — a caller that
// could name its own scope would not be a boundary at all (INV-5).
type SessionScopeReader interface {
	CallerScope(ctx context.Context, sessionID domain.SessionID) domain.TagSet
}

// ReactiveServices is the former name of KernelServices, kept as an alias so the rename is
// not a breaking change for downstream code mid-migration.
//
// Deprecated: use KernelServices. The bundle is handed to every plugin, not only reactive.
type ReactiveServices = KernelServices

// ReactiveJournal is the durable-execution surface for the reactive lane
// (REACT-01 / ADR-0061). Implemented by the OSS bbolt-backed decorator and injected
// into the premium ReactiveEngine, which stays free of kernel internals. The engine
// treats a nil ReactiveJournal as "durability off" (pure in-memory fan-out).
type ReactiveJournal interface {
	// AppendSignal durably records a signal BEFORE condition evaluation and returns
	// its monotonic sequence number. ttl bounds how long the record is replay-eligible.
	AppendSignal(sig domain.Signal, ttl time.Duration) (seq uint64, err error)
	// ReplayStreams returns the journaled signals with seq strictly greater than
	// afterSeq on every stream match accepts (nil ⇒ every stream), in seq order.
	// The journal is stored per stream (ADR-0061 A2.1), so a stream match rejects
	// is never read. match must not call back into the journal.
	ReplayStreams(match func(stream string) bool, afterSeq uint64) ([]domain.JournaledSignal, error)
	// GetCursor returns the last-acked journal seq for a watch (0 if none).
	GetCursor(watchID string) (uint64, error)
	// SetCursor advances a watch's ack cursor.
	SetCursor(watchID string, seq uint64) error
	// DeleteCursor removes a watch's cursor; called when the watch is removed
	// (A2.9). Deleting an absent cursor is not an error.
	DeleteCursor(watchID string) error
	// MarkExecutedOnce is the exactly-once primitive: it returns true only the first
	// time key is seen (atomic check-and-set), false on every replay/retry thereafter.
	MarkExecutedOnce(key string) (firstTime bool, err error)
	// RecordDeadLetter persists an undeliverable action or an expired signal.
	RecordDeadLetter(dl domain.ReactiveDeadLetter) error
	// ListDeadLetters returns dead-letter entries newest-first (limit <= 0 ⇒ all).
	ListDeadLetters(ctx context.Context, limit int) ([]domain.ReactiveDeadLetter, error)
	// Prune drops up to limit journal records that are TTL-expired (as of now)
	// and at or below their stream's floor. floor reports, per stream, the lowest
	// cursor among the watches consuming it and whether any watch does; a stream
	// with no consumer is governed by TTL alone (ADR-0061 A2.2, replacing A1.2's
	// global floor, which let an idle watch pin every other stream). Returns the
	// count removed and whether more remained at the cap (limit <= 0 ⇒ unbounded).
	// floor runs inside the store's write transaction and must not call back into
	// the journal.
	//
	// Bounded since GOV-02: an unbounded first prune over a journal that has grown
	// for months holds the store's write lock for the whole pass, which is itself
	// the outage the GC exists to prevent.
	Prune(floor func(stream string) (seq uint64, hasConsumer bool), now time.Time, limit int) (removed int, more bool, err error)
	// PruneIdempotency drops up to limit exactly-once markers whose execution is
	// older than olderThan (A2.6). The caller's cutoff must be older than both the
	// dedup window and the journal TTL, past which no duplicate can arrive.
	PruneIdempotency(olderThan time.Time, limit int) (removed int, more bool, err error)
	// PruneDeadLetters drops up to limit dead letters that failed before
	// `before` (limit <= 0 ⇒ unbounded), reporting whether more remained at the
	// cap: the dead-letter retention (ENG-472; a dead letter embeds the full
	// signal, personal content included).
	PruneDeadLetters(before time.Time, limit int) (removed int, more bool, err error)
	// RetainedWindow reports the oldest and newest seq the journal still holds on
	// the streams match accepts (nil ⇒ all) and how many records remain. Pruning
	// shortens what a backtest can replay, so the window must be reportable rather
	// than assumed, and it describes the streams the backtested watch reads.
	RetainedWindow(match func(stream string) bool) (oldestSeq, newestSeq uint64, count int, err error)
}

// ReactiveAgentDispatcher is the agent-manager surface reactive needs:
// direct dispatch (DirectDispatcher) + daemon lifecycle (DaemonLifecycle).
type ReactiveAgentDispatcher interface {
	CallAgent(ctx context.Context, agentID string, h *domain.Handoff) (*domain.Handoff, error)
	SpawnDaemon(ctx context.Context, agentID, streamID string, params map[string]any) (instanceID string, err error)
	StopDaemon(streamID string) error
	// CallDaemon routes a handoff to the specific per-stream daemon instance spawned for
	// streamID (ADR-0080), not any instance of the agent. Used by the chat manager to deliver
	// a turn to that conversation's own supervised session daemon.
	CallDaemon(ctx context.Context, streamID string, h *domain.Handoff) (*domain.Handoff, error)
	// DaemonRunning reports whether a daemon is spawned for streamID.
	//
	// The console needs it to tell "armed" from "armed, and its entry organ is
	// switched off" — which look identical from the pipeline store, because the
	// graph is armed either way.
	DaemonRunning(streamID string) bool
}

// ReactiveDocumentReader resolves a document REFERENCE to its content, for a
// plugin (ADR-0104 D6.2).
//
// A watch action's signal carries references only — the ingress contract forbids
// bodies in the journal — so an action that needs the content must resolve the
// reference. This is how it asks.
//
// # It takes a PRINCIPAL, never a predicate
//
// The plugin says who it is; the KERNEL decides what that principal may see, by
// running the same `Authorizer.ReadFilter` chokepoint every other read goes
// through. A seam that accepted a `*TagPredicate` would let a plugin choose its
// own access scope, which is not an extension point but a bypass.
//
// This is also why the plugin does not simply hold the document store. It writes
// to memory through KernelServices rather than touching a store, and reading is
// symmetric: capabilities, not handles. A plugin holding a store would enforce
// scope in a second place, and a second copy of the access model is a second thing
// to drift.
type ReactiveDocumentReader interface {
	// GetDocument returns the document, or domain.ErrDocumentNotFound when it does
	// not exist OR this principal cannot see it — deliberately the same answer, so
	// a denial does not confirm existence.
	GetDocument(ctx context.Context, principal domain.PrincipalRef, id string) (domain.Document, error)
}

// ReactiveMemoryIngestor is the FULL-FIDELITY memory write for a plugin
// (ADR-0104 D3).
//
// # Why the thin seam was not enough (and is now gone)
//
// The predecessor seam was `ReactiveMemoryWriter.ProcessAndStoreAsync(ctx, text,
// sourceAgent)` — text and one string. It carried no tags, so a plugin writing through
// it silently stripped the source's classification, and a commitment distilled from
// restricted material would land unrestricted (ADR-0095 D9 / D4 of this ADR). For the
// reactive `ingest` ACTION that was a known thinness; for a lane that writes customer
// conversation it was a classification hole. Every caller having moved here, that seam
// and the LLM-importance write path behind it have been REMOVED — this is now the only
// plugin-facing memory write.
//
// # Why a plugin needs this at all
//
// D3: an ingress reports ONCE and the kernel routes. Before it, the drift lane and
// the memory lane were parallel universes — `IngestMessages` detected and dropped
// the text, while the memory lane was a SEPARATE call the caller had to remember to
// make. A connector calling only the drift RPC produced alerts over an empty
// memory: nothing retrievable, no chunks, no structure, no extracted entities.
//
// It returns the entity id the kernel assigned, which is what makes a
// references-only signal resolvable afterwards.
type ReactiveMemoryIngestor interface {
	// Ingest runs one document through the STANDARD ingestion pipeline — the same
	// path the agent-plane IngestMemory RPC uses — and returns the source-document
	// entity id.
	Ingest(ctx context.Context, doc domain.ExternalDocument) (entityID string, err error)
}

// ReactivePlanner generates an execution plan for start_plan actions.
type ReactivePlanner interface {
	GetExecutionPlan(ctx context.Context, input string) (*domain.ExecutionPlan, error)
}

// ReactiveWatchStore is the WatchConfig persistence surface (satisfied by the BBolt
// AgentRepoDecorator).
// ReactivePipelineStore persists authored reactive pipelines.
//
// The spec is opaque bytes: the pipeline schema is premium's, and a copy of it
// in OSS would be a second definition to keep in step. Core supplies durability.
//
// There is no SetActive: a pipeline's lifecycle state lives inside its spec, so
// a separate flag would be a second place that could disagree with the graph
// about whether it is live.
type ReactivePipelineStore interface {
	WritePipeline(id string, spec []byte) error
	ReadAllPipelines() (map[string][]byte, error)
	DeletePipeline(id string) error
}

type ReactiveWatchStore interface {
	WriteWatchConfig(cfg domain.WatchConfig) error
	ReadWatchConfig(id string) (domain.WatchConfig, error)
	ReadAllWatchConfigs() ([]domain.WatchConfig, error)
	DeleteWatchConfig(id string) error
	SetWatchConfigActive(id string, active bool) error
}

// DefaultOptions returns the OSS defaults: identity trace wrapper, no agent-call
// logging, no reactive engine (the Watcher is used). Premium overrides these.
func DefaultOptions() Options {
	return Options{
		TraceWrapper: func(g domain.Generator, _ string) domain.Generator { return g },
	}
}

// NewAuthenticatorFunc builds the kernel Authenticator from the principal registry
// and the OSS default one (ADR-0142 D1). Returning an error fails the boot: an
// identity backend that cannot be built must not silently fall back to another.
type NewAuthenticatorFunc func(reg domain.PrincipalRegistry, oss domain.Authenticator) (domain.Authenticator, error)

// RuleBudgets are the operations brain's rule budgets (ADR-0163 D7), from the
// kernel's execution.rules block with its defaults applied.
type RuleBudgets struct {
	MaxEstimatedCost        uint64
	MaxCost                 uint64
	InterruptCheckFrequency uint
	EvaluationTimeout       time.Duration
	MaxInputs               int
	MaxWindowPoints         int
	MaxFanOut               int
	MaxTextLength           int
	MaxEvaluationsPerMinute int
}
