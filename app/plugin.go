package app

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/migrate"
	subnetwork "github.com/cambrian-sh/core/internal/substrate/network"
	"github.com/cambrian-sh/core/internal/substrate/operator"
)

// OperatorMethodRole classifies one premium operator-plane method for the
// operator role gate (owner decision 2026-11-14,
// T-20261113-core-operator-authz-hardcodes-premium-plane). Core keeps the
// enforcement point; the plugin that serves a method declares its class through
// Registry.DeclareOperatorMethodRoles. An undeclared method follows the
// fail-closed naming rule (Query*/List*/Get*/Describe* = read; else command;
// Members reach nothing).
type OperatorMethodRole = operator.MethodRole

const (
	// OperatorMethodSelfService: open to every authenticated role, Member included;
	// the handler acts only on the caller's own data (connect MY account).
	OperatorMethodSelfService = operator.MethodSelfService
	// OperatorMethodMemberRead: a read a Member may make (MY accounts list).
	OperatorMethodMemberRead = operator.MethodMemberRead
	// OperatorMethodOperatorOnly: a read Viewers and Members may not make (other
	// people's accounts, SCIM connections, a full ontology draft).
	OperatorMethodOperatorOnly = operator.MethodOperatorOnly
)

// Plugin is a compile-time kernel extension unit (ADR-0074). A downstream module
// implements Plugin and, in Register, declares its contributions to the kernel's
// extension points through the Registry. A thin distribution binary composes the set of
// plugins it wants and passes them via Options.Plugins, then calls Run.
//
// This is deliberately NOT dynamic loading: Go's `plugin` package requires CGO, does not
// work on Windows, and version-locks host and plugin to identical toolchains + deps.
// Plugins are compiled into a distribution binary instead — type-safe, cross-platform,
// no CGO, and (unlike an out-of-process gRPC plugin) they keep in-process access to the
// kernel capability bundles they extend (e.g. KernelServices). ADR-0057 established the
// interface seam; ADR-0074 generalizes it from a fixed set of Option hooks into an
// open registry so N independent plugins can contribute without the OSS core naming them.
type Plugin interface {
	// Manifest is the plugin's self-description (ADR-0082 D1). Manifest().ID is the
	// canonical identity used for logging, error attribution, dependency resolution, and
	// (once licensing lands) entitlement. It replaces the former Name() method so a
	// plugin has exactly one source of identity.
	Manifest() PluginManifest
	// Register declares the plugin's contributions on the Registry. Called once during
	// boot, before the kernel consumes any extension point.
	Register(*Registry) error
}

// PluginManifest is a plugin's self-description (ADR-0082 D1). It is deliberately DATA
// rather than Go type identity: the same description serves an in-process plugin today and
// an out-of-process one later, so the manifest/entitlement layer survives that transition
// instead of being rewritten by it.
type PluginManifest struct {
	// ID is the stable plugin key ("reactive"). It is the entitlement key and the
	// dependency-graph node name — never change it for a shipped plugin.
	ID string
	// DisplayName is the human label for operator surfaces ("Reactive Engine").
	DisplayName string
	// Version is the plugin's OWN version line — unrelated to the operator contract
	// version, which describes the kernel's proto surface.
	Version string
	// Requires lists plugin IDs this plugin is built on (ADR-0082 D10). The composition
	// root registers dependencies first and reports unmet ones rather than failing the
	// boot: with subscriptions an unmet dependency is a billing combination, and a paying
	// customer must never get a kernel that refuses to start.
	Requires []string
	// Capabilities are the operator capability strings this plugin advertises. The kernel
	// folds them into the handshake WITHOUT knowing what any of them mean (ADR-0082 D2) —
	// this is what keeps premium vocabulary out of the OSS core.
	Capabilities []string
	// Panels describes the operator surfaces this plugin contributes. Carried so a UI can
	// enumerate them; today panels are capability-gated with UI-side components, so this is
	// descriptive metadata that makes descriptor-driven rendering an additive future step.
	Panels []PanelSpec
}

// PanelSpec describes one operator surface a plugin contributes (ADR-0082 D1/D9).
type PanelSpec struct {
	// ID is the stable panel key the UI keys its component off ("watches").
	ID string
	// Title is the human label ("Watches").
	Title string
	// Capability is the capability string that must be live for this panel to render.
	Capability string
}

// Builder is the OPTIONAL second plugin phase (ADR-0082 D12): construct runtime objects
// from the kernel capability bundle. The composition root type-asserts for it, so a plugin
// with nothing to construct implements only Register.
//
// The three phases are Register (declare — no kernel exists) → Build (construct — stacks
// built, nothing running) → Lifecycle Start/Stop (run). Build exists to kill the
// pointer-capture pattern, where a plugin built its engine inside a hook and stashed it for
// a later hook to find, relying on undocumented ordering between the two.
type Builder interface {
	Build(KernelServices) error
}

// CapabilityReporter reports the capabilities a plugin can only determine AFTER
// Build — the ones that depend on what the deployment actually gave it.
//
// Manifest capabilities are declared at Register, before any kernel exists, so
// they describe what a build CAN contribute. That is the right answer for most
// surfaces and stays the norm. It is the wrong answer for a capability whose
// truth depends on infrastructure: the record lane advertised itself on a
// deployment with no Postgres, so a console enabled a surface that answered
// Unimplemented, and "no record lane here" was indistinguishable from "this
// kernel is broken".
//
// Reported post-Build and merged into the same deduped set, so a plugin can
// advertise a capability it has actually got. Optional: a plugin that implements
// nothing here keeps manifest-only behaviour. ADR-0082 D2, amended by REC-02.
type CapabilityReporter interface {
	// LiveCapabilities returns capability strings for surfaces this plugin can
	// genuinely serve right now. Called once, after Build.
	LiveCapabilities() []string
}

// Lifecycle is a background component a plugin needs started at boot and drained on
// shutdown (e.g. the reactive engine's worker pools + REACT-06 scheduler). Start is
// non-blocking (it launches goroutines and returns); Stop drains them.
type Lifecycle struct {
	Name  string
	Start func(context.Context)
	Stop  func()
}

// DiscoveredAgent is one agent an AgentSource contributes: its definition plus an
// OPTIONAL manifest (ADR-0075). Carrying the manifest lets a source persist the extras
// (PythonDeps/MemoryLimitMB/schemas) a plain definition drops — so a source can fully
// replace the built-in filesystem scan, not just approximate it. A nil Manifest degrades
// to a record-only registration (the model-agent path).
type DiscoveredAgent struct {
	Definition domain.AgentDefinition
	Manifest   *domain.AgentManifest
}

// AgentSource discovers agents to register at boot (ADR-0075). It is the unifying seam
// over the ways agents enter the registry — the built-in filesystem scan is itself a
// FilesystemAgentSource, model-config is another, and a plugin contributes more via
// Registry.AddAgentSource / AddAgent (regular, Tier-2 add-many) or AddSystemAgent
// (privileged, an explicit + logged grant). The composition root discovers each source
// and registers its agents (with manifests) uniformly.
type AgentSource interface {
	// Name identifies the source (logging / attribution).
	Name() string
	// DiscoverAgents returns the agents this source contributes.
	DiscoverAgents(context.Context) ([]DiscoveredAgent, error)
}

// MCPServerSpec is the plugin-facing, boundary-safe description of an external MCP tool
// server (ADR-0075 / ADR-0043). It deliberately mirrors only the fields a plugin needs
// so plugins never import a core-internal `mcp.ServerConfig` — the composition root maps
// it. A plugin contributes one via Registry.AddMCPServer (Tier-2 add-many); its tools are
// connected + registered as `mcp:<id>/<tool>` alongside the config-declared servers.
type MCPServerSpec struct {
	ID           string
	Transport    string // "stdio" | "streamable-http"
	Endpoint     string // command (stdio) or URL (http)
	Args         []string
	AuthType     string
	AuthHeader   string
	AuthTokenEnv string
	Tools        []MCPToolSpec
	// AllowPrivateNetwork opts an http server on loopback / private space into
	// the guarded egress dialer (ADR-0153). Default false: refused.
	AllowPrivateNetwork bool
}

// MCPToolSpec is a per-tool policy carried on an MCPServerSpec.
type MCPToolSpec struct {
	Name           string
	Dangerous      bool
	DataWriteKinds []string
}

