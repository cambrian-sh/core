package postgres

import (
	"strconv"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// Typed-row identity as stored (ADR-0147 D17, ENG-2475). A typed row's
// identity used to be one packed string, source_ref = `<base>@r<mapping
// revision>#<source revision>`, stored in the row, again in its unique index
// and again in the retirement tables. Since migrations 0079/0080 the store
// keeps only its parts — base_ref, mapping_revision, source_revision_key (a
// digest source revision as 32 bytes) and source_revision (a non-digest one as
// text) — split by domain.SplitTypedRowRef on the way in and rendered back by
// domain.TypedRowIdentity.SourceRef on the way out, so every external form
// (proto fields, tool output, citations, retirement calls) is unchanged.
//
// The SQL forms of the parts (non-NULL, so equality is an index probe) are
// objects.IdentityRevision / IdentityKey / IdentityRevisionText; this file
// holds the Go side that binds them.

// identityArgs is one typed row's identity as insert parameters: NULL for an
// absent part, as the typed-row columns store it.
type identityArgs struct {
	id   domain.TypedRowIdentity
	base string
	rev  *int32
	key  []byte
	text *string
}

func identityArgsOf(ref string) identityArgs {
	id := domain.SplitTypedRowRef(ref)
	a := identityArgs{id: id, base: id.BaseRef, key: id.SourceRevisionKey}
	if id.MappingRevision > 0 {
		r := int32(id.MappingRevision) //nolint:gosec // ParseRevisionQualifiedRef admits at most 9 digits
		a.rev = &r
	}
	if id.SourceRevisionText != "" {
		t := id.SourceRevisionText
		a.text = &t
	}
	return a
}

// revKey, keyKey and textKey are the identity's parts in their non-NULL form
// (objects.IdentityRevision / IdentityKey / IdentityRevisionText).
func (a identityArgs) revKey() int32 { return int32(a.id.MappingRevision) } //nolint:gosec // see identityArgsOf
func (a identityArgs) keyKey() []byte {
	if a.key == nil {
		return []byte{}
	}
	return a.key
}
func (a identityArgs) textKey() string { return a.id.SourceRevisionText }

// identityEquals renders "the typed row aliased alias has the identity bound
// to $first (base), $first+1 (revision), $first+2 (key), $first+3 (text)" in
// the non-NULL forms. base_ref <> ” lets the planner use the partial unique
// identity index whatever the bound value.
func identityEquals(alias string, first int) string {
	col := func(c string) string {
		if alias == "" {
			return c
		}
		return alias + "." + c
	}
	p := func(i int) string { return "$" + strconv.Itoa(first+i) }
	return col("base_ref") + " <> '' AND " + col("base_ref") + " = " + p(0) + "::text" +
		" AND " + objects.IdentityRevision(alias) + " = " + p(1) + "::int" +
		" AND " + objects.IdentityKey(alias) + " = " + p(2) + "::bytea" +
		" AND " + objects.IdentityRevisionText(alias) + " = " + p(3) + "::text"
}

// identityKeys are a set of identities as parallel arrays, the non-NULL form
// the retirement tables store and a query unnests as i(base, rev, key, txt).
type identityKeys struct {
	refs  []string
	bases []string
	revs  []int32
	keys  [][]byte
	texts []string
}

func identityKeysOf(refs []string) identityKeys {
	k := identityKeys{refs: refs}
	for _, ref := range refs {
		a := identityArgsOf(ref)
		k.bases = append(k.bases, a.base)
		k.revs = append(k.revs, a.revKey())
		k.keys = append(k.keys, a.keyKey())
		k.texts = append(k.texts, a.textKey())
	}
	return k
}

// identityMatchesKeys renders "the typed row aliased a has the identity of the
// unnested row aliased i(base, rev, key, txt)".
func identityMatchesKeys(a, i string) string {
	return a + ".base_ref <> '' AND " + a + ".base_ref = " + i + ".base" +
		" AND " + objects.IdentityRevision(a) + " = " + i + ".rev" +
		" AND " + objects.IdentityKey(a) + " = " + i + ".key" +
		" AND " + objects.IdentityRevisionText(a) + " = " + i + ".txt"
}

// retirementIdentity renders a retirement-table row's identity back to its
// external string: the columns are the non-NULL form, so an empty key or
// text means none.
func retirementIdentity(base string, rev int32, key []byte, text string) string {
	var r *int32
	if rev > 0 {
		r = &rev
	}
	var t *string
	if text != "" {
		t = &text
	}
	return domain.TypedRowIdentityOf(base, r, key, t).SourceRef()
}
