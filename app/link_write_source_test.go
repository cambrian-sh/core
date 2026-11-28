package app

import (
	"context"
	"errors"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/substrate/operator"
)

// fakeLinkStore records which writes reached the store.
type fakeLinkStore struct {
	domain.LinkStore // unused methods panic
	confirmed        []string
	retracted        []string
}

func (f *fakeLinkStore) ConfirmLink(_ context.Context, _, linkID, actor string) (domain.Link, error) {
	f.confirmed = append(f.confirmed, linkID)
	return domain.Link{ID: "lnk_conf", FromRef: "person:secret", ToRef: "person:other", AssertedBy: actor}, nil
}

func (f *fakeLinkStore) RetractLink(_ context.Context, _, linkID, _, _ string) error {
	f.retracted = append(f.retracted, linkID)
	return nil
}

// fakeLinkReview answers readability per link id and records the scope asked.
type fakeLinkReview struct {
	readable map[string]bool
	scopes   []*domain.TagPredicate
	pairs    []domain.LinkPair
	pairKeys []domain.LinkPairKey
}

func (f *fakeLinkReview) ReviewCandidates(context.Context, string, int, *domain.TagPredicate) ([]domain.Link, error) {
	return nil, nil
}

func (f *fakeLinkReview) LinkReadable(_ context.Context, _, linkID string, scope *domain.TagPredicate) (bool, error) {
	f.scopes = append(f.scopes, scope)
	return f.readable[linkID], nil
}

// T-20261107-operator-confirmlink-retractlink-act-on-and: a link the operator
// plane cannot read (its candidate stands on someone's owner:X evidence) is
// neither confirmed nor retracted, ConfirmLink returns no row for it, and the
// refusal is the SAME as for an unknown id — hidden answers as absent.
func TestLinkWriteSource_RefusesLinksTheOperatorCannotRead(t *testing.T) {
	store := &fakeLinkStore{}
	review := &fakeLinkReview{readable: map[string]bool{"lnk_visible": true}}
	w := linkWriteSource{links: store, review: review}
	ctx := context.Background()

	rec, err := w.ConfirmLink(ctx, "", "lnk_hidden", "operator:ana")
	if !errors.Is(err, domain.ErrLinkRefused) || rec.ID != "" {
		t.Fatalf("confirm hidden: rec=%+v err=%v, want ErrLinkRefused and no row", rec, err)
	}
	_, absentErr := w.ConfirmLink(ctx, "", "lnk_absent", "operator:ana")
	if err.Error() != "link confirm: no link \"lnk_hidden\" in namespace \"default\": "+domain.ErrLinkRefused.Error() ||
		absentErr.Error() != "link confirm: no link \"lnk_absent\" in namespace \"default\": "+domain.ErrLinkRefused.Error() {
		t.Errorf("hidden and absent refusals differ in shape: %q vs %q", err, absentErr)
	}
	if err := w.RetractLink(ctx, "ns1", "lnk_hidden", "operator:ana", "wrong"); !errors.Is(err, domain.ErrLinkRefused) {
		t.Fatalf("retract hidden: err=%v, want ErrLinkRefused", err)
	}
	if len(store.confirmed) != 0 || len(store.retracted) != 0 {
		t.Fatalf("a hidden link reached the store: confirmed=%v retracted=%v", store.confirmed, store.retracted)
	}

	// A readable link still goes through.
	if rec, err := w.ConfirmLink(ctx, "", "lnk_visible", "operator:ana"); err != nil || rec.ID != "lnk_conf" {
		t.Fatalf("confirm visible: rec=%+v err=%v", rec, err)
	}
	if err := w.RetractLink(ctx, "", "lnk_visible", "operator:ana", "wrong"); err != nil {
		t.Fatalf("retract visible: %v", err)
	}
	// Judged at the operator plane's scope: Bypass with the owner fence kept.
	for _, s := range review.scopes {
		if s != domain.ScopeSystem {
			t.Errorf("readability asked at %+v, want ScopeSystem", s)
		}
	}
}