// staticAgentSource wraps a fixed set of definitions (Registry.AddAgent/AddSystemAgent).
type staticAgentSource struct {
	name string
	defs []domain.AgentDefinition
}

func (s staticAgentSource) Name() string { return s.name }
func (s staticAgentSource) DiscoverAgents(context.Context) ([]DiscoveredAgent, error) {
	out := make([]DiscoveredAgent, len(s.defs))
	for i, d := range s.defs {
		out[i] = DiscoveredAgent{Definition: d}
	}
	return out, nil
}

// Registry collects plugin contributions to the kernel's extension points. A plugin
// mutates it in Register; the composition root folds the result into the effective
// Options + lifecycle set. Not safe for concurrent use — Register is called serially.
type Registry struct {
	traceWrappers    []func(domain.Generator, string) domain.Generator
	agentCallLogger  subnetwork.AgentCallLogger
	signalReceiver   func(KernelServices) (domain.SignalReceiver, domain.WatchConfigHandler)
	signalOwner      string
	credentialSource NewCredentialSourceFunc
	credentialOwner  string
	grpcServices     []func(*grpc.Server)
	lifecycles       []Lifecycle
	selectorOwner    string
	agentSources     []AgentSource
	mcpServers       []MCPServerSpec
	capabilities     []string
	authorizer       domain.Authorizer
	policyAdmin      domain.PolicyAdmin
	authzOwner       string
	ingressResolver  domain.IngressResolver
	identityResolver domain.IdentityResolver
	identityOwner    string
	ruleEvaluator    domain.RuleEvaluator
	ruleOwner        string
	modelValues      domain.ObjectModelValueSource
	modelValuesOwner string
	authenticator    NewAuthenticatorFunc
	authnOwner       string
	roleHolders      ApprovalRoleHoldersSource // ADR-0142 D18: SetApprovalRoleHolders
	roleHoldersOwner string
	people           ApprovalPeopleSource // ADR-0142 D18: SetApprovalPeople
	peopleOwner      string
	roleMappingOwner string // ADR-0142 D15: DeclareRoleMappingOwner
	ingressOwner     string
	decisionObs      []domain.DecisionObserver
	activityObs      []domain.AgentActivityObserver
	loginObs         []domain.LoginObserver
	refusalObs       []domain.OperatorRefusalObserver
	linkObs          []domain.LinkObserver
	citeObs          []domain.LedgerCitationObserver
	hooks            []domain.Hook
	hookObs          []domain.HookObserver
	answerChecks     []domain.FinalAnswerCheck
	toolRecorders    []domain.ToolCallRecorder
	draftChecks      []domain.OntologyDraftCheck
	intakes          []domain.RequestIntake
	transformers     []domain.EvidenceTransformer
	erasureParts     []domain.ErasureParticipant
	repairParts      []domain.InputsRepairedParticipant
	erasureObs       []domain.ErasureObserver
	erasureTails     []domain.ErasureTailStep
	kinds            []domain.KindSpec
	authorities      []domain.ResolutionAuthority
	relations        []domain.RelationSpec
	agentGRPC        map[string]func(*grpc.Server)
	substrateConsult domain.SubstrateConsultant
	consultOwner     string
	publishedTools   domain.PublishedToolSurface
	publishedOwner   map[string]string
	migrations       []migrate.Lane
	laneDigests      map[string]string
	methodRoles      map[string]OperatorMethodRole // full method -> declared class
	modulePaths      []string                      // AddSandboxModulePath, in order
	profileDirs      []string                      // AddAgentProfileDir, in order (ADR-0075 A1)
	skillDirs        []string                      // AddSkillDir, in order (ADR-0075 A1)
	approvalClasses  []domain.ApprovalClassRule    // plugin-declared approval routing rows
}

// DeclareApprovalClass declares who answers the approvals a plugin raises under
// its own action class (e.g. premium's domain-knowledge reviews), so core's
// shipped approval policy never names a premium class (AGENTS.md §5.1). The row
// is layered over core's shipped rows and under the operator's approvals config,
// which can still replace it.
//
// Tier-2 add-many. Refused: an empty or "*" class, a row with no or malformed
// approvers, and the same class declared twice with different rows (two answers
// to one routing question; an identical repeat is a no-op, like AddMigrations).
// Redeclaring a class core ships is refused when the hub is built.
func (r *Registry) DeclareApprovalClass(row domain.ApprovalClassRule) error {
	row.Class = strings.TrimSpace(row.Class)
	if _, err := (domain.ApprovalPolicyConfig{}).WithDeclared([]domain.ApprovalClassRule{row}); err != nil {
		return err
	}
	for _, prev := range r.approvalClasses {
		if prev.Class != row.Class {
			continue
		}
		if sameApprovalClassRule(prev, row) {
			return nil
		}
		return fmt.Errorf("approvals: class %q declared twice with different routing (%v vs %v)", row.Class, prev.Approvers, row.Approvers)
	}
	row.Approvers = append([]string(nil), row.Approvers...)
	r.approvalClasses = append(r.approvalClasses, row)
	return nil
}

func sameApprovalClassRule(a, b domain.ApprovalClassRule) bool {
	if a.Class != b.Class || a.AllowStanding != b.AllowStanding || a.WaitOffline != b.WaitOffline || len(a.Approvers) != len(b.Approvers) {
		return false
	}
	for i := range a.Approvers {
		if strings.TrimSpace(a.Approvers[i]) != strings.TrimSpace(b.Approvers[i]) {
			return false
		}
	}
	return true
}

// DeclareOperatorMethodRoles declares the role class of methods of one premium
// operator-plane service the plugin serves (service is the fully-qualified gRPC
// name, e.g. "cambrian.premium.accounts.AccountsAdmin"; roles maps a bare method
// name to its class). Only methods with a NON-default class need declaring: the
// naming rule already makes Query*/List*/Get*/Describe* reads and everything else
// Operator commands.
//
// Tier-2 add-many. Refused: a service outside cambrian.premium.* (OperatorConsole's
// roles are core's), an unknown class, and the same method declared twice with
// different classes (two answers to one access question; an identical repeat is a
// no-op, like AddMigrations).
func (r *Registry) DeclareOperatorMethodRoles(service string, roles map[string]OperatorMethodRole) error {
	for method, role := range roles {
		full, err := operator.FullMethodName(service, method)
		if err != nil {
			return err
		}
		if !role.Valid() {
			return fmt.Errorf("operator method roles: %s: unknown class %q", full, role)
		}
		if r.methodRoles == nil {
			r.methodRoles = make(map[string]OperatorMethodRole)
		}
		if prev, dup := r.methodRoles[full]; dup && prev != role {
			return fmt.Errorf("operator method roles: %s declared both %q and %q", full, prev, role)
		}
		r.methodRoles[full] = role
	}
	return nil
}

// AddSandboxModulePath registers a read-only folder of Python packages that every
// sandboxed Python run (KernelServices.SandboxedPythonRun, ADR-0164 D4) can import:
// it joins execution.methods.module_paths, is shown read-only to each run and is
// appended to the run's sys.path after the managed environment's own packages
// (ENG-2586, owner decision 2026-11-21: premium registers its methods package
// folder here, so core never names premium). The containment is unchanged.
//
// Tier-2 add-many. Refused: a relative path. A repeat of the same path is a no-op.
// A folder that does not exist makes the sandboxed run refuse every request at
// boot, naming the folder, rather than run without the code a method needs.
func (r *Registry) AddSandboxModulePath(dir string) error {
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("sandbox module path %q must be absolute", dir)
	}
	dir = filepath.Clean(dir)
	for _, p := range r.modulePaths {
		if p == dir {
			return nil
		}
	}
	r.modulePaths = append(r.modulePaths, dir)
	return nil
}

// AddAgentProfileDir registers a folder of declarative agent profiles
// (<name>.yaml in the agents/profiles/README.md format) that a plugin ships
// beside the tools they use (ADR-0075 Amendment A, A1). The kernel discovers
// them after its own agents/profiles, with the same validator, and runs each on
// its own profile runtime, agents/worker_agent.py, launched with
// `--profile <absolute path>`. These profiles never confer system status.
//
// Tier-2 add-many. Refused: an empty or relative path, or a path that is not a
// folder. A repeat of the same path is a no-op.
func (r *Registry) AddAgentProfileDir(dir string) error {
	dir, err := pluginAssetDir("agent profile", dir)
	if err != nil {
		return err
	}
	r.profileDirs = appendUniquePath(r.profileDirs, dir)
	return nil
}

