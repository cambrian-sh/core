package domain

import (
	"fmt"
	"regexp"
	"strings"
)

// Source bindings (ADR-0180 D1, D8; owner decision 2026-11-26 on ENG-2944,
// option a). Bulk data can stay at its source — a warehouse or lakehouse
// table, a historian's tags, a business application's model — and still have
// its meaning in the ontology: a property declares where its values are read
// (SourceBinding) and a relation declares the join keys that connect the
// source tables of its two ends (SourceJoin). Both are declarations like any
// other: an agent drafts them, a person approves the draft (ADR-0149 D2), and
// only then do study reads rely on them. The kernel validates their shape and
// never reads a source; the premium read port does, and refuses a read that
// names a column, tag or join no approved binding declares.

// SourceBinding says where a property's values are read at a source.
type SourceBinding struct {
	// Source is the read port's source id.
	Source string `json:"source"`
	// Table names the table (warehouse, lakehouse, business app) or Tag the
	// historian tag; exactly one is set.
	Table string `json:"table,omitempty"`
	Tag   string `json:"tag,omitempty"`
	// Column is the table column holding the value (required with Table;
	// with Tag "" means the historian's value column).
	Column string `json:"column,omitempty"`
	// Unit is the unit of the source's values ("" = the value is not a
	// quantity, or the source states none).
	Unit string `json:"unit,omitempty"`
}

// SourceJoinKey is one equality of a join: a column of the relation's from
// end table equals a column of its to end table.
type SourceJoinKey struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// SourceJoin is a relation's approved join at a source: the tables of its
// from and to ends and the keys that connect them.
type SourceJoin struct {
	Source    string          `json:"source"`
	FromTable string          `json:"from_table"`
	ToTable   string          `json:"to_table"`
	On        []SourceJoinKey `json:"on"`
}

// sourceIdentRe is a plain, optionally qualified identifier ("a", "s.t",
// "c.s.t"): the shape the read port accepts for tables and columns.
var sourceIdentRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_$]*(\.[A-Za-z_][A-Za-z0-9_$]*){0,2}$`)

func validateSourceBinding(kind, pred string, b *SourceBinding) error {
	if b == nil {
		return nil
	}
	where := fmt.Sprintf("kind registry: %s/%s: source binding", kind, pred)
	switch {
	case strings.TrimSpace(b.Source) == "":
		return fmt.Errorf("%s names no source", where)
	case (b.Table == "") == (b.Tag == ""):
		return fmt.Errorf("%s names a table or a tag, exactly one", where)
	case b.Table != "" && !sourceIdentRe.MatchString(b.Table):
		return fmt.Errorf("%s: table %q is not a plain identifier", where, b.Table)
	case b.Table != "" && b.Column == "":
		return fmt.Errorf("%s: a table binding names its column", where)
	case b.Column != "" && (!sourceIdentRe.MatchString(b.Column) || strings.Contains(b.Column, ".")):
		return fmt.Errorf("%s: column %q is not a plain identifier", where, b.Column)
	case b.Tag != "" && strings.TrimSpace(b.Tag) != b.Tag:
		return fmt.Errorf("%s: tag %q has surrounding spaces", where, b.Tag)
	}
	return nil
}

func validateSourceJoin(verb string, j *SourceJoin) error {
	if j == nil {
		return nil
	}
	where := fmt.Sprintf("relation registry: verb %q: source join", verb)
	switch {
	case strings.TrimSpace(j.Source) == "":
		return fmt.Errorf("%s names no source", where)
	case !sourceIdentRe.MatchString(j.FromTable) || !sourceIdentRe.MatchString(j.ToTable):
		return fmt.Errorf("%s: tables %q and %q must be plain identifiers", where, j.FromTable, j.ToTable)
	case len(j.On) == 0:
		return fmt.Errorf("%s names no join keys", where)
	}
	for _, k := range j.On {
		for _, c := range []string{k.From, k.To} {
			if !sourceIdentRe.MatchString(c) || strings.Contains(c, ".") {
				return fmt.Errorf("%s: key column %q is not a plain identifier", where, c)
			}
		}
	}
	return nil
}

func bindingKey(b *SourceBinding) string {
	if b == nil {
		return "none"
	}
	return fmt.Sprintf("%s:%s%s.%s[%s]", b.Source, b.Table, b.Tag, b.Column, b.Unit)
}

func joinKey(j *SourceJoin) string {
	if j == nil {
		return "none"
	}
	keys := make([]string, len(j.On))
	for i, k := range j.On {
		keys[i] = k.From + "=" + k.To
	}
	return fmt.Sprintf("%s:%s->%s(%s)", j.Source, j.FromTable, j.ToTable, strings.Join(keys, ","))
}

// SourceBindings lists the property bindings of a snapshot's declarations:
// "kind.property" → binding.
func (d OntologyDoc) SourceBindings() map[string]SourceBinding {
	out := map[string]SourceBinding{}
	for _, k := range d.Kinds {
		for p, v := range k.Predicates {
			if v.Source != nil {
				out[k.Kind+"."+p] = *v.Source
			}
		}
	}
	return out
}

// SourceJoins lists the relations' declared source joins: verb → join.
func (d OntologyDoc) SourceJoins() map[string]SourceJoin {
	out := map[string]SourceJoin{}
	for _, r := range d.Relations {
		if r.Join != nil {
			out[r.Name] = *r.Join
		}
	}
	return out
}
