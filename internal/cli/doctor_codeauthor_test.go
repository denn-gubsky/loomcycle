package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/codeauthor"
	"github.com/denn-gubsky/loomcycle/internal/codeauthor/stored"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

func TestDoctor_ReportsWhoMayAuthorCodeAndWhatIsStored(t *testing.T) {
	member := stored.Report{Total: 2, Unvouched: []stored.Def{{TenantID: "acme", Family: "hook", Name: "gate", Version: 4, Author: "member"}}}
	for name, tc := range map[string]struct {
		stub stubConfig
		want []string
	}{
		"one principal": {stubConfig{}, []string{"[PASS]  Code authoring", "member (LOOMCYCLE_CODEJS_AUTHORING is not set and at most one principal exists)"}},
		"several": {stubConfig{codeAuthors: codeauthor.Decide("", codeauthor.Count{Principals: 3}), codeReport: member},
			[]string{"[PASS]  Code authoring", "admin (LOOMCYCLE_CODEJS_AUTHORING is not set and 3 principals exist: closed; set the value explicitly to reopen)", "[WARN]  Stored code", "1 of 2 definitions in force hold code no operator is known to have stored", `hook "gate" version 4, tenant acme, author member`}},
		"opened": {stubConfig{codeAuthors: codeauthor.Decide(codeauthor.Tenant, codeauthor.Count{Gate: true})},
			[]string{"[WARN]  Code authoring", "while a sign-in gate is configured"}},
		"store down": {stubConfig{codeErr: errors.New("no connection")}, []string{"[WARN]  Code authoring", "not checked: no connection"}},
	} {
		out, _ := runDoctorWith(t, &tc.stub)
		for _, w := range tc.want {
			if !strings.Contains(out, w) {
				t.Errorf("%s: want %q in:\n%s", name, w, out)
			}
		}
	}
}

// The answer is the running server's, read from the store beside it.
func TestCodeAuthoring_CountsASQLiteStoreAndMakesNone(t *testing.T) {
	dir, ctx := t.TempDir(), context.Background()
	rc := &realConfig{cfg: &config.Config{}}
	rc.cfg.Env.DataDir = dir
	if d, rep, err := rc.CodeAuthoring(ctx); err != nil || d.Value != codeauthor.Member || rep.Total != 0 {
		t.Fatalf("no store: %+v, %+v, %v", d, rep, err)
	}
	if m, _ := os.ReadDir(dir); len(m) != 0 {
		t.Fatalf("the check created %v", m)
	}
	st, err := teststore.SQLite(t, filepath.Join(dir, "loomcycle.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.AgentDefCreate(ctx, store.AgentDefRow{DefID: "def_1", Name: "coded", TenantID: "acme", ContentSHA256: "x",
		Definition: []byte(`{"provider":"code-js","code_body":"SECRETBODY"}`), CodeAuthorClass: store.CodeAuthorMember}); err != nil {
		t.Fatal(err)
	}
	if err := st.AgentDefSetActive(ctx, "acme", "coded", "def_1", "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	mint := func(name, scope string) {
		t.Helper()
		if _, err := st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{DefID: "tok_" + name, Name: name, TenantID: "acme",
			Subject: name, TokenHash: "hash-" + name, AllowedScopes: []string{scope}}); err != nil {
			t.Fatal(err)
		}
	}
	// One admin: the one principal. A second person closes it.
	mint("admin", auth.ScopeAdmin)
	if d, _, err := rc.CodeAuthoring(ctx); err != nil || d.Value != codeauthor.Member || d.Count.Principals != 1 {
		t.Errorf("one admin token: %+v, %v", d, err)
	}
	mint("second", auth.ScopeTenant)
	d, rep, err := rc.CodeAuthoring(ctx)
	if err != nil || d.Value != codeauthor.Admin || d.Count.Principals != 2 {
		t.Errorf("two tokens: %+v, %v", d, err)
	}
	if len(rep.Unvouched) != 1 || rep.Unvouched[0].Name != "coded" || rep.Unvouched[0].Author != "member" {
		t.Errorf("report = %+v", rep)
	}
	// The second one gone, the answer rests on what the server remembered; the
	// check itself remembered nothing.
	if err := st.OperatorTokenDefSetRetiredAt(ctx, "tok_second", time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if d, _, err := rc.CodeAuthoring(ctx); err != nil || d.Value != codeauthor.Member {
		t.Errorf("no server saw the second token, so nothing is closed: %+v, %v", d, err)
	}
	if err := st.CodeAuthoringClose(ctx); err != nil {
		t.Fatal(err)
	}
	if d, _, err := rc.CodeAuthoring(ctx); err != nil || d.Value != codeauthor.Admin || !strings.Contains(d.Reason(), "closed; set the value explicitly to reopen") {
		t.Errorf("closed by the server: %+v, %v, reason %q", d, err, d.Reason())
	}
}

// Code stored before the upgrade has no recorded author, whoever the row marks:
// doctor warns, and does not say an operator stored it.
func TestCodeAuthoring_CodeFromBeforeTheUpgradeIsAWarning(t *testing.T) {
	dir, ctx := t.TempDir(), context.Background()
	st, err := teststore.SQLite(t, filepath.Join(dir, "loomcycle.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.AgentDefCreate(ctx, store.AgentDefRow{DefID: "def_old", Name: "coded", TenantID: "acme", ContentSHA256: "x",
		Definition: []byte(`{"provider":"code-js","code_body":"SECRETBODY"}`), OperatorAuthored: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.AgentDefSetActive(ctx, "acme", "coded", "def_old", "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	rc := &realConfig{cfg: &config.Config{}}
	rc.cfg.Env.DataDir = dir
	d, rep, err := rc.CodeAuthoring(ctx)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := runDoctorWith(t, &stubConfig{codeAuthors: d, codeReport: rep})
	if !strings.Contains(out, "author unknown") || strings.Contains(out, "all stored by an operator") || strings.Contains(out, "SECRETBODY") {
		t.Errorf("want the old agent named with an unknown author:\n%s", out)
	}
}