// AddSkillDir registers a folder of skills (<name>/SKILL.md, ADR-0139 C3) a
// plugin ships (ADR-0075 Amendment A, A1, A3). The kernel serves them after its
// own skills/ folder: the skill registry, the ADR-0046 skill index and the
// profile skill check read the same set, and every profile agent is told every
// folder of it (`--skills-dir`). A skill name already served is skipped with an
// ERROR at boot.
//
// Tier-2 add-many. Refused: an empty or relative path, or a path that is not a
// folder. A repeat of the same path is a no-op.
func (r *Registry) AddSkillDir(dir string) error {
	dir, err := pluginAssetDir("skill", dir)
	if err != nil {
		return err
	}
	r.skillDirs = appendUniquePath(r.skillDirs, dir)
	return nil
}

// pluginAssetDir checks a plugin-contributed folder: absolute, and an existing
// folder. The plugin decides whether a refusal stops it or is only logged.
func pluginAssetDir(kind, dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", fmt.Errorf("%s folder: empty path", kind)
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("%s folder %q must be absolute", kind, dir)
	}
	dir = filepath.Clean(dir)
	fi, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("%s folder %q: %w", kind, dir, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%s folder %q is not a folder", kind, dir)
	}
	return dir, nil
}

func appendUniquePath(paths []string, dir string) []string {
	for _, p := range paths {
		if p == dir {
			return paths
		}
	}
	return append(paths, dir)
}

// AddMigrations registers a plugin's schema migrations: NNNN_name.sql files at the
// root of fsys, applied by core's forward-only runner in their own ledger namespace
// (plugin_schema_migrations, keyed by namespace and version) after core's own
// migrations, by `migrate up|status` and at boot under the same
// database.migrations policy (T-20261113-premium-has-no-schema-migration-chain-41-create,
// owner decision 2026-11-14). Core never imports the plugin: a lane is a namespace
// and an fs.FS.
//
// The lane is validated here, so a malformed file fails the plugin's registration
// rather than a boot against a database. Several plugins of one product may share a
// namespace by registering the SAME files (premium's plugins all register lane
// "premium" from one embedded package): an identical repeat is a no-op, while a
// different file set under a taken namespace is an error — two lanes writing one
// ledger namespace would make its versions mean two things.
func (r *Registry) AddMigrations(namespace string, fsys fs.FS) error {
	lane := migrate.Lane{Namespace: namespace, FS: fsys}
	if err := migrate.ValidateLane(lane); err != nil {
		return err
	}
	digest, err := migrate.LaneDigest(lane)
	if err != nil {
		return err
	}
	if prev, ok := r.laneDigests[namespace]; ok {
		if prev == digest {
			return nil
		}
		return fmt.Errorf("migration lane %q is already registered with different files", namespace)
	}
	if r.laneDigests == nil {
		r.laneDigests = map[string]string{}
	}
	r.laneDigests[namespace] = digest
	r.migrations = append(r.migrations, lane)
	return nil
}

// SetAuthorizer installs the access-control decision point (ADR-0085). Tier-1
// replace-one: at most one plugin may own the decision; a second registration is
// an error, because two decision points would mean two answers to the same
// question and no way to say which held.
//
// The admin surface travels with it: whoever decides also administers. Passing a
// nil admin is allowed (a decision point with no authoring UI).
func (r *Registry) SetAuthorizer(owner string, a domain.Authorizer, admin domain.PolicyAdmin) error {
	if r.authorizer != nil {
		return fmt.Errorf("authorizer already registered by plugin %q; %q cannot also own it", r.authzOwner, owner)
	}
	r.authorizer = a
	r.policyAdmin = admin
	r.authzOwner = owner
	return nil
}

// SetIngressResolver installs the registry that says which principals are entry
// points into Cambrian (ADR-0090 D2). Tier-1 replace-one, for the same reason the
// authorizer is: two registries could disagree about what a daemon is permitted
// to be, and there would be no way to say which answer held.
//
// A resolver may be registered before it has its backing store — the composition
// root hands plugins their database only at Build. Register the value, populate
// it later; that is why this takes an interface rather than a constructor.
func (r *Registry) SetIngressResolver(owner string, res domain.IngressResolver) error {
	if r.ingressResolver != nil {
		return fmt.Errorf("ingress resolver already registered by plugin %q; %q cannot also own it", r.ingressOwner, owner)
	}
	r.ingressResolver = res
	r.ingressOwner = owner
	return nil
}

// SetIdentityResolver installs the registry that answers "who is this external
// sender?" on the inbound path (contract 0077). Tier-1 replace-one, for the same
// reason the ingress resolver is: two registries could disagree about who an
// external id maps to, and a binding decides REACH — there would be no way to
// say which answer held, and the safe-looking one is not necessarily the one
// that ran.
//
// Leaving it unset is valid and means the SURFACE IS THE IDENTITY: every sender
// who finds the entry point has identical reach, because nobody is
// distinguished. That is the pre-0077 behaviour and it is named rather than
// treated as a neutral default.
func (r *Registry) SetIdentityResolver(owner string, res domain.IdentityResolver) error {
	if r.identityResolver != nil {
		return fmt.Errorf("identity resolver already registered by plugin %q; %q cannot also own it", r.identityOwner, owner)
	}
	r.identityResolver = res
	r.identityOwner = owner
	return nil
}

// SetRuleEvaluator installs the evaluator that answers core references to rules
// (ADR-0163 D10). Tier-1 replace-one: two evaluators could disagree about
// whether a precondition holds, and there would be no way to say which answer
// held. Unset, the kernel keeps domain.FailClosedRuleEvaluator (a precondition
// without premium blocks). The evaluator may be registered before its backing
// store exists (Register runs before Build); it is called only at request time.
func (r *Registry) SetRuleEvaluator(owner string, ev domain.RuleEvaluator) error {
	if ev == nil {
		return fmt.Errorf("plugin %q: a nil rule evaluator cannot be registered", owner)
	}
	if r.ruleEvaluator != nil {
		return fmt.Errorf("rule evaluator already registered by plugin %q; %q cannot also own it", r.ruleOwner, owner)
	}
	r.ruleEvaluator = ev
	r.ruleOwner = owner
	return nil
}

// SetAuthenticator installs the factory that builds the kernel's Authenticator
// (ADR-0142 D1/D7: core ships local accounts + one OIDC issuer; premium's
// multi-issuer federation replaces it here). Tier-1 replace-one, the ADR-0141 D6
// SetCredentialSource pattern: two authenticators could disagree about who a
// token names, and there would be no way to say which answer held.
func (r *Registry) SetAuthenticator(owner string, f NewAuthenticatorFunc) error {
	if f == nil {
		return nil
	}
	if r.authenticator != nil {
		return fmt.Errorf("authenticator already registered by plugin %q; %q cannot also own it", r.authnOwner, owner)
	}
	r.authenticator, r.authnOwner = f, owner
	return nil
}

// AddCapability advertises an operator capability string beyond those declared statically
// in the manifest — for surfaces a plugin can only decide at registration time. Manifest
// capabilities are the norm; this is the escape hatch. Tier-2 add-many; deduped by the
// composition root. ADR-0082 D2.
func (r *Registry) AddCapability(caps ...string) {
	for _, c := range caps {
		if c != "" {
			r.capabilities = append(r.capabilities, c)
		}
	}
}

// AddTraceWrapper contributes a generator trace wrapper (composed over any others).
func (r *Registry) AddTraceWrapper(f func(domain.Generator, string) domain.Generator) {
	if f != nil {
		r.traceWrappers = append(r.traceWrappers, f)
	}
}

// SetAgentCallLogger sets the agent-call logger (last writer wins).
func (r *Registry) SetAgentCallLogger(l subnetwork.AgentCallLogger) { r.agentCallLogger = l }

// SetSignalReceiver installs the reactive signal-receiver factory. It is a singleton —
// exactly one plugin may own the reactive lane; a second registration is an error.
func (r *Registry) SetSignalReceiver(owner string, f func(KernelServices) (domain.SignalReceiver, domain.WatchConfigHandler)) error {
	if r.signalReceiver != nil {
		return fmt.Errorf("signal receiver already registered by plugin %q; %q cannot also own it", r.signalOwner, owner)
	}
	r.signalReceiver = f
	r.signalOwner = owner
	return nil
}

