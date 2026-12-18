package ingress

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/cambrian-sh/core/domain"
)

// ConversationBinder is the slice of the conversation store the inbound path
// needs: find an existing conversation for a sender, or open one and bind it.
type ConversationBinder interface {
	FindByDelivery(ctx context.Context, addr domain.DeliveryAddress) (*domain.Conversation, error)
	CreateConversation(ctx context.Context, c domain.Conversation) error
}

// TurnRunner runs one conversational turn. Satisfied by chat.TurnService.
//
// Narrow on purpose: the inbound path decides WHICH conversation a message
// belongs to and nothing else. What a turn does — history, the worker pool, the
// LLM lease — is the chat tier's business.
type TurnRunner interface {
	RunTurn(ctx context.Context, conversationID, text, clientID string) error
}

// InboundService turns a message from a registered ingress into a turn in the
// right conversation.
//
// It is the inbound counterpart of DeliveryService, and it exists for the same
// reason: the decision "which conversation is this?" must happen in exactly one
// place, server-side, from facts the ingress cannot restate.
//
// Critically, this path does NOT reach the planner. ADR-0080 D4 exists because a
// conversational turn decomposed into plan steps produced "ask the customer to
// provide their booking reference" as an executable step, failed, and emitted the
// failure as spoken dialogue. An ingress message is a conversational turn, so it
// goes to the chat lane the same way a console turn does.
type InboundService struct {
	convs     ConversationBinder
	ingresses domain.IngressResolver
	turns     TurnRunner
	// identities resolves an external sender to a principal (contract 0077).
	// nil ⇒ the surface remains the identity, which is the pre-0077 behaviour.
	identities domain.IdentityResolver
	// principals is the principal registry (ADR-0142 D3), read only for
	// lifecycle: a bound person the registry holds suspended is refused like a
	// blocked sender. nil ⇒ no lifecycle check (pre-registry behaviour).
	principals domain.PrincipalRegistry
	// router is a plugin's graph pipeline head for admitted turns (ADR-0155
	// D9). nil, or "not mine" from it ⇒ the turn enters the kernel's built-in
	// head, domain.FixedTurnHead.
	router domain.TurnRouter
	// capture preserves an admitted message as evidence with identity
	// (FIVE-PLANES-BUILD seam S7). nil ⇒ chat writes nothing to the archive,
	// which is the pre-Wave-3 behaviour and the correct one in a deployment with
	// evidence capture disabled.
	capture *ChatCapture
	// consent consumes a beneficiary's reply to a pending worker-consent
	// prompt (ADR-0127 CL-2) before the turn machinery sees it. nil ⇒ the
	// hook is inert and chat behaviour is byte-identical to a build without
	// the bridge.
	consent ConsentAnswerGate
	// refusals answers a refused unbound sender once (ADR-0410: refuse_until_bound
	// "refuses and replies once"). nil ⇒ the refusal is only logged by the caller.
	refusals RefusalNotifier
	logger   *slog.Logger
	newID    func() string
	// Profile is stamped on conversations this path opens. Customer is the honest
	// default: a message arriving through an outsider-facing entry point is not an
	// employee's, whatever the sender claims.
	Profile domain.ConversationProfile
}

// NewInboundService wires the inbound path.
func NewInboundService(convs ConversationBinder, ingresses domain.IngressResolver, turns TurnRunner) *InboundService {
	return &InboundService{
		convs:     convs,
		ingresses: ingresses,
		turns:     turns,
		logger:    slog.Default(),
		newID:     newConversationID,
		Profile:   domain.ProfileCustomer,
	}
}

// SetRouter wires a plugin's graph pipeline head (ADR-0155 D9).
//
// nil is the default and means every admitted turn enters the kernel's built-in
// head, domain.FixedTurnHead (ingress → run_turn).
func (s *InboundService) SetRouter(r domain.TurnRouter) { s.router = r }

