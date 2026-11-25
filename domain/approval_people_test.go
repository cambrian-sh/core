package domain

import (
	"context"
	"errors"
	"testing"
)

type peopleFunc func(ctx context.Context, id string) (bool, error)

func (f peopleFunc) PersonActive(ctx context.Context, id string) (bool, error) { return f(ctx, id) }

// ADR-0142 D18 (owner decision 2026-11-25, ENG-2916): the people source is a
// constructor argument (AGENTS.md §2.3). With it, a person:<id> rule addresses
// the person only while active; a lookup error addresses nobody;
// AllPeopleActive (the explicit OSS default) matches the id alone; no source
// at all addresses nobody; the composition root's indirection addresses nobody
// until the directory is ready.
func TestAddressedHub_PersonRuleNeedsAnActivePerson(t *testing.T) {
	ctx := context.Background()
	cfg, err := DefaultApprovalPolicyConfig().WithDeclared([]ApprovalClassRule{{Class: "person_test", Approvers: []string{"person:ana"}}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewConfigApprovalPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	active, lookupErr := true, error(nil)
	var ready bool
	h := NewAddressedHub(AddressedHubConfig{Policy: p, People: ApprovalPeopleFunc(func() ApprovalPeople {
		if !ready {
			return nil
		}
		return peopleFunc(func(_ context.Context, id string) (bool, error) {
			if id != "ana" {
				t.Errorf("checked %q", id)
			}
			return active, lookupErr
		})
	})})
	oss := NewAddressedHub(AddressedHubConfig{Policy: p, People: AllPeopleActive{}})
	none := NewAddressedHub(AddressedHubConfig{Policy: p})
	it, err := h.Raise(ctx, ApprovalRequest{Kind: "person_test", ActionClass: "person_test", Object: "x/1", Beneficiary: UserPrincipal("asker")})
	if err != nil || it.State != ApprovalPending {
		t.Fatalf("raise: %+v %v", it, err)
	}
	ana := Approver{Principal: UserPrincipal("ana")}
	if ok, _ := oss.answerable(ctx, it, ana); !ok {
		t.Fatal("AllPeopleActive: the named person answers")
	}
	if ok, _ := none.answerable(ctx, it, ana); ok {
		t.Fatal("a hub with no people source must address nobody")
	}
	if ok, _ := h.answerable(ctx, it, ana); ok {
		t.Fatal("before the directory is ready, a person rule addresses nobody")
	}
	ready = true
	if ok, _ := h.answerable(ctx, it, ana); !ok {
		t.Fatal("an active person answers")
	}
	active = false
	if _, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, By: ana}); err == nil {
		t.Fatal("a person no longer active must not answer")
	}
	active, lookupErr = true, errors.New("directory down")
	if ok, _ := h.answerable(ctx, it, ana); ok {
		t.Fatal("a lookup error addresses nobody")
	}
	lookupErr = nil
	got, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, By: ana})
	if err != nil || got.State != ApprovalApproved {
		t.Fatalf("active again: %+v %v", got, err)
	}
}