// AddGRPCService contributes an extra gRPC service registrar, mounted on the kernel
// server (behind the operator auth interceptors) before Serve. ADR-0073.
//
// Every service it registers must live in package `cambrian.premium.`; any other
// name is a startup error (checkOperatorPlaneServiceNames). An agent-plane
// service declares itself with AddAgentGRPCService instead.
func (r *Registry) AddGRPCService(f func(*grpc.Server)) {
	if f != nil {
		r.grpcServices = append(r.grpcServices, f)
	}
}

// premiumServicePackage is the proto package every operator-plane premium service
// lives in. It mirrors premiumMethodPrefix in internal/substrate/operator/authz.go
// ("/cambrian.premium."), which is what the operator auth interceptor actually
// authenticates; the two are the same fact stated at the mount and at the gate.
// Keep them equal.
const premiumServicePackage = "cambrian.premium."

// checkOperatorPlaneServiceNames refuses to mount, through AddGRPCService or
// Options.ExtraServices, a gRPC service whose fully-qualified name is outside
// premiumServicePackage.
//
// ADR-0073 promises that such a service "sits behind the same operator
// authentication". The interceptor that keeps that promise authenticates
// OperatorConsole plus `/cambrian.premium.` and lets every OTHER method through
// as agent plane — so a plugin that registered `acme.Thing` would be reachable
// with no credential at all, and nothing would say so. Fail closed at startup
// instead (T-20261031-extraservices-mounts-outside-package-cambrian).
//
// The names are discovered by running the same registrars against a scratch
// server and reading its service table: nothing is inferred by reflection on the
// plugin and no premium name is hardcoded in OSS (ADR-0118 D3 rule). A registrar
// is therefore invoked twice (scratch, then the kernel server); registrars are
// plain pb.RegisterXServer calls, for which that is idempotent. Agent-plane
// services never pass through here — AddAgentGRPCService declares them by name
// and they are mounted separately.
func checkOperatorPlaneServiceNames(registrars ...func(*grpc.Server)) error {
	// A scratch server that never listens: it only reads the registrars' service names. The
	// kernel's real server gets its TLS policy in app.go (CAMBR-TK308).
	// nosemgrep: go.grpc.security.grpc-server-insecure-connection.grpc-server-insecure-connection
	scratch := grpc.NewServer()
	defer scratch.Stop()
	for _, reg := range registrars {
		if reg != nil {
			reg(scratch)
		}
	}
	var outside []string
	for name := range scratch.GetServiceInfo() {
		if !strings.HasPrefix(name, premiumServicePackage) {
			outside = append(outside, name)
		}
	}
	if len(outside) == 0 {
		return nil
	}
	sort.Strings(outside)
	return fmt.Errorf("gRPC service(s) %v mounted on the operator plane outside package %q: "+
		"the operator auth interceptor would pass them through UNAUTHENTICATED; "+
		"name the service %s<Plugin>.<Service> or declare it an agent-plane service with AddAgentGRPCService",
		outside, strings.TrimSuffix(premiumServicePackage, "."), premiumServicePackage)
}

// AddAgentGRPCService contributes a premium gRPC service mounted on the AGENT
// plane (ADR-0118 D3). The fully-qualified service name is declared explicitly
// — the declaration IS what routes auth (operator-bearer exemption,
// SurfaceAgent, x-agent-id principal seeding); nothing is inferred by
// reflection, and no premium name is ever hardcoded in OSS. Registering the
// same name twice is an error: two mounts for one service would race in
// grpc.Server registration and the safe-looking one is not necessarily the one
// that ran.
func (r *Registry) AddAgentGRPCService(serviceName string, f func(*grpc.Server)) error {
	if serviceName == "" || f == nil {
		return fmt.Errorf("agent gRPC service needs a fully-qualified name and a registrar")
	}
	if r.agentGRPC == nil {
		r.agentGRPC = make(map[string]func(*grpc.Server))
	}
	if _, dup := r.agentGRPC[serviceName]; dup {
		return fmt.Errorf("agent gRPC service %q already registered", serviceName)
	}
	r.agentGRPC[serviceName] = f
	return nil
}

// PublishTool contributes a tool to the OUTBOUND Published Tool Surface
// (ADR-0126 D2). Distinct from AddMCPServer, which CONSUMES a foreign MCP
// server — the two directions never mix, and nothing published here enters an
// internal agent's tool menu.
//
// Tier-2 add-many, on the AddAgentGRPCService shape. A duplicate name is an
// error naming both claimants: two handlers for one tool name is two answers to
// one question with no way to say which held. The name is validated here rather
// than at the transport, so a tool no client can address fails the boot instead
// of being discovered as a 400 by whoever dialled the endpoint first.
//
// Entitlement needs nothing: the ADR-0082 D3 chokepoint runs before Register, so
// an unentitled plugin never publishes — its tools cannot be listed and cannot be
// called, by construction. Do not add a per-tool entitlement check (ADR-0082 D6).
func (r *Registry) PublishTool(owner string, t domain.PublishedTool, h domain.PublishedToolHandler) error {
	if !domain.ValidPublishedToolName(t.Name) {
		return fmt.Errorf("published tool name %q must match %s", t.Name, domain.PublishedToolNamePattern)
	}
	if h == nil {
		return fmt.Errorf("published tool %q needs a handler", t.Name)
	}
	for _, e := range t.Effects {
		if !domain.ValidToolEffect(e) {
			return fmt.Errorf("published tool %q declares effect %q outside the closed set %v", t.Name, e, domain.AllToolEffects)
		}
	}
	if prev, dup := r.publishedOwner[t.Name]; dup {
		return fmt.Errorf("published tool %q already published by plugin %q; %q cannot also publish it", t.Name, prev, owner)
	}
	if r.publishedOwner == nil {
		r.publishedOwner = make(map[string]string)
	}
	r.publishedOwner[t.Name] = owner
	r.publishedTools = append(r.publishedTools, domain.PublishedToolEntry{Owner: owner, Tool: t, Handler: h})
	return nil
}

// SetSubstrateConsultant installs the fact-lane substrate consultant (ADR-0118
// D5). Tier-1 replace-one: the retrieval path consults at most one substrate
// answer per query — two consultants would attach two competing "exact"
// citations to one answer, and there would be no way to say which held.
func (r *Registry) SetSubstrateConsultant(owner string, c domain.SubstrateConsultant) error {
	if r.substrateConsult != nil {
		return fmt.Errorf("substrate consultant already registered by plugin %q; %q cannot also own it", r.consultOwner, owner)
	}
	r.substrateConsult = c
	r.consultOwner = owner
	return nil
}

// AddDecisionObserver registers a receiver for completed retrievals (ADR-0103 D3).
//
// Add-many rather than replace-one: provenance is not exclusive, and several plugins
// (a receipt lane, a quality monitor) may legitimately want the same stream. Every
// registered observer sees every retrieval, in registration order.
//
// The implementation MUST return promptly and MUST NOT panic — it is called on the
// kernel's hottest path, synchronously, after assembly.
// AddAgentActivityObserver registers a receiver for agent tool activity.
//
// The operator-facing counterpart to ADR-0098's progress channel: append-only,
// and it NAMES the tool and its arguments, which the phase vocabulary
// deliberately does not. Use it for a console inspecting a run; never for a
// customer-facing status line.
//
// Add-many, like AddDecisionObserver. The implementation MUST return promptly
// and MUST NOT panic — it is called synchronously around a tool call the agent
// is waiting on.
func (r *Registry) AddAgentActivityObserver(o domain.AgentActivityObserver) {
	if o != nil {
		r.activityObs = append(r.activityObs, o)
	}
}

// AddLoginObserver registers a receiver for operator Login attempts (ADR-0130
// 1f). Add-many: a receipt lane and a security monitor may both want them.
// Observation only — the per-source login limiter is constructed inside the
// operator service and gates Login whether or not any observer is registered.
// The implementation MUST return promptly and MUST NOT panic; it is called
// synchronously inside the Login RPC.
func (r *Registry) AddLoginObserver(o domain.LoginObserver) {
	if o != nil {
		r.loginObs = append(r.loginObs, o)
	}
}

// AddOperatorRefusalObserver registers a receiver for operator-plane role
// refusals (ADR-2108): each PermissionDenied the role gate gives a signed-in
// member or viewer. Add-many, like AddLoginObserver. Observation only — the
// gate refuses the call whether or not any observer is registered. The
// implementation MUST return promptly and MUST NOT panic; it is called
// synchronously on the refused request's path.
func (r *Registry) AddOperatorRefusalObserver(o domain.OperatorRefusalObserver) {
	if o != nil {
		r.refusalObs = append(r.refusalObs, o)
	}
}