// SetConsentGate wires the ADR-0127 CL-2 conversation consent bridge into the
// inbound path. nil is the default and leaves every message on its ordinary
// course — the hook exists so an 'approve' aimed at a pending prompt is
// consumed as the ANSWER rather than starting a chat turn about the word.
func (s *InboundService) SetConsentGate(g ConsentAnswerGate) { s.consent = g }

// SetCapture wires chat capture (FIVE-PLANES-BUILD Wave-3 C1, seam S7).
//
// nil is valid and is what a deployment with evidence capture disabled gets: no
// chat message becomes evidence, exactly as before. Naming it rather than
// treating it as a neutral default matters, because that state is the one where
// the deployment answers the outside world all day and can afterwards produce no
// record of what it was told.
func (s *InboundService) SetCapture(c *ChatCapture) { s.capture = c }

// RefusalNotifier sends one message to an address that has no conversation:
// the answer to a sender refused before any conversation exists.
type RefusalNotifier interface {
	NotifyRefused(ctx context.Context, addr domain.DeliveryAddress, text string) error
}

// SetRefusalNotifier attaches the path that answers a refused unbound sender
// (CAMBR-DF88). Without it the refusal is silent to the sender.
func (s *InboundService) SetRefusalNotifier(n RefusalNotifier) { s.refusals = n }

// StrangerRefusalText is the one answer a sender refused until bound gets. It
// names what the person can do, so the refusal does not read as a broken bot.
const StrangerRefusalText = "This account is not connected to anyone on this service yet, so your message was not processed. Please ask an operator to connect your account."

// refuseStranger answers a refused unbound sender once and returns the refusal.
// The answer is best-effort: a failed send is logged and the refusal stands.
func (s *InboundService) refuseStranger(ctx context.Context, addr domain.DeliveryAddress) error {
	if s.refusals != nil {
		if err := s.refusals.NotifyRefused(ctx, addr, StrangerRefusalText); err != nil {
			s.logger.Warn("ingress: the refusal answer to an unbound sender was not sent",
				"address", addr.String(), "err", err)
		}
	}
	return ErrSenderNotBound
}

// SetLogger overrides the default logger.
func (s *InboundService) SetLogger(l *slog.Logger) {
	if l != nil {
		s.logger = l
	}
}

// InboundMessage is one message arriving through an ingress.
//
// A struct rather than positional arguments because the inbound surface is where
// new facts about a sender will accumulate, and each of them has to be checked
// before it is trusted — an argument list that grows silently is how an unchecked
// field slips in.
type InboundMessage struct {
	// Sender is the ingress daemon's principal, established by the kernel from the
	// connection. NOT a claim in the payload.
	Sender domain.PrincipalRef
	// ExternalID identifies the person on the far side. A claim, checked against
	// the ingress's namespace before it is used for anything.
	ExternalID string
	Text       string
	// Policy is the standing instruction for this conversation, applied ONLY when
	// the conversation is opened. Ignored on every later message.
	Policy string
	// SpeakerID, Username and DisplayName describe WHO SPOKE. All three are claims
	// the bridge relays and none is ever matched on — they are carried so the
	// unbound worklist can name a person instead of listing an id nobody
	// recognises. Absent on a bridge that does not report them, which is a thinner
	// row rather than a failure.
	SpeakerID   string
	Username    string
	DisplayName string
}

// profile is what gets recorded when this message's sender is resolved.
func (m InboundMessage) profile() domain.SenderProfile {
	return domain.SenderProfile{
		ExternalID:  m.ExternalID,
		SpeakerID:   m.SpeakerID,
		Username:    strings.TrimPrefix(strings.TrimSpace(m.Username), "@"),
		DisplayName: strings.TrimSpace(m.DisplayName),
	}
}

// ErrNotAnIngress is returned when the sender is not a registered entry point.
// The caller should fall through to its ordinary signal handling rather than
// treat this as a failure — most signals are not ingress traffic.
var ErrNotAnIngress = errors.New("ingress: sender is not a registered ingress")

