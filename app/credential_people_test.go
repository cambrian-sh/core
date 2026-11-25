package app

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/mcp"
	"github.com/cambrian-sh/core/internal/storage"
)

type gonePeople struct{ gone string }

func (g gonePeople) PersonActive(_ context.Context, id string) (bool, error) {
	return id != g.gone, nil
}

// ADR-0142 D18 (ENG-2918): the credential provider gets the approval hub's
// people source — the plugin-declared one behind its fail-closed indirection,
// else AllPeopleActive — at construction.
func TestCredentialServices_CarryTheHubsPeopleSource(t *testing.T) {
	store, err := storage.OpenConfigStore(filepath.Join(t.TempDir(), "config.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	build := func(src ApprovalPeopleSource) CredentialServices {
		t.Helper()
		var got CredentialServices
		factory := func(svc CredentialServices) (domain.CredentialSource, error) {
			got = svc
			return &fakeAccounts{}, nil
		}
		if _, err := buildCredentialSource(factory, &config.Config{}, store, func() *mcpRuntime { return &mcpRuntime{} },
			func() *mcp.Connector { return nil }, &credentialSeams{people: approvalPeopleSource(src)}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	ctx := context.Background()
	if ok, _ := build(nil).People.PersonActive(ctx, "anyone"); !ok {
		t.Fatal("plain OSS core: everyone is active")
	}
	declared := build(func() domain.ApprovalPeople { return gonePeople{gone: "carl"} })
	if ok, _ := declared.People.PersonActive(ctx, "carl"); ok {
		t.Fatal("the declared source says carl left")
	}
	if ok, _ := declared.People.PersonActive(ctx, "alice"); !ok {
		t.Fatal("the declared source says alice is active")
	}
	notReady := build(func() domain.ApprovalPeople { return nil })
	if ok, _ := notReady.People.PersonActive(ctx, "alice"); ok {
		t.Fatal("a declared source not ready yet answers not active (fail closed)")
	}
}