// AddLinkObserver registers a receiver for the links a person confirms, and the
// confirmed links a person retracts, in the operator review lane (ENG-2419,
// ENG-2433): the premium characteristic evaluator re-judges the linked objects
// (ADR-0161 D3). Add-many. Observation only — it runs after the write is
// durable and cannot refuse it. MUST NOT panic; called synchronously inside the
// confirm or retract RPC.
func (r *Registry) AddLinkObserver(o domain.LinkObserver) {
	if o != nil {
		r.linkObs = append(r.linkObs, o)
	}
}

// AddLedgerCitationObserver registers a receiver for every run-ledger entry
// recorded with read citations (ADR-0165 D5): the premium exposure ledger
// records agent reads that overlap held-back evaluation data. Add-many.
// Observation only — it runs after the entry is durable and cannot refuse it.
// MUST NOT panic or block; called synchronously by the ledger writer.
func (r *Registry) AddLedgerCitationObserver(o domain.LedgerCitationObserver) {
	if o != nil {
		r.citeObs = append(r.citeObs, o)
	}
}

// AddHook contributes an ADR-0139 D11 lifecycle hook. Add-many: plugin hooks run
// in one chain with the operator's execution.hooks, ordered by priority then name
// (a name must be unique across both, or boot fails). A hook can only narrow a
// decision — the chain enforces it — so registering one never widens authority.
func (r *Registry) AddHook(h domain.Hook) {
	if h != nil {
		r.hooks = append(r.hooks, h)
	}
}

// AddFinalAnswerCheck contributes a final-answer check of the single-agent lane
// (domain.FinalAnswerCheck; ENG-3236). Add-many: an answer must pass every
// check. The kernel names no check; the plugin that owns the facts a closing
// rests on decides it. A nil check, or one without a name, is refused.
func (r *Registry) AddFinalAnswerCheck(owner string, c domain.FinalAnswerCheck) error {
	if c == nil || strings.TrimSpace(c.Name()) == "" {
		return fmt.Errorf("AddFinalAnswerCheck(%s): a final-answer check needs a name", owner)
	}
	r.answerChecks = append(r.answerChecks, c)
	return nil
}

// AddToolCallRecorder contributes a tool call recorder (domain.ToolCallRecorder;
// ENG-3244). Add-many; every recorder sees every attempted call before the
// executor decides it, and a recording error refuses the call. A nil or
// nameless recorder is refused.
func (r *Registry) AddToolCallRecorder(owner string, rec domain.ToolCallRecorder) error {
	if rec == nil || strings.TrimSpace(rec.Name()) == "" {
		return fmt.Errorf("AddToolCallRecorder(%s): a tool call recorder needs a name", owner)
	}
	r.toolRecorders = append(r.toolRecorders, rec)
	return nil
}

// AddOntologyDraftCheck contributes a check run on every agent-drafted
// ontology change before it reaches its approver (domain.OntologyDraftCheck;
// ENG-3462). Add-many; the kernel names no check, and a check's findings are
// evidence for the approver, never a condition of the draft. A nil or
// nameless check is refused.
func (r *Registry) AddOntologyDraftCheck(owner string, c domain.OntologyDraftCheck) error {
	if c == nil || strings.TrimSpace(c.Name()) == "" {
		return fmt.Errorf("AddOntologyDraftCheck(%s): an ontology draft check needs a name", owner)
	}
	r.draftChecks = append(r.draftChecks, c)
	return nil
}

// AddRequestIntake contributes a request intake (domain.RequestIntake;
// ENG-3271). Add-many; every intake runs when a single-agent request starts,
// before its agent's first step, and an error refuses the request. A nil or
// nameless intake is refused.
func (r *Registry) AddRequestIntake(owner string, i domain.RequestIntake) error {
	if i == nil || strings.TrimSpace(i.Name()) == "" {
		return fmt.Errorf("AddRequestIntake(%s): a request intake needs a name", owner)
	}
	r.intakes = append(r.intakes, i)
	return nil
}

// AddHookObserver receives every hook invocation record (ADR-0139 D11; the D7
// event-log seam). Add-many. MUST return promptly and MUST NOT panic.
func (r *Registry) AddHookObserver(o domain.HookObserver) {
	if o != nil {
		r.hookObs = append(r.hookObs, o)
	}
}

func (r *Registry) AddDecisionObserver(o domain.DecisionObserver) {
	if o != nil {
		r.decisionObs = append(r.decisionObs, o)
	}
}

// AddEvidenceTransformer registers a transformation-stage consumer for the
// evidence outbox (ADR-0108 D3). Add-many: several transformers may watch the
// same archive for different shapes; each sees every delivery at least once and
// answers handled=false for shapes that are not its own. Registered
// transformers are what make the kernel start the outbox consumer at all.
func (r *Registry) AddEvidenceTransformer(t domain.EvidenceTransformer) {
	if t != nil {
		r.transformers = append(r.transformers, t)
	}
}

// AddErasureParticipant registers a plugin's participant in the ADR-0137 erase
// transaction (S7): it deletes the plugin's own rows keyed by the evidence ids being
// erased, inside the same transaction and before the evidence rows, so they never make
// the erase roll back. Add-many. Failing the participant fails (rolls back) the erase.
func (r *Registry) AddErasureParticipant(p domain.ErasureParticipant) {
	if p != nil {
		r.erasureParts = append(r.erasureParts, p)
	}
}

// AddInputsRepairedParticipant registers a plugin's participant in a mapping
// repair's retirement transaction (ADR-0161 D10): it marks the plugin's own
// records that cite a (source, mapping revision) the repair replaced, as the
// event store marks run-ledger entries. Add-many. Failing the participant
// fails (rolls back) the retirement.
func (r *Registry) AddInputsRepairedParticipant(p domain.InputsRepairedParticipant) {
	if p != nil {
		r.repairParts = append(r.repairParts, p)
	}
}

// AddErasureObserver registers a receiver for every executed erasure's content-free
// receipt, after commit (ADR-0137 D8). Add-many. MUST return promptly, MUST NOT panic.
func (r *Registry) AddErasureObserver(o domain.ErasureObserver) {
	if o != nil {
		r.erasureObs = append(r.erasureObs, o)
	}
}

// AddErasureTailStep registers a plugin step of the ADR-0137 D7 async tail: queued once
// per executed erasure and run by the erasure worker with what it erased, to delete
// records the plugin keeps outside Postgres that derive from them. Add-many; names
// must be unique (a duplicate is ignored with a warning).
func (r *Registry) AddErasureTailStep(s domain.ErasureTailStep) {
	if s != nil {
		r.erasureTails = append(r.erasureTails, s)
	}
}

// erasureTailStepNames lists the steps' outbox names, the erase transaction queues one
// row per request for each (postgres.WithErasureTailSteps).
func erasureTailStepNames(steps []domain.ErasureTailStep) []string {
	out := make([]string, 0, len(steps))
	for _, s := range steps {
		if s != nil {
			out = append(out, s.Step())
		}
	}
	return out
}

// AddKnowledgeKinds declares knowledge kinds this plugin produces (ADR-0110
// D1). Add-many; duplicate KIND declarations across plugins fail the boot in
// NewKindRegistry — two owners for one kind is a fight the boot must referee.
func (r *Registry) AddKnowledgeKinds(specs ...domain.KindSpec) {
	r.kinds = append(r.kinds, specs...)
}

// AddRelationSpecs declares link verbs this plugin produces (five-planes step 2;
// FIVE-PLANES-BUILD.md amendment S3). Add-many, and the same referee rule as
// AddKnowledgeKinds: a duplicate verb — or one that redeclares a built-in seed —
// fails the boot in NewRelationRegistry rather than letting two owners disagree
// about whether a verb is symmetric between two writes of one batch.
func (r *Registry) AddRelationSpecs(specs ...domain.RelationSpec) {
	r.relations = append(r.relations, specs...)
}

// AddResolutionAuthority registers a resolution policy implementation
// (ADR-0110 D3). Add-many; a kind opts in by naming the policy in its spec.
func (r *Registry) AddResolutionAuthority(a domain.ResolutionAuthority) {
	if a != nil {
		r.authorities = append(r.authorities, a)
	}
}

