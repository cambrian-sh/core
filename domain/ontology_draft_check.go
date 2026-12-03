package domain

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Draft checks (ENG-3462): evidence a plugin records on an agent-drafted
// ontology change before it reaches its approver. The kernel never reads a
// source, so it cannot tell whether a drafted relation join returns rows; the
// plugin that owns the source read port can. A check runs once, when the
// draft is first recorded, as the proposing agent; its findings are stored
// with the draft, summarised in the approval's preview and shown in full by
// InspectDraft. A check is advisory: it never refuses, changes or blocks a
// draft — a check that cannot run says why in a finding.

// OntologyDraftCheck inspects a drafted change for its approver. Name names
// the check ("source_join"). Check returns one finding per subject it looked
// at (none when the change holds nothing it checks). It must honour ctx's
// deadline, must be deterministic for the same change and the same data, and
// reports a failure to run as a finding with Refusal set, never as a panic.
type OntologyDraftCheck interface {
	Name() string
	Check(ctx context.Context, namespace string, change OntologyDoc, proposer PrincipalRef) []OntologyDraftFinding
}

// OntologyDraftFinding is one recorded result of a draft check.
type OntologyDraftFinding struct {
	// Check is the check's name; Subject what it looked at ("relation
	// placed_by").
	Check   string `json:"check"`
	Subject string `json:"subject"`
	// Summary is the one line the approver reads first.
	Summary string `json:"summary"`
	// Refusal says why the check could not run ("" = it ran).
	Refusal string `json:"refusal,omitempty"`
	// Detail is the check's own record (counts, limits), kept as given.
	Detail json.RawMessage `json:"detail,omitempty"`
}

// maxDraftFindingSummary bounds a finding's summary in the approval preview.
const maxDraftFindingSummary = 300

// Line is the finding as one bounded line: subject, then the summary or the
// refusal.
func (f OntologyDraftFinding) Line() string {
	text := f.Summary
	if f.Refusal != "" {
		text = "not checked: " + f.Refusal
	}
	out := strings.TrimSpace(f.Subject + ": " + text)
	if r := []rune(out); len(r) > maxDraftFindingSummary {
		out = string(r[:maxDraftFindingSummary-1]) + "…"
	}
	return out
}

// RunOntologyDraftChecks runs every check over change as proposer and returns
// their findings in check order. A panicking check becomes a finding with a
// refusal; nothing a check does refuses the draft.
func RunOntologyDraftChecks(ctx context.Context, checks []OntologyDraftCheck, namespace string, change OntologyDoc,
	proposer PrincipalRef) []OntologyDraftFinding {
	var out []OntologyDraftFinding
	for _, c := range checks {
		if c == nil {
			continue
		}
		out = append(out, runOneDraftCheck(ctx, c, namespace, change, proposer)...)
	}
	return out
}

func runOneDraftCheck(ctx context.Context, c OntologyDraftCheck, namespace string, change OntologyDoc,
	proposer PrincipalRef) (out []OntologyDraftFinding) {
	defer func() {
		if r := recover(); r != nil {
			out = []OntologyDraftFinding{{Check: c.Name(), Subject: "draft", Refusal: fmt.Sprintf("the check failed: %v", r)}}
		}
	}()
	fs := c.Check(WithPrincipal(ctx, proposer), namespace, change, proposer)
	for i := range fs {
		if fs[i].Check == "" {
			fs[i].Check = c.Name()
		}
	}
	return fs
}