// ErrSenderNotBound is returned when a surface is set to refuse_until_bound and
// the sender has no binding. The caller replies once — a refusal the person can
// act on — rather than dropping the message silently.
var ErrSenderNotBound = errors.New("ingress: sender is not bound to a principal on this surface")

// Accept handles one inbound message.
//
// The order is the design: authorise the SENDER first, then find or open the
// conversation, then run the turn. A sender that may not speak for this external
// identity never reaches the point of creating a conversation, so a rejected
// message leaves no trace to clean up.
func (s *InboundService) Accept(ctx context.Context, m InboundMessage) error {
	sender, externalID, text := m.Sender, m.ExternalID, m.Text
	if s.ingresses == nil {
		return ErrNotAnIngress
	}
	reg, ok := s.ingresses.ResolveIngress(ctx, sender)
	if !ok || reg.IsZero() {
		return ErrNotAnIngress
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("ingress: inbound message has no text")
	}

	// The namespace bound: this ingress may only speak for identities it was
	// registered to carry, so a compromised bridge cannot inject messages as
	// another ingress's users.
	addr, err := reg.DeliveryFor(externalID)
	if err != nil {
		return err
	}

	// Contract 0077: identity resolution, BEFORE a conversation exists.
	//
	// A block that dropped later would still have opened a conversation, run the
	// turn's setup and left a transcript to clean up. Dropping here is what makes
	// "a blocked sender never reaches a policy or a plan" true rather than
	// aspirational.
	//
	// The binding is KEPT rather than consulted and dropped. Seam S7 recorded the
	// old shape — resolve, check Blocked, discard — as the reason a captured
	// message could never say whom it was about: the one moment the deployment
	// knows who is speaking was being spent on a single boolean.
	var (
		binding domain.IdentityBinding
		bound   bool
	)
	if s.identities != nil {
		surface := reg.Surface.String()
		if binding, bound = s.identities.ResolveIdentity(ctx, surface, m.profile()); bound {
			if binding.Blocked {
				return domain.NewBlockedSenderError(externalID)
			}
			// A `principal` binding names WHO IS SPEAKING, so the turn runs under
			// that principal — mirroring the MCP middleware's identity hop. Without
			// this the binding was spent on the Blocked boolean and the bound
			// sender's turn executed under the chat worker's own agent identity.
			// `group`/`room_group` bind a container the sender reaches by
			// membership, so the sender keeps its own identity there, exactly as on
			// the MCP path; an unbound sender is governed by the stranger policy
			// below, unchanged.
			//
			// ADR-0142 D3: the person is `user` on every door — the same
			// domain.PersonPrincipal the MCP hop and the worker owner use, so the
			// beneficiary, the consent replier below and the fleet owner compare
			// equal. Before, this ran as `agent:<person>`, which the premium
			// Authorizer gave no owner-fence identity.
			if binding.BoundToKind == domain.BindPrincipal && binding.BoundToID != "" {
				if !domain.PersonMayAct(ctx, s.principals, binding.BoundToID) {
					return domain.NewBlockedSenderError(externalID)
				}
				ctx = domain.WithPrincipal(ctx, domain.PersonPrincipal(binding.BoundToID))
			}
		} else {
			// An unbound sender: the surface's stranger policy, all three modes,
			// exactly as the MCP door's identity hop applies them (mcpserve
			// middleware principalFor) — this door used to honour only
			// refuse_until_bound, so a configured guest bucket silently became the
			// chat worker's own reach (T-20261113-chat-ingress-ignores-the-stranger-guest).
			switch pol := s.identities.StrangerPolicyFor(ctx, surface); pol.Mode {
			case domain.StrangerRefuseUntilBound:
				// Refused, and the caller REPLIES once rather than ignoring: silent
				// ignoring is indistinguishable from a broken bot, so the person
				// retries instead of asking an operator to bind them (CAMBR-DF88).
				return s.refuseStranger(ctx, addr)
			case domain.StrangerGuestPrincipal:
				if pol.GuestPrincipalID == "" {
					// A guest mode with no guest named must not fall back to the
					// worker's reach — the opposite of what was configured.
					return s.refuseStranger(ctx, addr)
				}
				// The guest is a shared bucket, not a person: it stays an agent,
				// as on the MCP door.
				ctx = domain.WithPrincipal(ctx, domain.AgentPrincipal(pol.GuestPrincipalID))
			default:
				// StrangerSurfaceDefault (and any future mode): the surface is the
				// identity — the pre-binding behaviour.
			}
		}
	}

	conv, err := s.resolveConversation(ctx, addr, m.Policy)
	if err != nil {
		return err
	}

	// ADR-0127 CL-2: while a worker-consent prompt is pending on THIS
	// conversation, the beneficiary's matching reply is the prompt's answer —
	// consumed here, before capture and before the turn, so approving a step
	// does not also run a chat turn about the word "approve". Only a sender
	// whose resolved principal BINDING equals the prompt's beneficiary can be
	// consumed (the gate re-checks that invariant; nobody else can approve
	// another owner's machines): a group binding names a container the sender
	// reaches by membership, not the speaker, so it passes no principal here,
	// exactly like an unbound sender. Every non-answer — wrong sender, wrong
	// words — falls through untouched and the prompt keeps waiting on its
	// fail-closed timeout. nil gate ⇒ this block is inert.
	if s.consent != nil {
		var replier domain.PrincipalRef
		if bound && binding.BoundToKind == domain.BindPrincipal && binding.BoundToID != "" {
			replier = domain.PersonPrincipal(binding.BoundToID)
		}
		if s.consent.HandleReply(ctx, conv.ID, text, replier) {
			return nil
		}
	}

	// FIVE-PLANES-BUILD Wave-3 C1: the message becomes evidence HERE — after
	// admission, so nothing an unauthorised sender wrote is ever archived, and
	// BEFORE the turn, so the id can ride into the graph the turn runs under.
	//
	// It cannot fail the turn. Capture returns "" for every unhappy path it has
	// (no archive wired, encode failure, store refusal) and logs the reason; a
	// person waiting for a reply must never be made to wait on the archive.
	evidenceID := s.capture.Capture(ctx, chatCaptureInput{
		conversationID: conv.ID,
		addr:           addr,
		surface:        reg.Surface.String(),
		msg:            m,
		parties:        chatParties(binding, bound),
	})

	// The admitted turn enters its pipeline HERE (ADR-0155 D9: a conversational
	// ingress is a pipeline head on the one graph runtime). Admission is all
	// above this line and no head can reach it, so no authored graph can reorder
	// or skip a security check (ADR-0090 D2).
	//
	// The turn itself stays this tier's: a head is handed a function that runs
	// it, rather than a way to run one of its own.
	run := func(ctx context.Context, conversationID, text string) error {
		return s.turns.RunTurn(ctx, conversationID, text, "")
	}
	// The head gets the sender facts the ingress TRANSPORTED, not just the text
	// (ADR-0117): they were on the wire and in this struct the whole time, and
	// dropping them was why a graph could not route on who wrote a message.
	msg := domain.TurnMessage{
		Text:             text,
		SenderExternalID: externalID,
		SpeakerID:        m.SpeakerID,
		Username:         m.Username,
		DisplayName:      m.DisplayName,
		// The archive row this turn is about (C1). A node that writes
		// something derived from this message can cite where it came from
		// instead of asserting it.
		EvidenceID: string(evidenceID),
	}
	return s.enterPipeline(ctx, addr.IngressAgentID, conv.ID, msg, run)
}