// AddLifecycle registers a background component to Start at boot and Stop on shutdown.
func (r *Registry) AddLifecycle(l Lifecycle) { r.lifecycles = append(r.lifecycles, l) }

// AddAgentSource contributes an agent discovery source (ADR-0075). Tier-2 add-many:
// its definitions are registered alongside the built-in filesystem + model sources.
func (r *Registry) AddAgentSource(src AgentSource) {
	if src != nil {
		r.agentSources = append(r.agentSources, src)
	}
}

// AddAgent contributes a single REGULAR agent definition. System privilege is forced
// off here — a regular-agent registration can never confer system status (that must go
// through AddSystemAgent). Tier-2 add-many.
func (r *Registry) AddAgent(def domain.AgentDefinition) {
	def.System = false
	r.agentSources = append(r.agentSources, staticAgentSource{name: "agent:" + def.ID, defs: []domain.AgentDefinition{def}})
}

// AddMCPServer contributes an external MCP tool server (ADR-0075 / ADR-0043). Tier-2
// add-many: connected + tool-registered alongside the config-declared servers.
func (r *Registry) AddMCPServer(spec MCPServerSpec) {
	if spec.ID != "" {
		r.mcpServers = append(r.mcpServers, spec)
	}
}

// AddSystemAgent contributes a PRIVILEGED system agent (bypasses auction/Gatekeeper by
// construction). System status is a policy decision, so this is an EXPLICIT, auditable
// grant: it stamps System=true and the composition root logs the grant at registration.
// Only a compiled-in (trusted) plugin can reach this; an untrusted plugin must never get
// system status. ADR-0074 Tier-3 boundary made visible.
func (r *Registry) AddSystemAgent(def domain.AgentDefinition) {
	def.System = true
	r.agentSources = append(r.agentSources, staticAgentSource{name: "system-agent:" + def.ID, defs: []domain.AgentDefinition{def}})
}

// composedPlugins is the resolved output of applyPlugins: the merged Options plus the
// contributions the composition root consumes at specific points (lifecycles at
// boot/shutdown, agent sources at registry-seed time). A struct keeps the seam
// extensible as more Tier-2 add-many points arrive (MCP sources, etc.).
type composedPlugins struct {
	opts         Options
	lifecycles   []Lifecycle
	agentSources []AgentSource
	mcpServers   []MCPServerSpec
	// publishedTools is the composed Published Tool Surface (ADR-0126 D2): every
	// tool an ENTITLED plugin published, in registration order, with its handler
	// and owner. It is the read snapshot a renderer (the MCP endpoint, and any
	// later transport) serves from — the composition root hands it over; nothing
	// in internal/ reaches back into the registry for it.
	publishedTools domain.PublishedToolSurface
	// capabilities are the operator capability strings contributed by entitled plugins,
	// deduped and order-stable. The kernel appends these to its own base set at handshake
	// time without interpreting any of them (ADR-0082 D2).
	capabilities []string
	// statuses records every declared plugin and whether it actually registered — the
	// data behind the Snapshot handshake's `plugins` field (operator.proto
	// PluginInfoOp; ADR-0082 D9 as shipped by ADR-0089, not a separate RPC).
	statuses []PluginStatus
	// built is the ordered set of plugins that registered, retained so the composition
	// root can drive their optional Build phase once the kernel stacks exist (D12).
	built []Plugin
	// migrations are the plugins' schema migration lanes (Registry.AddMigrations), in
	// registration order: applied after core's migrations at boot
	// (PgVectorAdapter.BootPluginMigrations) and by `migrate up|status` (RunMigrateWith).
	migrations []migrate.Lane
	// modulePaths are the plugins' read-only Python package folders for the
	// sandboxed Python run (Registry.AddSandboxModulePath), in registration order.
	modulePaths []string
	// profileDirs and skillDirs are the plugins' agent-profile and skill folders
	// (Registry.AddAgentProfileDir / AddSkillDir, ADR-0075 Amendment A), in
	// registration order.
	profileDirs []string
	skillDirs   []string
}

// PluginStatus pairs a plugin's declaration with what actually happened to it at boot.
// Declaration (PluginManifest) and runtime state are kept separate on purpose: the manifest
// is immutable data the plugin ships, the status is this deployment's outcome.
type PluginStatus struct {
	Manifest PluginManifest
	// State is one of the PluginState* constants.
	State string
	// Missing lists required plugin IDs unavailable in this deployment, when State is
	// "deps_unmet". A dependency counts as unavailable whether it was never built or was
	// merely not entitled — the two are deliberately indistinguishable here.
	Missing []string
	// Reason is operator-facing detail from the entitlement provider, when it declined or
	// flagged the plugin.
	Reason string
	// ExpiresAt, when set, is the entitlement expiry — surfaced so a UI can warn ahead.
	ExpiresAt *time.Time
}

// Plugin states surfaced to operators (ADR-0082 D9). A UI renders each differently:
// active ⇒ the plugin's panels; not_entitled ⇒ a locked panel with an upgrade path;
// expired ⇒ still working inside grace, with a renewal prompt; deps_unmet ⇒ "requires X".
const (
	PluginStateActive      = "active"
	PluginStateDepsUnmet   = "deps_unmet"
	PluginStateNotEntitled = "not_entitled"
	PluginStateExpired     = "expired"
)

// orderPlugins returns the plugins in dependency order (dependencies first) along with the
// status of each. A plugin whose Requires are not all present is SKIPPED, not fatal
// (ADR-0082 D10): with subscriptions an unmet dependency is a billing combination, and a
// paying customer must never get a kernel that refuses to boot because of one. Skipping
// cascades — a plugin depending on a skipped plugin is itself unmet.
//
// Cycles are a packaging bug, not a customer state, so they are reported as an error.
func orderPlugins(plugins []Plugin) ([]Plugin, []PluginStatus, error) {
	present := make(map[string]Plugin, len(plugins))
	order := make([]string, 0, len(plugins))
	for _, p := range plugins {
		if p == nil {
			continue
		}
		id := p.Manifest().ID
		if id == "" {
			return nil, nil, fmt.Errorf("plugin with empty Manifest().ID; every plugin needs a stable id")
		}
		if _, dup := present[id]; dup {
			return nil, nil, fmt.Errorf("duplicate plugin id %q", id)
		}
		present[id] = p
		order = append(order, id)
	}

	// Resolve which ids can actually activate: iterate to a fixed point so that skipping
	// cascades transitively through dependents.
	ok := make(map[string]bool, len(present))
	for id := range present {
		ok[id] = true
	}
	for changed := true; changed; {
		changed = false
		for id, p := range present {
			if !ok[id] {
				continue
			}
			for _, dep := range p.Manifest().Requires {
				if !ok[dep] {
					ok[id] = false
					changed = true
					break
				}
			}
		}
	}

	// Kahn over the activatable subset, seeded in declaration order for determinism.
	var (
		sorted   []Plugin
		statuses []PluginStatus
		done     = make(map[string]bool, len(present))
	)
	for progress := true; progress; {
		progress = false
		for _, id := range order {
			if done[id] || !ok[id] {
				continue
			}
			ready := true
			for _, dep := range present[id].Manifest().Requires {
				if !done[dep] {
					ready = false
					break
				}
			}
			if !ready {
				continue
			}
			done[id] = true
			sorted = append(sorted, present[id])
			progress = true
		}
	}

	for _, id := range order {
		p := present[id]
		if done[id] {
			statuses = append(statuses, PluginStatus{Manifest: p.Manifest(), State: PluginStateActive})
			continue
		}
		if ok[id] {
			// Activatable but never became ready ⇒ a dependency cycle.
			return nil, nil, fmt.Errorf("plugin dependency cycle involving %q", id)
		}
		var missing []string
		for _, dep := range p.Manifest().Requires {
			if _, exists := present[dep]; !exists {
				missing = append(missing, dep)
			} else if !ok[dep] {
				missing = append(missing, dep)
			}
		}
		statuses = append(statuses, PluginStatus{Manifest: p.Manifest(), State: PluginStateDepsUnmet, Missing: missing})
	}
	return sorted, statuses, nil
}

