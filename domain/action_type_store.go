package domain

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// The store of declared action types (ADR-0169 D1, D13; owner decision
// 2026-11-22 on ENG-2609, option a): a core table, per namespace, versioned
// and immutable per version. Every declaration is saved through
// ActionType.Validate; declaring a version again with the same body changes
// nothing, with a different body it is refused. Premium's executor reads
// declarations through this port (KernelServices.ActionTypes); the package
// installer declares a package's action types with their pack@version, as it
// installs ontology declarations (ADR-0172 D11).

// ErrActionTypeNotDeclared: no declaration under that (namespace, key).
var ErrActionTypeNotDeclared = errors.New("action type not declared")

// ErrActionTypeVersionChanged: the version is already declared with a
// different body. A declared version never changes; a change is a new version.
var ErrActionTypeVersionChanged = errors.New("action type version already declared with a different body")

// ActionTypeDeclaration is one stored version with its provenance.
type ActionTypeDeclaration struct {
	Namespace string
	Type      ActionType
	// Author is the operator, approver or installer that declared it.
	Author string
	// Pack is the package version it was installed from; zero when none.
	Pack       PackRef
	DeclaredAt time.Time
}

// ActionTypeStore keeps declared action types.
type ActionTypeStore interface {
	// DeclareActionType validates t and stores it under namespace with its
	// author and package provenance (zero pack: not from a package). It
	// returns the stored declaration and whether this call wrote it: the same
	// body again is a no-op (false, keeping the first author and pack); a
	// different body under a declared version is ErrActionTypeVersionChanged.
	DeclareActionType(ctx context.Context, namespace string, t ActionType, author string, pack PackRef) (ActionTypeDeclaration, bool, error)
	// LoadActionType reads one declaration by key "<id>@<version>";
	// ErrActionTypeNotDeclared when there is none.
	LoadActionType(ctx context.Context, namespace, key string) (ActionType, error)
	// ListActionTypes lists namespace's declarations, by id then version.
	ListActionTypes(ctx context.Context, namespace string) ([]ActionTypeDeclaration, error)
	// PackageActionTypes lists every declaration installed from package id
	// (any version of it) in any namespace, by namespace, id and version —
	// kept after the package is removed.
	PackageActionTypes(ctx context.Context, packageID string) ([]ActionTypeDeclaration, error)
}

// ParseActionTypeKey splits "<id>@<version>" (ActionType.Key's form).
func ParseActionTypeKey(key string) (id string, version int, err error) {
	at := strings.LastIndexByte(key, '@')
	if at <= 0 || at == len(key)-1 {
		return "", 0, fmt.Errorf("%w: key %q: want <id>@<version>", ErrActionTypeInvalid, key)
	}
	v, err := strconv.Atoi(key[at+1:])
	if err != nil || v <= 0 {
		return "", 0, fmt.Errorf("%w: key %q: the version is a positive integer", ErrActionTypeInvalid, key)
	}
	return key[:at], v, nil
}

// CanonicalJSON is the declaration's body as stored and compared: its JSON
// with every parameter schema compacted, so whitespace in a schema is not a
// different body. Struct field order makes the rest deterministic.
func (a ActionType) CanonicalJSON() ([]byte, error) {
	c := a
	c.Operations = make([]ActionOperation, len(a.Operations))
	for i, op := range a.Operations {
		c.Operations[i] = op
		if len(op.ParameterSchema) > 0 {
			var b bytes.Buffer
			if err := json.Compact(&b, op.ParameterSchema); err != nil {
				return nil, fmt.Errorf("%w: operations[%d].parameter_schema: %v", ErrActionTypeInvalid, i, err)
			}
			c.Operations[i].ParameterSchema = json.RawMessage(b.Bytes())
		}
	}
	return json.Marshal(c)
}

// BodyHash is the hex SHA-256 of CanonicalJSON.
func (a ActionType) BodyHash() (string, error) {
	b, err := a.CanonicalJSON()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}
