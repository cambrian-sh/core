package domain

import (
	"context"
	"sort"
	"strings"
)

// What a session consumed, by connected source (ENG-2651, owner decision
// 2026-11-22, option a on ENG-2644).
//
// The trust rule for an agent's proposed action (premium actions, ADR-0169 D8,
// ENG-2627) needs the names of the connected sources behind everything the
// agent read: ingested content counts as trusted only when every source it came
// from is a declared system of record. The kernel is the only party that knows
// what it handed a session — taking the list from the agent would let it
// declare its own inputs trusted — so the provenance tracker (rule_of_two.go)
// records, per session, the source name of every item the kernel hands out:
// memory recalls, company records and objects (the company_records kernel
// tool), and tool results. SessionContentReader is the port a plugin reads it
// through (app.KernelServices.SessionContent).
//
// A source name is the evidence's source id ("ingress:odoo-sale-order"): the
// value the ontology change outbox stores as logical_source and pipeline
// triggers match. Content whose source the kernel cannot name is recorded as
// unnamed for its class, never dropped (fail closed).

// ConsumedSource is one connected source a session consumed content of, under
// the content's class.
type ConsumedSource struct {
	Class SourceClass
	Name  string
}

// SessionContent is what one session has consumed.
type SessionContent struct {
	// Tracked is false when the kernel tracks nothing for this call: no
	// session identity on it, or provenance tracking off. A reader must then
	// treat the provenance as unknown.
	Tracked bool
	// Classes are every source class consumed, in AllSourceClasses order.
	Classes []SourceClass
	// Sources are the named sources, sorted by class then name.
	Sources []ConsumedSource
	// Unnamed are the classes some of whose content had no nameable source.
	Unnamed []SourceClass
}

// SourcesOf returns the distinct source names consumed under class and whether
// some content of that class had no nameable source.
func (c SessionContent) SourcesOf(class SourceClass) (names []string, unnamed bool) {
	for _, s := range c.Sources {
		if s.Class == class {
			names = append(names, s.Name)
		}
	}
	for _, u := range c.Unnamed {
		if u == class {
			unnamed = true
		}
	}
	return names, unnamed
}

// SessionContentReader reads what the calling session has consumed. The
// session is the kernel-resolved taint scope on ctx (WithTaintScope, set by the
// transport from the lease binding), never a request field.
type SessionContentReader interface {
	SessionContent(ctx context.Context) SessionContent
}

// UntrackedSessionContent is the reader when provenance tracking is off: every
// answer is untracked.
type UntrackedSessionContent struct{}

// SessionContent implements SessionContentReader.
func (UntrackedSessionContent) SessionContent(context.Context) SessionContent {
	return SessionContent{}
}

func sessionContentOf(t *ProvenanceTracker, scope TaintScope) SessionContent {
	if t == nil || scope.IsZero() {
		return SessionContent{}
	}
	st := t.State(scope)
	return SessionContent{Tracked: true, Classes: st.Sources, Sources: st.Named, Unnamed: st.Unnamed}
}

func sortConsumedSources(s []ConsumedSource) {
	order := map[SourceClass]int{}
	for i, c := range AllSourceClasses {
		order[c] = i
	}
	sort.Slice(s, func(i, j int) bool {
		if s[i].Class != s[j].Class {
			return order[s[i].Class] < order[s[j].Class]
		}
		return s[i].Name < s[j].Name
	})
}

// SourceNameOfWriter is the connected-source name of a memory writer id: a
// source principal's writer id "source:<connector>:<id>" names the source
// "<connector>:<id>" (the evidence source id form, EvidenceSourcePrincipal's
// inverse). Any other writer (an agent, the kernel) is not a connected source:
// "".
func SourceNameOfWriter(writerID string) string {
	name, ok := strings.CutPrefix(strings.TrimSpace(writerID), string(PrincipalSourceKind)+":")
	if !ok {
		return ""
	}
	return name
}

// RecordSourceName is the connected-source name of a recalled memory record,
// from the provenance:source stamp the enforcing writer put on it ("" when the
// writer was not a source principal or the record carries no stamp).
func RecordSourceName(tags []string) string {
	for _, t := range tags {
		if v, ok := strings.CutPrefix(t, ProvenanceSourceTagPrefix); ok {
			return SourceNameOfWriter(v)
		}
	}
	return ""
}

// ── per-call source reports from a kernel tool ─────────────────────────────

// ContentSourceReport collects, for one kernel tool call, the connected sources
// of the content the tool handed back. The tool executor puts one on the call's
// context (WithContentSourceReport); a tool reports through
// ReportContentSources. A tool that reports nothing leaves its content unnamed.
type ContentSourceReport struct {
	reported bool
	names    map[string]bool
	unnamed  bool
}

type contentSourceReportKey struct{}

// WithContentSourceReport returns ctx carrying a fresh report and the report.
func WithContentSourceReport(ctx context.Context) (context.Context, *ContentSourceReport) {
	r := &ContentSourceReport{names: map[string]bool{}}
	return context.WithValue(ctx, contentSourceReportKey{}, r), r
}

// ReportContentSources adds the source names of content handed back on this
// call; an empty name means "a piece whose source is unknown". unnamed adds
// content with no nameable source. Calling it with nothing says the answer
// carried no sourced content. A no-op when ctx carries no report.
func ReportContentSources(ctx context.Context, unnamed bool, names ...string) {
	r, _ := ctx.Value(contentSourceReportKey{}).(*ContentSourceReport)
	if r == nil {
		return
	}
	r.reported = true
	r.unnamed = r.unnamed || unnamed
	for _, n := range names {
		if n = strings.TrimSpace(n); n == "" {
			r.unnamed = true
		} else {
			r.names[n] = true
		}
	}
}

// Consumption is the report as the tracker records it under class: unnamed
// when the tool reported nothing at all.
func (r *ContentSourceReport) Consumption(class SourceClass, tags []string) Consumption {
	c := Consumption{Class: class, SensitiveTags: tags}
	if r == nil || !r.reported {
		c.Unnamed = class != ""
		return c
	}
	for n := range r.names {
		c.Sources = append(c.Sources, n)
	}
	sort.Strings(c.Sources)
	c.Unnamed = r.unnamed
	return c
}