// applyPlugins runs every plugin's Register and folds the collected contributions into
// the effective Options (composing with any directly-set fields). Direct Options fields
// and plugin contributions coexist: e.g. premium may set TraceWrapper directly (Langfuse)
// while a reactive plugin contributes the signal receiver + control service + lifecycle.
// ADR-0074 / ADR-0075.
func applyPlugins(opts Options) (composedPlugins, error) {
	if len(opts.Plugins) == 0 {
		return composedPlugins{opts: opts}, nil
	}
	// ADR-0082 D3: the entitlement chokepoint. Evaluated BEFORE dependency resolution, so
	// a plugin depending on an unentitled one correctly reports deps_unmet — "not paid for"
	// and "not present" are deliberately indistinguishable to everything downstream.
	var (
		entitled    []Plugin
		declined    []PluginStatus
		entitlement = make(map[string]Entitlement, len(opts.Plugins))
	)
	for _, p := range opts.Plugins {
		if p == nil {
			continue
		}
		m := p.Manifest()
		e := resolveEntitlement(opts.Entitlements, m)
		entitlement[m.ID] = e
		if !e.Allowed {
			declined = append(declined, PluginStatus{
				Manifest: m, State: e.State, Reason: e.Reason, ExpiresAt: e.ExpiresAt,
			})
			slog.Info("ADR-0082: plugin not activated",
				"plugin", m.ID, "state", e.State, "reason", e.Reason)
			continue
		}
		entitled = append(entitled, p)
	}

	ordered, statuses, err := orderPlugins(entitled)
	if err != nil {
		return composedPlugins{opts: opts}, err
	}
	// Carry entitlement detail onto the resolved statuses — a plugin can be active yet
	// EXPIRED (running inside its grace period), which operators must be able to see.
	for i := range statuses {
		e := entitlement[statuses[i].Manifest.ID]
		if statuses[i].State == PluginStateActive && e.State == PluginStateExpired {
			statuses[i].State = PluginStateExpired
		}
		if statuses[i].Reason == "" {
			statuses[i].Reason = e.Reason
		}
		statuses[i].ExpiresAt = e.ExpiresAt
	}
	statuses = append(statuses, declined...)
	for _, st := range statuses {
		if st.State == PluginStateDepsUnmet {
			slog.Warn("ADR-0082: plugin skipped — unmet dependencies",
				"plugin", st.Manifest.ID, "missing", st.Missing)
		}
	}

	reg := &Registry{}
	for _, p := range ordered {
		m := p.Manifest()
		if err := p.Register(reg); err != nil {
			return composedPlugins{opts: opts}, fmt.Errorf("plugin %q register: %w", m.ID, err)
		}
		reg.AddCapability(m.Capabilities...)
		slog.Info("ADR-0074: plugin registered",
			"plugin", m.ID, "version", m.Version, "capabilities", len(m.Capabilities))
	}

	// TraceWrapper: chain registered wrappers over any directly-set one.
	if len(reg.traceWrappers) > 0 {
		base := opts.TraceWrapper
		wrappers := reg.traceWrappers
		opts.TraceWrapper = func(g domain.Generator, sub string) domain.Generator {
			if base != nil {
				g = base(g, sub)
			}
			for _, w := range wrappers {
				g = w(g, sub)
			}
			return g
		}
	}
	// AgentCallLogger: plugin wins only if not set directly.
	if opts.AgentCallLogger == nil && reg.agentCallLogger != nil {
		opts.AgentCallLogger = reg.agentCallLogger
	}
	// NewSignalReceiver: plugin wins only if not set directly.
	if opts.NewSignalReceiver == nil && reg.signalReceiver != nil {
		opts.NewSignalReceiver = reg.signalReceiver
	}
	// NewCredentialSource (ADR-0141): plugin wins only if not set directly.
	if opts.NewCredentialSource == nil && reg.credentialSource != nil {
		opts.NewCredentialSource = reg.credentialSource
	}
	// Authorizer + PolicyAdmin: plugin wins only if not set directly.
	if opts.Authorizer == nil && reg.authorizer != nil {
		opts.Authorizer = reg.authorizer
	}
	if opts.PolicyAdmin == nil && reg.policyAdmin != nil {
		opts.PolicyAdmin = reg.policyAdmin
	}
	if opts.IdentityResolver == nil && reg.identityResolver != nil {
		opts.IdentityResolver = reg.identityResolver
	}
	if opts.RuleEvaluator == nil && reg.ruleEvaluator != nil {
		opts.RuleEvaluator = reg.ruleEvaluator
	}
	if opts.ObjectModelValues == nil && reg.modelValues != nil {
		opts.ObjectModelValues = reg.modelValues
	}
	if opts.NewAuthenticator == nil && reg.authenticator != nil {
		opts.NewAuthenticator = reg.authenticator
	}
	if opts.ApprovalRoleHolders == nil && reg.roleHolders != nil {
		opts.ApprovalRoleHolders = reg.roleHolders
	}
	if opts.ApprovalPeople == nil && reg.people != nil {
		opts.ApprovalPeople = reg.people
	}
	if opts.RoleMappingOwner == "" {
		opts.RoleMappingOwner = reg.roleMappingOwner
	}
	if opts.IngressResolver == nil && reg.ingressResolver != nil {
		opts.IngressResolver = reg.ingressResolver
	}
	// ExtraServices: compose every registered gRPC service with any directly-set one.
	if len(reg.grpcServices) > 0 {
		base := opts.ExtraServices
		services := reg.grpcServices
		if err := checkOperatorPlaneServiceNames(append([]func(*grpc.Server){base}, services...)...); err != nil {
			return composedPlugins{opts: opts}, err
		}
		opts.ExtraServices = func(s *grpc.Server) {
			if base != nil {
				base(s)
			}
			for _, reg := range services {
				reg(s)
			}
		}
	}
	// Agent-plane gRPC services (ADR-0118 D3): merged by declared name; a name
	// set directly on Options wins over a plugin's (the plugin-wins-only-if-unset
	// rule, per key).
	if len(reg.agentGRPC) > 0 {
		if opts.AgentGRPCServices == nil {
			opts.AgentGRPCServices = make(map[string]func(*grpc.Server), len(reg.agentGRPC))
		}
		for name, f := range reg.agentGRPC {
			if _, taken := opts.AgentGRPCServices[name]; !taken {
				opts.AgentGRPCServices[name] = f
			}
		}
	}
	// Operator method roles (T-20261113-core-operator-authz-hardcodes-premium-plane):
	// merged per method. A method classified both directly on Options and by a
	// plugin must agree — disagreement is two answers to an access question, so it
	// fails the boot rather than letting either win silently.
	if len(reg.methodRoles) > 0 {
		if opts.OperatorMethodRoles == nil {
			opts.OperatorMethodRoles = make(map[string]OperatorMethodRole, len(reg.methodRoles))
		}
		for full, role := range reg.methodRoles {
			if prev, set := opts.OperatorMethodRoles[full]; set && prev != role {
				return composedPlugins{opts: opts}, fmt.Errorf("operator method roles: %s is %q on Options but a plugin declared %q", full, prev, role)
			}
			opts.OperatorMethodRoles[full] = role
		}
	}
	// Approval classes: plugin-declared routing rows join any set directly on
	// Options; one class with two different rows fails the boot, like the
	// method roles above. Shipped-class clashes are refused by buildApprovalHub.
	if len(reg.approvalClasses) > 0 {
		for _, row := range reg.approvalClasses {
			dup := false
			for _, prev := range opts.ApprovalClasses {
				if prev.Class == row.Class {
					if !sameApprovalClassRule(prev, row) {
						return composedPlugins{opts: opts}, fmt.Errorf("approvals: class %q is routed %v on Options but a plugin declared %v", row.Class, prev.Approvers, row.Approvers)
					}
					dup = true
				}
			}
			if !dup {
				opts.ApprovalClasses = append(opts.ApprovalClasses, row)
			}
		}
	}
	// Substrate consultant (ADR-0118 D5): plugin wins only if not set directly.
	if opts.SubstrateConsultant == nil && reg.substrateConsult != nil {
		opts.SubstrateConsultant = reg.substrateConsult
	}
	// DecisionObservers: fan out to every registered observer plus any directly-set one
	// (ADR-0103 D3). Composed into a single value so the retrieval call site stays one
	// nil check rather than a loop.
	if len(reg.decisionObs) > 0 {
		fan := make(domain.MultiDecisionObserver, 0, len(reg.decisionObs)+1)
		if opts.DecisionObserver != nil {
			fan = append(fan, opts.DecisionObserver)
		}
		fan = append(fan, reg.decisionObs...)
		opts.DecisionObserver = fan
	}
	// AgentActivityObservers: same fan-out shape as decisions, so the tool call
	// site stays one nil check.
	if len(reg.activityObs) > 0 {
		fan := make(domain.MultiAgentActivityObserver, 0, len(reg.activityObs)+1)
		if opts.AgentActivityObserver != nil {
			fan = append(fan, opts.AgentActivityObserver)
		}
		fan = append(fan, reg.activityObs...)
		opts.AgentActivityObserver = fan
	}
	// LoginObservers (ADR-0130 1f): same fan-out shape, so Login stays one nil check.
	if len(reg.loginObs) > 0 {
		fan := make(domain.MultiLoginObserver, 0, len(reg.loginObs)+1)
		if opts.LoginObserver != nil {
			fan = append(fan, opts.LoginObserver)
		}
		fan = append(fan, reg.loginObs...)
		opts.LoginObserver = fan
	}
	// OperatorRefusalObservers (ADR-2108): same fan-out shape, so the role gate
	// stays one nil check.
	if len(reg.refusalObs) > 0 {
		fan := make(domain.MultiOperatorRefusalObserver, 0, len(reg.refusalObs)+1)
		if opts.OperatorRefusalObserver != nil {
			fan = append(fan, opts.OperatorRefusalObserver)
		}
		fan = append(fan, reg.refusalObs...)
		opts.OperatorRefusalObserver = fan
	}
	// LinkObservers (ENG-2419): same fan-out shape, so the review lane stays one
	// nil check.
	if len(reg.linkObs) > 0 {
		fan := make(domain.MultiLinkObserver, 0, len(reg.linkObs)+1)
		if opts.LinkObserver != nil {
			fan = append(fan, opts.LinkObserver)
		}
		fan = append(fan, reg.linkObs...)
		opts.LinkObserver = fan
	}
	// LedgerCitationObservers (ADR-0165 D5): same fan-out shape.
	if len(reg.citeObs) > 0 {
		fan := make(domain.MultiLedgerCitationObserver, 0, len(reg.citeObs)+1)
		if opts.LedgerCitationObserver != nil {
			fan = append(fan, opts.LedgerCitationObserver)
		}
		fan = append(fan, reg.citeObs...)
		opts.LedgerCitationObserver = fan
	}
	// Lifecycle hooks (ADR-0139 D11): appended; the chain orders them. Observers
	// fan out like the other observer seams.
	opts.Hooks = append(opts.Hooks, reg.hooks...)
	// ENG-3236: final-answer checks, appended; the lane runs them all.
	opts.FinalAnswerChecks = append(opts.FinalAnswerChecks, reg.answerChecks...)
	// ENG-3244: tool call recorders, appended; the server runs them all.
	opts.ToolCallRecorders = append(opts.ToolCallRecorders, reg.toolRecorders...)
	// ENG-3462: ontology draft checks, appended; the drafts bridge runs them all.
	opts.OntologyDraftChecks = append(opts.OntologyDraftChecks, reg.draftChecks...)
	// ENG-3271: request intakes, appended; the lane runs them all.
	opts.RequestIntakes = append(opts.RequestIntakes, reg.intakes...)
	if len(reg.hookObs) > 0 {
		fan := make(domain.MultiHookObserver, 0, len(reg.hookObs)+1)
		if opts.HookObserver != nil {
			fan = append(fan, opts.HookObserver)
		}
		fan = append(fan, reg.hookObs...)
		opts.HookObserver = fan
	}
	// Erasure participants and observers (ADR-0137 S7/D8): participants appended in
	// registration order; observers fan out like the other observer seams.
	opts.ErasureParticipants = append(opts.ErasureParticipants, reg.erasureParts...)
	opts.InputsRepairedParticipants = append(opts.InputsRepairedParticipants, reg.repairParts...)
	opts.ErasureTailSteps = append(opts.ErasureTailSteps, reg.erasureTails...)
	if len(reg.erasureObs) > 0 {
		fan := make(domain.MultiErasureObserver, 0, len(reg.erasureObs)+1)
		if opts.ErasureObserver != nil {
			fan = append(fan, opts.ErasureObserver)
		}
		fan = append(fan, reg.erasureObs...)
		opts.ErasureObserver = fan
	}
	// Evidence transformers (ADR-0108 D3): appended in registration order.
	opts.EvidenceTransformers = append(opts.EvidenceTransformers, reg.transformers...)
	// Knowledge kinds + resolution authorities (ADR-0110): validated together
	// at boot by NewKindRegistry.
	opts.KnowledgeKinds = append(opts.KnowledgeKinds, reg.kinds...)
	opts.ResolutionAuthorities = append(opts.ResolutionAuthorities, reg.authorities...)
	// Relation specs (five-planes step 2): same shape, validated at boot by
	// NewRelationRegistry over the built-in seeds.
	opts.RelationSpecs = append(opts.RelationSpecs, reg.relations...)
	// Capabilities: dedupe, preserving first-seen order so the handshake list is stable
	// across boots (a UI diffing capabilities should not see spurious churn).
	var caps []string
	seen := make(map[string]bool, len(reg.capabilities))
	for _, c := range reg.capabilities {
		if !seen[c] {
			seen[c] = true
			caps = append(caps, c)
		}
	}

	return composedPlugins{
		opts:           opts,
		lifecycles:     reg.lifecycles,
		agentSources:   reg.agentSources,
		mcpServers:     reg.mcpServers,
		publishedTools: reg.publishedTools,
		capabilities:   caps,
		statuses:       statuses,
		built:          ordered,
		migrations:     reg.migrations,
		modulePaths:    reg.modulePaths,
		profileDirs:    reg.profileDirs,
		skillDirs:      reg.skillDirs,
	}, nil
}