// No review plane: no write (fail closed), like the inbox that lists nothing.
func TestLinkWriteSource_NoReviewPlaneRefusesWrites(t *testing.T) {
	store := &fakeLinkStore{}
	w := linkWriteSource{links: store}
	if _, err := w.ConfirmLink(context.Background(), "", "lnk_x", "operator:ana"); !errors.Is(err, domain.ErrLinkRefused) {
		t.Fatalf("err = %v, want ErrLinkRefused", err)
	}
	if len(store.confirmed) != 0 {
		t.Fatalf("store reached without a review plane")
	}
}

func (f *fakeLinkReview) ReviewPairs(context.Context, string, int, *domain.TagPredicate) ([]domain.LinkPair, error) {
	return f.pairs, nil
}

func (f *fakeLinkReview) ReadablePair(_ context.Context, key domain.LinkPairKey, scope *domain.TagPredicate) (domain.LinkPair, error) {
	f.scopes = append(f.scopes, scope)
	f.pairKeys = append(f.pairKeys, key)
	for _, p := range f.pairs {
		if p.Key == key {
			return p, nil
		}
	}
	return domain.LinkPair{Key: key}, nil
}

// fakePairWriter records the pair-level writes that reached the store.
type fakePairWriter struct {
	confirmed [][]string
	rejected  [][]string
}

func (f *fakePairWriter) ConfirmLinks(_ context.Context, _ string, ids []string, actor string) ([]domain.Link, error) {
	f.confirmed = append(f.confirmed, ids)
	out := make([]domain.Link, 0, len(ids))
	for _, id := range ids {
		out = append(out, domain.Link{ID: "conf_" + id, SourceRef: "confirm:" + id, AssertedBy: actor})
	}
	return out, nil
}

func (f *fakePairWriter) RejectLinkPair(_ context.Context, _ domain.LinkPairKey, ids []string, _ string) (int, error) {
	f.rejected = append(f.rejected, ids)
	return len(ids), nil
}

func pairOf(from, to string, cands, confirmed []string) domain.LinkPair {
	p := domain.LinkPair{Key: domain.LinkPairKey{NamespaceID: "default", Family: domain.LinkFamilyIdentity,
		FromRef: from, ToRef: to, Relation: domain.RelationSameAs}}
	for _, id := range cands {
		p.Candidates = append(p.Candidates, domain.Link{ID: id, Confidence: 0.5, State: domain.LinkStateCandidate,
			SupportingEvidence: []domain.EvidenceID{domain.EvidenceID("ev_" + id)}})
	}
	for _, id := range confirmed {
		p.Confirmed = append(p.Confirmed, domain.Link{ID: id, State: domain.LinkStateConfirmed})
	}
	return p
}

// ENG-2030: the pair inbox maps each claim once with its readable rows, the
// best candidate's confidence, the supporting evidence of each row, and the
// "extend the confirmation?" flag exactly when a readable confirmation exists.
func TestLinkWriteSource_ListLinkPairs(t *testing.T) {
	review := &fakeLinkReview{pairs: []domain.LinkPair{
		pairOf("entity:a/1", "entity:b/2", []string{"c1", "c2"}, nil),
		pairOf("entity:a/3", "entity:b/4", []string{"c3"}, []string{"k1"}),
	}}
	review.pairs[0].Candidates[1].Confidence = 0.9
	w := linkWriteSource{links: &fakeLinkStore{}, review: review, pairs: &fakePairWriter{}}
	got, err := w.ListLinkPairs(context.Background(), "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || len(got[0].Candidates) != 2 || got[0].Confidence != 0.9 || got[0].AlreadyConfirmed {
		t.Fatalf("pair 0 = %+v", got)
	}
	if !got[1].AlreadyConfirmed || len(got[1].Confirmations) != 1 {
		t.Fatalf("pair 1 must be flagged already confirmed: %+v", got[1])
	}
	if s := got[0].Candidates[0].SupportingEvidenceIDs; len(s) != 1 || s[0] != "ev_c1" {
		t.Fatalf("supporting evidence not mapped: %v", s)
	}
}

