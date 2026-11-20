package knowledgecommit

// Acceptance tests of ADR-0166 (operations brain domain knowledge, revision 2,
// accepted rev 2303) owned by the knowledge-commit bridge — written before the
// feature code (M5-T1, ENG-2375; working procedure: tests written and agreed before
// code). Each test's name carries its acceptance-test ID.
//
// Where the rest is: the premium halves and every other ID in cambrian-premium
// domainknowledge/acceptance_adr0166_test.go; F1, S1, B1 as harness entries in
// cambrian-benchmarks tests/test_opsbrain_domainknowledge_acceptance.py.
//
// A pending test skips naming the M5 ticket that turns it green; with
// CAMBRIAN_ACCEPTANCE_RED=1 it runs on and fails on the missing behaviour. Names
// of new things (Citations, RequestBatchCommit, ApplyBatch) are proposals M5-T2 may
// change; the assertions are the contract.

import (
	"os"
	"reflect"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

const a6T2 = "ENG-2386 (M5-T2 span citations and atomic batch commit)"

func a6Pending(t *testing.T, ticket, missing string) {
	t.Helper()
	if os.Getenv("CAMBRIAN_ACCEPTANCE_RED") == "1" {
		t.Logf("RED mode: running pending acceptance test (%s): %s", ticket, missing)
		return
	}
	t.Skipf("pending %s: %s", ticket, missing)
}

// I1 (core half) Confirmation runs through the knowledge-commit bridge: an agent
// Proposes candidates (each citing one or more spans — evidence id + sheet!range);
// one review per knowledge set raises ONE hub approval carrying every item's keep /
// fix / reject decision; the handler applies it atomically (all items or none), each
// committed item asserted by the reviewer and traceable individually; an agent's
// commit is refused (D2, D3) [1, 12].
func TestA6_I1_BatchCommitOneApprovalAtomic(t *testing.T) {
	a6Pending(t, a6T2, "knowledge items carry one EvidenceID and no span; the bridge commits one item per approval")
	if _, ok := reflect.TypeOf(domain.KnowledgeItem{}).FieldByName("Citations"); !ok {
		t.Error("ADR-0166 D2: domain.KnowledgeItem has no Citations (several evidence id + span references)")
	}
	if _, ok := reflect.TypeOf(Proposal{}).FieldByName("Citations"); !ok {
		t.Error("ADR-0166 D2: knowledgecommit.Proposal has no Citations")
	}
	if _, ok := reflect.TypeOf(&Service{}).MethodByName("RequestBatchCommit"); !ok {
		t.Error("ADR-0166 D3: the bridge has no batch commit (one approval carrying per-item keep/fix/reject)")
	}
	if t.Failed() {
		return
	}
	// Intended (memStore + recording hub of service_test.go): an agent proposes
	// 5 candidates of a designated kind, each with 1-2 citations
	// {evidence, "PFMEA!B7:B9"}; RequestBatchCommit(set, decisions{c1 keep, c2
	// fix(amended values), c3 reject, c4 keep, c5 keep}) raises exactly ONE
	// approval (kind knowledge_commit, the set's CommitClass); a person
	// approves; the handler writes 4 committed items (c1, c2-amended with a
	// "fixed" annotation, c4, c5) each AssertedBy the approver with a SourceRef
	// naming the approval and the candidate (individually traceable), c3
	// recorded rejected; the store holds them all or, when PutItem fails on c4,
	// none of them (atomic); RequestBatchCommit by an agent principal answering
	// its own approval → refused; citations survive the commit unchanged.
	t.Fatal("ADR-0166 I1: batch commit not implemented")
}

// X2 (core half) A review submitted while another review of the same set is
// pending, or a partial batch that fails on one item: the batch applies atomically
// or not at all, the second reviewer is told, nothing is lost (D3) [12].
func TestA6_X2_ConcurrentReviewAndPartialFailure(t *testing.T) {
	a6Pending(t, a6T2, "no batch commit to race")
	if _, ok := reflect.TypeOf(&Service{}).MethodByName("RequestBatchCommit"); !ok {
		t.Fatal("ADR-0166 D3: the bridge has no batch commit")
	}
	// Intended: (a) two RequestBatchCommit calls for the same set from two
	// goroutines → one approval raised, the second call refused with
	// "a review of this set is pending (<approval id>)"; (b) a batch whose 3rd
	// of 5 items fails validation at apply → no item committed, the approval
	// item records the failure, the candidates remain proposed and can be
	// reviewed again (nothing lost); -race clean.
	t.Fatal("ADR-0166 X2: not implemented")
}