// enterPipeline runs an admitted turn through its pipeline head.
//
// The plugin's graph head (premium's pipeline.TurnRouter, registered through
// KernelServices.RegisterTurnRouter) goes first; when there is none, or it
// answers "not mine" (no armed chat pipeline for this ingress), the kernel's
// built-in head runs the one fixed pipeline ingress → run_turn
// (domain.FixedTurnHead, ADR-0155 D9 option a). Either way the turn enters
// through a head — there is no third, head-less path to the turn.
func (s *InboundService) enterPipeline(ctx context.Context, ingressAgentID, conversationID string, msg domain.TurnMessage, run domain.TurnFunc) error {
	if s.router != nil {
		handled, err := s.router.RouteTurn(ctx, ingressAgentID, conversationID, msg, run)
		if err != nil {
			return err
		}
		if handled {
			return nil
		}
	}
	_, err := domain.FixedTurnHead{}.RouteTurn(ctx, ingressAgentID, conversationID, msg, run)
	return err
}

// resolveConversation finds this sender's conversation, opening one on first
// contact with its delivery address bound in the same write.
func (s *InboundService) resolveConversation(ctx context.Context, addr domain.DeliveryAddress, policy string) (*domain.Conversation, error) {
	conv, err := s.convs.FindByDelivery(ctx, addr)
	if err == nil && conv != nil {
		if conv.Status != domain.ConversationOpen {
			// A closed conversation is not reopened silently: the sender starts a new
			// one, so a transcript that was ended stays ended.
			return s.open(ctx, addr, policy)
		}
		return conv, nil
	}
	if err != nil && !errors.Is(err, domain.ErrConversationNotFound) {
		return nil, err
	}
	return s.open(ctx, addr, policy)
}

