package stored

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/codeauthor"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

type fakeReader struct {
	defs []store.ActiveCodeDef
	err  error
}

func (f fakeReader) EachActiveCodeDef(_ context.Context, fn func(store.ActiveCodeDef) error) error {
	for _, d := range f.defs {
		if err := fn(d); err != nil {
			return err
		}
	}
	return f.err
}

func TestRead_ListsWhatNoOperatorVouchesFor(t *testing.T) {
	def := func(family, name, author, body string) store.ActiveCodeDef {
		return store.ActiveCodeDef{Family: family, TenantID: "acme", Name: name, DefID: "d-" + name, Version: 3,
			Definition: json.RawMessage(body), Author: author}
	}
	const agent = `{"code_body":"SECRETBODY"}`
	r := fakeReader{defs: []store.ActiveCodeDef{
		def("agent", "admin", store.CodeAuthorAdmin, agent),
		def("agent", "legacy", "operator", agent),
		def("agent", "tenant-op", store.CodeAuthorTenantOperator, agent),
		def("agent", "member", store.CodeAuthorMember, agent),
		def("agent", "old", "", agent),
		def("agent", "kept", store.CodeAuthorUnknown, agent),
		def("agent", "mentions-it", "", `{"system_prompt":"set \"code_body\" to ..."}`),
		def("team", "run", store.CodeAuthorRun, `{"local":{"agents":{"a":{"model":"m"},"b":{"code_body":"x"}}}}`),
		def("team", "no-code", store.CodeAuthorRun, `{"local":{"agents":{"a":{"model":"m"}}}}`),
		def("hook", "hook", store.CodeAuthorMember, `{"body":{"kind":"code-js","code":"x"}}`),
		def("hook", "http-hook", store.CodeAuthorMember, `{"body":{"kind":"http"},"description":"was code-js"}`),
	}}
	names := func(v codeauthor.Value) (out []string) {
		rep, err := Read(context.Background(), r, v)
		if err != nil {
			t.Fatal(err)
		}
		if rep.Total != 8 {
			t.Errorf("%s: total = %d, want 8", v, rep.Total)
		}
		b, _ := json.Marshal(rep)
		if strings.Contains(string(b), "SECRETBODY") {
			t.Errorf("the report carries code: %s", b)
		}
		for _, d := range rep.Unvouched {
			out = append(out, d.Family+" "+d.Name+" by "+d.Author)
		}
		return out
	}
	always := []string{"agent legacy by unknown", "agent member by member", "agent old by unknown", "agent kept by unknown", "team run by run", "hook hook by member"}
	if got, want := names(codeauthor.Admin), slices.Insert(slices.Clone(always), 1, "agent tenant-op by tenant_operator"); !reflect.DeepEqual(got, want) {
		t.Errorf("admin: %q, want %q", got, want)
	}
	if got := names(codeauthor.Tenant); !reflect.DeepEqual(got, always) {
		t.Errorf("tenant: %q, want %q", got, always)
	}
}

func TestRead_AStoreFaultIsNotAnEmptyReport(t *testing.T) {
	fault := errors.New("down")
	if _, err := Read(context.Background(), fakeReader{err: fault}, codeauthor.Admin); !errors.Is(err, fault) {
		t.Errorf("err = %v, want the fault", err)
	}
}