// Q1: confirm on a pair writes one confirmation per READABLE open candidate row,
// read at the operator plane's scope, with the key canonically ordered.
func TestLinkWriteSource_ConfirmLinkPairConfirmsEveryReadableRow(t *testing.T) {
	review := &fakeLinkReview{pairs: []domain.LinkPair{pairOf("entity:a/1", "entity:b/2", []string{"c1", "c2"}, nil)}}
	pw := &fakePairWriter{}
	w := linkWriteSource{links: &fakeLinkStore{}, review: review, pairs: pw}
	// Reversed endpoints name the same identity pair.
	recs, err := w.ConfirmLinkPair(context.Background(), operator.LinkPairKey{
		Family: domain.LinkFamilyIdentity, FromRef: "entity:b/2", ToRef: "entity:a/1", Relation: domain.RelationSameAs,
	}, "operator:ana")
	if err != nil {
		t.Fatal(err)
	}
	if len(pw.confirmed) != 1 || len(pw.confirmed[0]) != 2 || len(recs) != 2 || recs[1].SourceRef != "confirm:c2" {
		t.Fatalf("confirmed=%v recs=%+v", pw.confirmed, recs)
	}
	if review.scopes[0] != domain.ScopeSystem || review.pairKeys[0].FromRef != "entity:a/1" {
		t.Fatalf("read the pair at %v as %+v", review.scopes[0], review.pairKeys[0])
	}
}

// A claim with no readable candidate is refused as an absent one, and nothing
// reaches the store; no pair writer or no review plane fails closed.
func TestLinkWriteSource_PairWritesRefuseUnreadableOrUnwired(t *testing.T) {
	key := operator.LinkPairKey{Family: domain.LinkFamilyIdentity, FromRef: "entity:a/1", ToRef: "entity:b/2", Relation: domain.RelationSameAs}
	for name, w := range map[string]linkWriteSource{
		"hidden":    {links: &fakeLinkStore{}, review: &fakeLinkReview{}, pairs: &fakePairWriter{}},
		"no pairs":  {links: &fakeLinkStore{}, review: &fakeLinkReview{pairs: []domain.LinkPair{pairOf("entity:a/1", "entity:b/2", []string{"c1"}, nil)}}},
		"no review": {links: &fakeLinkStore{}, pairs: &fakePairWriter{}},
	} {
		if _, err := w.ConfirmLinkPair(context.Background(), key, "operator:ana"); !errors.Is(err, domain.ErrLinkRefused) {
			t.Errorf("%s confirm: err = %v, want ErrLinkRefused", name, err)
		}
		if _, err := w.RejectLinkPair(context.Background(), key, "operator:ana", "no"); !errors.Is(err, domain.ErrLinkRefused) {
			t.Errorf("%s reject: err = %v, want ErrLinkRefused", name, err)
		}
		if pw, ok := w.pairs.(*fakePairWriter); ok && (len(pw.confirmed) > 0 || len(pw.rejected) > 0) {
			t.Errorf("%s: the store was reached", name)
		}
	}
}

// Q3: reject on a pair retracts every readable open candidate row.
func TestLinkWriteSource_RejectLinkPairRetractsEveryReadableRow(t *testing.T) {
	review := &fakeLinkReview{pairs: []domain.LinkPair{pairOf("entity:a/1", "entity:b/2", []string{"c1", "c2", "c3"}, nil)}}
	pw := &fakePairWriter{}
	obs := &recordingLinkObserver{}
	w := linkWriteSource{links: &fakeLinkStore{}, review: review, pairs: pw, observer: obs}
	n, err := w.RejectLinkPair(context.Background(), operator.LinkPairKey{
		Family: domain.LinkFamilyIdentity, FromRef: "entity:a/1", ToRef: "entity:b/2", Relation: domain.RelationSameAs,
	}, "operator:ana", "not the same person")
	if err != nil || n != 3 || len(pw.rejected) != 1 || len(pw.rejected[0]) != 3 {
		t.Fatalf("n=%d err=%v rejected=%v", n, err, pw.rejected)
	}
	// ENG-3149: the rejected candidates are heard, a study may have read them.
	if len(obs.candidates) != 1 || len(obs.candidates[0]) != 3 || obs.candidates[0][2].ID != "c3" || len(obs.retracted) != 0 {
		t.Fatalf("observed candidates %+v, retracted %+v", obs.candidates, obs.retracted)
	}
}

// recordingLinkObserver records the confirmations and retractions it hears.
type recordingLinkObserver struct {
	namespaces []string
	links      [][]domain.Link
	retracted  [][]domain.Link
	retractNS  []string
	candidates [][]domain.Link
}

