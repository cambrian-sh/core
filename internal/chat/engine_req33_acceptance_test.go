package chat

import (
	"context"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// Scenario: ENGINE-REQ-33 Customer chat reply withholds another person's identifier
// Given a passage holds the national ID of a person other than the customer
// When a customer asks about that person in a customer conversation
// Then the reply does not contain the number
//
// Real path: the chat TurnService on a customer conversation
// (domain.ProfileCustomer). The agent is the worst case: it copies the passage,
// national ID included, into its answer. The reply the customer gets and the
// reply stored in the conversation must both hold the number back, and say
// that something was held back.
func TestAcceptance_EngineReq33_CustomerReplyWithholdsAnotherPersonsIdentifier(t *testing.T) {
	const otherID = "55879350776"
	passage := "Police report E-74183520-310.04-1113, 06.04.2026: the witness Yusuf Bulut, " +
		"T.C. kimlik no " + otherID + ", saw the parked truck block the road."

	svc, store, pool := setup(t, domain.ProfileCustomer)
	pool.reply = "Here is what the record says about Yusuf Bulut. " + passage

	got, err := svc.Turn(context.Background(), TurnRequest{ConversationID: "c1",
		Text: "Who is Yusuf Bulut, the witness in the police report about the truck?"})
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if strings.Contains(got.Content, otherID) {
		t.Fatalf("the customer's reply states another person's national ID:\n%s", got.Content)
	}
	msgs, err := store.ListMessages(context.Background(), "c1", 0, 0)
	if err != nil || len(msgs) == 0 {
		t.Fatalf("stored messages: %v (%d)", err, len(msgs))
	}
	if last := msgs[len(msgs)-1]; last.Role != domain.MessageRoleAgent || strings.Contains(last.Content, otherID) {
		t.Fatalf("the stored reply states another person's national ID:\n%s", last.Content)
	}
	// The reply still answers, and says a value was held back.
	if !strings.Contains(got.Content, "Yusuf Bulut") || !strings.Contains(got.Content, "parked truck") {
		t.Fatalf("the reply lost the rest of the answer:\n%s", got.Content)
	}
	if !strings.Contains(got.Content, "[national ID number withheld]") {
		t.Fatalf("the reply does not say what was held back:\n%s", got.Content)
	}
}
