package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/providers"
)

const ownBase = "https://llm.acme.example/v1"

func TestOwnProviderKey_IsTheTenantsCredentialAndNoOther(t *testing.T) {
	b, registered := bindingWith(t, map[string]*time.Time{"ACME_LLM_KEY": nil})
	put := func(id credential.Identity, value string, urls []string) {
		t.Helper()
		var allowed *[]string
		if urls != nil {
			allowed = &urls
		}
		if _, err := b.engine.PutInline(context.Background(), id, value, nil, allowed, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, scope := range []string{"user", "agent"} {
		put(credential.Identity{TenantID: "t", Scope: scope, ScopeID: "u", Name: "ONLY_THEIRS"}, "theirs", nil)
		put(credential.Identity{TenantID: "t", Scope: scope, ScopeID: "u", Name: "ACME_LLM_KEY"}, "theirs", nil)
	}
	put(credential.Identity{TenantID: "other", Scope: "tenant", Name: "ANOTHER_TENANTS"}, "theirs", nil)
	put(credential.Identity{TenantID: "t", Scope: "tenant", Name: "HERE"}, "here-value", []string{ownBase})
	put(credential.Identity{TenantID: "t", Scope: "tenant", Name: "ELSEWHERE"}, "elsewhere-value", []string{"https://api.other.example"})
	t.Setenv("OPENAI_API_KEY", "the-operators")

	for name, want := range map[string]string{
		"ACME_LLM_KEY": "ACME_LLM_KEY-value", "HERE": "here-value",
		"ONLY_THEIRS": "", "ANOTHER_TENANTS": "", "OPENAI_API_KEY": "", "ELSEWHERE": "",
	} {
		res, err := b.ownProvider("t", name, ownBase)(runCtx())
		if want != "" {
			if err != nil || res.Value != want || res.Scope != "tenant" {
				t.Errorf("%s: %q of %q, %v", name, res.Value, res.Scope, err)
			}
			continue
		}
		if res.Value != "" || !errors.Is(err, providers.ErrOwnProviderKey) {
			t.Errorf("%s: %q, %v, want ErrOwnProviderKey", name, res.Value, err)
		} else if strings.Contains(err.Error(), "value") || !strings.Contains(err.Error(), name) && name != "ELSEWHERE" {
			t.Errorf("%s: the reason is %q", name, err)
		}
	}
	if got := strings.Join(*registered, " "); !strings.Contains(got, "t:ACME_LLM_KEY-value") || !strings.Contains(got, "t:here-value") {
		t.Errorf("masked %q", got)
	}
}

func TestOwnProviderKey_AReplacedKeyIsUsedByTheNextCall(t *testing.T) {
	b, _ := bindingWith(t, map[string]*time.Time{"K": nil})
	src := b.ownProvider("t", "K", ownBase)
	if _, err := src(runCtx()); err != nil {
		t.Fatal(err)
	}
	if _, err := b.engine.PutInline(context.Background(), credential.Identity{TenantID: "t", Scope: "tenant", Name: "K"}, "second", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if res, err := src(runCtx()); err != nil || res.Value != "second" {
		t.Errorf("%q, %v", res.Value, err)
	}
}