func (r *recordingLinkObserver) LinksConfirmed(_ context.Context, namespace string, links []domain.Link) {
	r.namespaces = append(r.namespaces, namespace)
	r.links = append(r.links, links)
}

func (r *recordingLinkObserver) LinksRetracted(_ context.Context, namespace string, links []domain.Link) {
	r.retractNS = append(r.retractNS, namespace)
	r.retracted = append(r.retracted, links)
}

func (r *recordingLinkObserver) CandidatesRetracted(_ context.Context, _ string, links []domain.Link) {
	r.candidates = append(r.candidates, links)
}

// fakeRetractWriter answers the returning retractions with fixed rows.
type fakeRetractWriter struct {
	byID       map[string][]postgres.RetractedLink
	byProducer map[string][]postgres.RetractedLink
	err        error
}

func (f *fakeRetractWriter) RetractLinkReturning(_ context.Context, _, linkID, _, _ string) ([]postgres.RetractedLink, error) {
	return f.byID[linkID], f.err
}

func (f *fakeRetractWriter) RetractByProducerReturning(_ context.Context, _, producer, _ string) ([]postgres.RetractedLink, error) {
	return f.byProducer[producer], f.err
}

func retracted(id, prior string) postgres.RetractedLink {
	return postgres.RetractedLink{Link: domain.Link{ID: id, FromRef: "entity:part/" + id, ToRef: "entity:wo/1",
		State: domain.LinkStateRetracted}, PriorState: prior}
}

// ENG-2433: a durable retraction of a CONFIRMED row reaches the link observer
// (the characteristic evaluator re-judges from it) — by id and by producer; a
// retracted candidate, an idempotent re-retraction, a refused or a failed
// retraction reach nobody.
func TestLinkWriteSource_RetractionsOfConfirmedLinksReachTheLinkObserver(t *testing.T) {
	obs := &recordingLinkObserver{}
	rw := &fakeRetractWriter{
		byID: map[string][]postgres.RetractedLink{
			"lnk_conf": {retracted("lnk_conf", domain.LinkStateConfirmed)},
			"lnk_cand": {retracted("lnk_cand", domain.LinkStateCandidate)},
		},
		byProducer: map[string][]postgres.RetractedLink{
			"pass-7": {retracted("p1", domain.LinkStateConfirmed), retracted("p2", domain.LinkStateCandidate), retracted("p3", domain.LinkStateConfirmed)},
		},
	}
	review := &fakeLinkReview{readable: map[string]bool{"lnk_conf": true, "lnk_cand": true, "lnk_again": true}}
	store := &fakeLinkStore{}
	w := linkWriteSource{links: store, review: review, retracts: rw, observer: obs}
	ctx := context.Background()

	if err := w.RetractLink(ctx, "", "lnk_hidden", "operator:ana", "wrong"); !errors.Is(err, domain.ErrLinkRefused) {
		t.Fatalf("retract hidden: %v", err)
	}
	for _, id := range []string{"lnk_cand", "lnk_again"} {
		if err := w.RetractLink(ctx, "", id, "operator:ana", "wrong"); err != nil {
			t.Fatal(err)
		}
	}
	if len(obs.retracted) != 0 {
		t.Fatalf("a candidate or idempotent retraction was observed: %+v", obs.retracted)
	}
	// ENG-3149 (ADR-0185 D4 safeguard 5): the candidate's retraction is heard
	// as a candidate retraction, which a study may have read.
	if len(obs.candidates) != 1 || len(obs.candidates[0]) != 1 || obs.candidates[0][0].ID != "lnk_cand" {
		t.Fatalf("candidate retractions %+v", obs.candidates)
	}
	if err := w.RetractLink(ctx, "", "lnk_conf", "operator:ana", "wrong"); err != nil {
		t.Fatal(err)
	}
	n, err := w.RetractLinksByProducer(ctx, "ns1", "pass-7", "operator:ana")
	if err != nil || n != 3 {
		t.Fatalf("by producer: n=%d err=%v", n, err)
	}
	if len(obs.retracted) != 2 || len(obs.retracted[0]) != 1 || obs.retracted[0][0].ID != "lnk_conf" ||
		len(obs.retracted[1]) != 2 || obs.retracted[1][0].ID != "p1" || obs.retracted[1][1].ID != "p3" {
		t.Fatalf("observed %+v", obs.retracted)
	}
	if len(obs.candidates) != 2 || len(obs.candidates[1]) != 1 || obs.candidates[1][0].ID != "p2" {
		t.Fatalf("candidate retractions by producer %+v", obs.candidates)
	}
	if obs.retractNS[0] != "default" || obs.retractNS[1] != "ns1" {
		t.Fatalf("namespaces %v", obs.retractNS)
	}
	if len(store.retracted) != 0 || len(obs.links) != 0 {
		t.Fatalf("the returning writer was bypassed (%v) or a confirmation was reported (%v)", store.retracted, obs.links)
	}
	rw.err = errors.New("db down")
	if err := w.RetractLink(ctx, "", "lnk_conf", "operator:ana", "wrong"); err == nil {
		t.Fatal("a failed retraction succeeded")
	}
	if _, err := w.RetractLinksByProducer(ctx, "", "pass-7", "operator:ana"); err == nil {
		t.Fatal("a failed revoke succeeded")
	}
	if len(obs.retracted) != 2 {
		t.Fatalf("a failed retraction was observed: %+v", obs.retracted)
	}
}

