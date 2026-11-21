package domain

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// Package provenance on ontology declarations (ADR-0172 D11, ENG-2559).
//
// A package is a signed configuration bundle (ADR-0172 D1); the package manager
// that reads, verifies and installs it is premium. Core's part is the
// provenance: a declarations version installed from a package records the
// package's `id@version`, and the reads below tell the package manager which
// kinds and relations in force came from which package version. The
// declarations table is append-only, so removing a package never removes or
// rewrites a row and its provenance stays (ADR-0172 D3).

// PackRef names one version of a package: "<id>@<version>" (ADR-0172 D2). The
// zero value means "not from a package".
type PackRef struct {
	ID      string
	Version string
}

// ErrInvalidPackRef refuses a malformed package reference.
var ErrInvalidPackRef = errors.New("invalid package reference")

// The shapes the ontology_declarations.pack check (migration 0089) accepts.
var (
	packIDPattern      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)
	packVersionPattern = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+_-]{0,63}$`)
)

// ParsePackRef parses "<id>@<version>". The id is lower-case letters, digits,
// '.', '_' and '-'; the version letters, digits, '.', '+', '_' and '-'. Both
// are required.
func ParsePackRef(s string) (PackRef, error) {
	at := -1
	for i := 0; i < len(s); i++ {
		if s[i] == '@' {
			if at >= 0 {
				return PackRef{}, fmt.Errorf("%w %q: more than one '@'", ErrInvalidPackRef, s)
			}
			at = i
		}
	}
	if at < 0 {
		return PackRef{}, fmt.Errorf("%w %q: want <id>@<version>", ErrInvalidPackRef, s)
	}
	p := PackRef{ID: s[:at], Version: s[at+1:]}
	if err := p.Validate(); err != nil {
		return PackRef{}, err
	}
	return p, nil
}

// Validate reports whether p is a well-formed, non-zero reference.
func (p PackRef) Validate() error {
	if !packIDPattern.MatchString(p.ID) {
		return fmt.Errorf("%w: package id %q (lower-case letters, digits, '.', '_', '-'; at most 128)", ErrInvalidPackRef, p.ID)
	}
	if !packVersionPattern.MatchString(p.Version) {
		return fmt.Errorf("%w: package version %q (letters, digits, '.', '+', '_', '-'; at most 64)", ErrInvalidPackRef, p.Version)
	}
	return nil
}

// IsZero reports "not from a package".
func (p PackRef) IsZero() bool { return p.ID == "" && p.Version == "" }

// String is "<id>@<version>", or "" for the zero value.
func (p PackRef) String() string {
	if p.IsZero() {
		return ""
	}
	return p.ID + "@" + p.Version
}

// Declaration subjects a DeclarationProvenance names.
const (
	DeclarationKind     = "kind"
	DeclarationRelation = "relation"
)

// DeclarationProvenance says where one spec in force in a namespace came from:
// the declarations version that last declared it, its author and, when it was
// installed from a package, the package version.
type DeclarationProvenance struct {
	// Subject is DeclarationKind or DeclarationRelation; Name the kind or verb.
	Subject string
	Name    string
	// Namespace is where the declaring row was written: the namespace itself,
	// or OntologyBaseNamespace for a boot declaration it has not replaced.
	Namespace string
	// Version is the ontology_declarations version that last declared it.
	Version int64
	// Author is "boot" for a base row, otherwise the operator or approver.
	Author string
	// Pack is the package version it was installed from; zero when none.
	Pack       PackRef
	DeclaredAt time.Time
}

// PackageDeclarationVersion is one declarations version a package installed.
type PackageDeclarationVersion struct {
	Namespace  string
	Version    int64
	Pack       PackRef
	Author     string
	Doc        OntologyDoc
	DeclaredAt time.Time
}

// OntologyPackages is the live ontology as the premium package manager reaches
// it through KernelServices (ADR-0172 D3, D11). ApplyFromPackage is Apply with
// the change's package provenance recorded on the declarations version it
// writes: the same classification, breaking refusal, validation and swap.
// Who may install is the caller's decision to enforce (the package manager's
// person approval, ADR-0172 D3); core records what was installed.
type OntologyPackages interface {
	ApplyFromPackage(ctx context.Context, namespace string, change OntologyDoc, author string, pack PackRef, dryRun bool) (OntologyApplyResult, error)
	// Provenance lists every kind and relation in force in namespace with the
	// version, author and package that declared it, kinds first, each sorted
	// by name.
	Provenance(namespace string) []DeclarationProvenance
	// PackageVersions lists, in version order, every declarations version
	// installed from package id (any version of it) in any namespace — kept
	// after the package is removed.
	PackageVersions(packageID string) []PackageDeclarationVersion
}