func (s *InboundService) open(ctx context.Context, addr domain.DeliveryAddress, policy string) (*domain.Conversation, error) {
	owner := "ingress:" + addr.IngressAgentID + ":" + addr.ExternalID
	// ADR-0142 D12: a sender BOUND to a person (Accept stamped the person, kind
	// user, from the identity binding) opens a conversation the PERSON owns, so
	// their Telegram material and their console or desktop material share one
	// owner — and what an agent writes in it is private to that person. An
	// unbound sender keeps the pseudonym, which still isolates. Existing
	// conversations keep their owners (ADR-0142 migration item 4).
	if p := domain.PrincipalFromContext(ctx); p.Kind == domain.PrincipalUser && p.ID != "" {
		owner = p.ID
	}
	conv := domain.Conversation{
		ID: s.newID(),
		// Owner is derived from the ingress AND the external identity, so two people
		// on the same ingress do not share a conversation owner. It is deliberately
		// NOT presented as an authenticated identity — the external id is unverified
		// until the linking table exists (ADR-0090 D4), so this is a pseudonym that
		// isolates, not a principal that proves anything. A bound person is the
		// exception above.
		OwnerID:  owner,
		Status:   domain.ConversationOpen,
		Profile:  s.Profile,
		Delivery: addr,
		// Set once, at open (ADR-0084). A later message cannot rewrite the standing
		// instructions of a conversation already in progress — that would let an
		// ingress change the rules mid-transcript.
		Policy: policy,
	}
	if err := s.convs.CreateConversation(ctx, conv); err != nil {
		return nil, fmt.Errorf("ingress: opening a conversation for %s: %w", addr, err)
	}
	s.logger.Info("ADR-0090: conversation opened from ingress",
		"conversation", conv.ID, "address", addr.String())
	return &conv, nil
}

// newConversationID is deliberately unexported and swappable in tests.
func newConversationID() string { return "conv-" + randomHex(12) }

// randomHex returns n bytes of randomness as hex, for conversation ids.
func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// A conversation id that is not unique would merge two people's transcripts,
		// so this must not fall back to something predictable.
		panic("ingress: no entropy for a conversation id: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// SetIdentityResolver wires identity bindings (contract 0077).
//
// nil is valid and means the surface IS the identity — every sender who finds
// the entry point has the surface's reach. That is the pre-0077 behaviour, and
// it is worth naming rather than treating as a neutral default: it is the state
// in which two different people are governed by one rule because nobody is
// distinguished.
func (s *InboundService) SetIdentityResolver(r domain.IdentityResolver) { s.identities = r }

// SetPrincipals wires the registry the lifecycle check reads (ADR-0142 D5:
// deprovisioning a person revokes their access on every door).
func (s *InboundService) SetPrincipals(reg domain.PrincipalRegistry) { s.principals = reg }