// buildPlugins drives the optional Build phase (ADR-0082 D12) in dependency order, after
// the kernel stacks exist and before gRPC registration + handshake — so a plugin's services
// and capabilities may depend on what Build constructed. Plugins that do not implement
// Builder are skipped.
// liveCapabilities collects the post-Build capability contributions (REC-02).
//
// Separate from buildPlugins so the ORDER is visible at the call site: every
// plugin is built first, then asked what it can actually serve. A plugin polled
// mid-build would answer about a half-constructed self.
func liveCapabilities(plugins []Plugin) []string {
	var out []string
	for _, p := range plugins {
		r, ok := p.(CapabilityReporter)
		if !ok {
			continue
		}
		for _, c := range r.LiveCapabilities() {
			if c != "" {
				out = append(out, c)
			}
		}
	}
	return out
}

func buildPlugins(plugins []Plugin, svc KernelServices) error {
	base := svc.RegisterAgent
	shared := svc
	for _, p := range plugins {
		b, ok := p.(Builder)
		if !ok {
			continue
		}
		// ENG-494/ENG-449: each plugin ingests and writes knowledge as its own
		// source (source:<plugin>:…), never as a shared identity or as no one.
		svc = scopePluginServices(p.Manifest().ID, shared)
		// Each plugin gets its OWN registrar, bounded to its own id namespace.
		// Enforced here rather than trusted to the plugin: the guarantee that a
		// plugin cannot mint a principal outside itself is only worth something
		// if the seam holds it, and every plugin sharing one registrar would
		// leave the namespace rule as a comment.
		svc.RegisterAgent = scopedAgentRegistrar(p.Manifest().ID, base)
		if err := b.Build(svc); err != nil {
			return fmt.Errorf("plugin %q build: %w", p.Manifest().ID, err)
		}
		slog.Info("ADR-0082: plugin built", "plugin", p.Manifest().ID)
	}
	return nil
}

// scopedAgentRegistrar bounds a plugin's runtime agent registration to its own
// namespace and forbids privilege.
//
// A nil base means this kernel has no live registry, and that is reported as an
// error rather than swallowed: a plugin told nothing went wrong would report a
// bot as running when nothing had been created.
func scopedAgentRegistrar(pluginID string, base func(domain.AgentDefinition) error) func(domain.AgentDefinition) error {
	if base == nil {
		return nil
	}
	prefix := pluginID + "_"
	return func(def domain.AgentDefinition) error {
		if def.ID != pluginID && !strings.HasPrefix(def.ID, prefix) {
			return fmt.Errorf("plugin %q may only register agents named %q…, not %q", pluginID, prefix, def.ID)
		}
		// Forced, not validated: a plugin that asked for privilege and got an
		// error would simply stop asking, while a plugin that gets an ordinary
		// agent keeps working with exactly the reach it should have.
		def.System = false
		return base(def)
	}
}