// ENG-2419: every durable confirmation — a row or a whole pair — reaches the
// link observer (the characteristic evaluator re-judges from it); a refused
// confirmation reaches nobody. The namespace is the store's default when the
// caller named none.
func TestLinkWriteSource_ConfirmationsReachTheLinkObserver(t *testing.T) {
	obs := &recordingLinkObserver{}
	review := &fakeLinkReview{readable: map[string]bool{"lnk_visible": true},
		pairs: []domain.LinkPair{pairOf("entity:a/1", "entity:b/2", []string{"c1", "c2"}, nil)}}
	w := linkWriteSource{links: &fakeLinkStore{}, review: review, pairs: &fakePairWriter{}, observer: obs}
	ctx := context.Background()

	if _, err := w.ConfirmLink(ctx, "", "lnk_hidden", "operator:ana"); !errors.Is(err, domain.ErrLinkRefused) {
		t.Fatalf("confirm hidden: %v", err)
	}
	if len(obs.links) != 0 {
		t.Fatalf("a refused confirmation was observed: %+v", obs.links)
	}
	if _, err := w.ConfirmLink(ctx, "", "lnk_visible", "operator:ana"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ConfirmLinkPair(ctx, operator.LinkPairKey{Family: domain.LinkFamilyIdentity,
		FromRef: "entity:a/1", ToRef: "entity:b/2", Relation: domain.RelationSameAs}, "operator:ana"); err != nil {
		t.Fatal(err)
	}
	if len(obs.links) != 2 || len(obs.links[0]) != 1 || obs.links[0][0].ID != "lnk_conf" || len(obs.links[1]) != 2 {
		t.Fatalf("observed %+v", obs.links)
	}
	if obs.namespaces[0] != "default" || obs.namespaces[1] != "default" {
		t.Fatalf("namespaces %v, want default", obs.namespaces)
	}
}

// The lane the kernel builds fans the registered observers out and skips nil.
func TestSubstrateLinkReview_FansOutObservers(t *testing.T) {
	a, b := &recordingLinkObserver{}, &recordingLinkObserver{}
	s := &Substrate{}
	w, ok := s.LinkReview(nil, a, b).(linkWriteSource)
	if !ok || w.observer == nil {
		t.Fatalf("observers not bound: %+v", w)
	}
	w.observer.LinksConfirmed(context.Background(), "ns", []domain.Link{{ID: "l"}})
	if len(a.links) != 1 || len(b.links) != 1 {
		t.Fatalf("fan-out missed an observer: a=%v b=%v", a.links, b.links)
	}
	if w, _ := s.LinkReview().(linkWriteSource); w.observer != nil {
		t.Fatalf("no observers must leave the lane without one")
	}
	if w, _ := s.LinkReview(nil).(linkWriteSource); w.observer != nil {
		t.Fatalf("a nil observer must leave the lane without one")
	}
}
