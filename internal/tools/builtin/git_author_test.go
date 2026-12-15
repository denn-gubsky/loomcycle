package builtin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/useraddr"
)

// RFC ID part A: in git.author mode user, a commit made for a person names
// the person as author and keeps the operator's (or agent's) identity as
// committer.

// fakeGitDirectory is the user rows and sign-in identities the author is
// read from. err, when set, fails every read.
type fakeGitDirectory struct {
	users map[string]store.UserRow
	ids   map[string][]store.UserIdentityRow
	err   error
}

func (d *fakeGitDirectory) UserGet(_ context.Context, tenant, subject string) (store.UserRow, error) {
	if d.err != nil {
		return store.UserRow{}, d.err
	}
	row, ok := d.users[tenant+"/"+subject]
	if !ok {
		return store.UserRow{}, &store.ErrNotFound{Kind: "user", ID: subject}
	}
	return row, nil
}

func (d *fakeGitDirectory) UserIdentityListSubject(_ context.Context, tenant, subject string) ([]store.UserIdentityRow, error) {
	if d.err != nil {
		return nil, d.err
	}
	return d.ids[tenant+"/"+subject], nil
}

// aliceDirectory has alice in acme, with a display name and identities at
// three gates: sso verified (signed in an hour ago), github verified (a day
// ago), and mail unverified (just now, the most recent of all).
func aliceDirectory() *fakeGitDirectory {
	now := time.Now()
	return &fakeGitDirectory{
		users: map[string]store.UserRow{"acme/alice": {TenantID: "acme", Subject: "alice", DisplayName: "Alice Liddell"}},
		ids: map[string][]store.UserIdentityRow{"acme/alice": {
			{TenantID: "acme", Subject: "alice", Gate: "github", Email: "alice@github.example", EmailVerified: true, LastLoginAt: now.Add(-24 * time.Hour)},
			{TenantID: "acme", Subject: "alice", Gate: "sso", Email: "alice@corp.example", EmailVerified: true, LastLoginAt: now.Add(-time.Hour)},
			{TenantID: "acme", Subject: "alice", Gate: "mail", Email: "alice@unverified.example", EmailVerified: false, LastLoginAt: now},
		}},
	}
}

func userModeAuthor(dir GitAuthorDirectory, edit func(*config.GitAuthorConfig)) *GitAuthor {
	c := config.GitAuthorConfig{Mode: config.GitAuthorModeUser}
	if edit != nil {
		edit(&c)
	}
	d := &useraddr.DeploymentLabel{}
	d.SetID(testDeploymentID)
	return &GitAuthor{Config: c.Resolved(), Directory: dir, Deployment: d}
}

// testDeploymentID is the stored deployment id userModeAuthor's holder is
// set from; the shared tenant "" is labelled by its hash (RFC IF Q3a).
const testDeploymentID = "00112233445566778899aabbccddeeff"

func gitAuthorCtx(v tools.RunIdentityValue) context.Context {
	return tools.WithAgentName(tools.WithRunIdentity(context.Background(), v), "coder")
}

func aliceRun() tools.RunIdentityValue {
	return tools.RunIdentityValue{UserID: "alice", TenantID: "acme", AgentID: "a1"}
}

func TestGitAuthor_UserModeNamesThePersonAndKeepsTheCommitter(t *testing.T) {
	a := userModeAuthor(aliceDirectory(), nil)
	author, committer, person := a.identity(gitAuthorCtx(aliceRun()), "Loom Bot", "bot@example.com")
	if !person {
		t.Fatal("the author is not the person")
	}
	if author.Name != "Alice Liddell" || author.Email != "alice@corp.example" {
		t.Errorf("author = %s <%s>, want Alice Liddell <alice@corp.example> (the most recently used verified identity)", author.Name, author.Email)
	}
	if committer.Name != "Loom Bot" || committer.Email != "bot@example.com" {
		t.Errorf("committer = %s <%s>, want the operator's identity", committer.Name, committer.Email)
	}
	if !author.When.Equal(committer.When) {
		t.Errorf("author and committer times differ: %v, %v", author.When, committer.When)
	}
}

// Operator mode, the default, and no policy at all commit as before: the
// author and the committer are one signature.
func TestGitAuthor_OperatorModeKeepsTodaysSignature(t *testing.T) {
	for name, a := range map[string]*GitAuthor{
		"nil policy":    nil,
		"default mode":  {Config: config.GitAuthorConfig{}.Resolved(), Directory: aliceDirectory()},
		"operator mode": {Config: config.GitAuthorConfig{Mode: config.GitAuthorModeOperator}.Resolved(), Directory: aliceDirectory()},
	} {
		author, committer, person := a.identity(gitAuthorCtx(aliceRun()), "", "")
		if person || author != committer || author.Name != "coder" || author.Email != "coder@loomcycle.invalid" {
			t.Errorf("%s: author %+v committer %+v person %v, want today's agent signature for both", name, author, committer, person)
		}
	}
}

// A run with no user, and a run that may not use its user's scope (a
// channel-hook run, one started by someone acting for another user, one
// steered by someone other than its user), commits as before.
func TestGitAuthor_NoUserOrNoUserScopeKeepsTodaysAuthor(t *testing.T) {
	withheld := &atomic.Bool{}
	withheld.Store(true)
	notWithheld := &atomic.Bool{}
	for name, v := range map[string]tools.RunIdentityValue{
		"no user":             {TenantID: "acme", AgentID: "a1"},
		"credentials no user": {UserID: "alice", TenantID: "acme", CredentialsNoUserScope: true},
		"user scope withheld": {UserID: "alice", TenantID: "acme", UserScopeWithheld: withheld},
	} {
		a := userModeAuthor(aliceDirectory(), nil)
		author, committer, person := a.identity(gitAuthorCtx(v), "Loom Bot", "bot@example.com")
		if person || author != committer || author.Name != "Loom Bot" {
			t.Errorf("%s: author %+v committer %+v person %v, want the operator's signature for both", name, author, committer, person)
		}
	}
	// The control: a withheld flag that is not set leaves the person.
	v := aliceRun()
	v.UserScopeWithheld = notWithheld
	if _, _, person := userModeAuthor(aliceDirectory(), nil).identity(gitAuthorCtx(v), "", ""); !person {
		t.Error("an unset withheld flag dropped the person")
	}
}

// The name falls back to the subject when there is no users row (a
// token-only deployment with a free-form user_id) or the row has no display
// name; the address falls back to <subject>@<tenant>.users.<domain> (RFC IF).
func TestGitAuthor_NameAndAddressFallBack(t *testing.T) {
	noName := aliceDirectory()
	noName.users["acme/alice"] = store.UserRow{TenantID: "acme", Subject: "alice"}
	for name, tc := range map[string]struct {
		dir       *fakeGitDirectory
		domain    string
		wantName  string
		wantEmail string
	}{
		"no users row, default domain": {&fakeGitDirectory{}, "", "alice", "alice@acme.users.loomcycle.invalid"},
		"no users row, own domain":     {&fakeGitDirectory{}, "people.example", "alice", "alice@acme.users.people.example"},
		"no display name":              {noName, "", "alice", "alice@corp.example"},
		"no identities": {&fakeGitDirectory{users: map[string]store.UserRow{"acme/alice": {DisplayName: "Alice Liddell"}}},
			"", "Alice Liddell", "alice@acme.users.loomcycle.invalid"},
		"a store fault": {&fakeGitDirectory{err: errors.New("disk on fire")}, "", "alice", "alice@acme.users.loomcycle.invalid"},
	} {
		a := userModeAuthor(tc.dir, func(c *config.GitAuthorConfig) { c.Domain = tc.domain })
		author, _, person := a.identity(gitAuthorCtx(aliceRun()), "", "")
		if !person || author.Name != tc.wantName || author.Email != tc.wantEmail {
			t.Errorf("%s: author = %s <%s> (person %v), want %s <%s>", name, author.Name, author.Email, person, tc.wantName, tc.wantEmail)
		}
	}
	// No directory bound (no store): the same fallbacks.
	author, _, _ := userModeAuthor(nil, nil).identity(gitAuthorCtx(aliceRun()), "", "")
	if author.Name != "alice" || author.Email != "alice@acme.users.loomcycle.invalid" {
		t.Errorf("no directory: author = %s <%s>", author.Name, author.Email)
	}
}

// An address its gate did not verify never enters a commit, even when it is
// the most recently used; with no verified address at all, the fallback.
func TestGitAuthor_AnUnverifiedAddressNeverEntersTheCommit(t *testing.T) {
	dir := aliceDirectory()
	author, _, _ := userModeAuthor(dir, nil).identity(gitAuthorCtx(aliceRun()), "", "")
	if author.Email == "alice@unverified.example" {
		t.Fatalf("the unverified, most recent address was used: %s", author.Email)
	}
	only := []store.UserIdentityRow{{Gate: "mail", Email: "alice@unverified.example", LastLoginAt: time.Now()}}
	dir.ids["acme/alice"] = only
	author, _, _ = userModeAuthor(dir, nil).identity(gitAuthorCtx(aliceRun()), "", "")
	if author.Email != "alice@acme.users.loomcycle.invalid" {
		t.Errorf("with only an unverified address, author email = %s, want the fallback", author.Email)
	}
}

// email_gates limits the gates whose verified address is trusted.
func TestGitAuthor_OnlyATrustedGatesAddressIsUsed(t *testing.T) {
	a := userModeAuthor(aliceDirectory(), func(c *config.GitAuthorConfig) { c.EmailGates = []string{"github"} })
	author, _, _ := a.identity(gitAuthorCtx(aliceRun()), "", "")
	if author.Email != "alice@github.example" {
		t.Errorf("email_gates [github]: author email = %s, want alice@github.example", author.Email)
	}
	a = userModeAuthor(aliceDirectory(), func(c *config.GitAuthorConfig) { c.EmailGates = []string{"mail"} })
	author, _, _ = a.identity(gitAuthorCtx(aliceRun()), "", "")
	if author.Email != "alice@acme.users.loomcycle.invalid" {
		t.Errorf("email_gates [mail] (unverified there): author email = %s, want the fallback", author.Email)
	}
}

// A display name or subject that would break the commit header is cleaned,
// and an address that is not one is skipped.
func TestGitAuthor_AHeaderBreakingNameIsCleaned(t *testing.T) {
	dir := &fakeGitDirectory{
		users: map[string]store.UserRow{"acme/alice": {DisplayName: "Eve <eve@evil.example>\nX"}},
		ids:   map[string][]store.UserIdentityRow{"acme/alice": {{Gate: "sso", Email: "a<b@c.example", EmailVerified: true}}},
	}
	author, _, _ := userModeAuthor(dir, nil).identity(gitAuthorCtx(aliceRun()), "", "")
	if strings.ContainsAny(author.Name+author.Email, "<>\n\r\x00") {
		t.Fatalf("author = %q <%q> carries a header-breaking character", author.Name, author.Email)
	}
	if author.Email != "alice@acme.users.loomcycle.invalid" {
		t.Errorf("a malformed verified address was used: %s", author.Email)
	}
}

// RFC IF: tenant_in_address false keeps the address of before byte for
// byte, gitEmailLocal(subject)@users.<domain>; on (the default) puts the
// tenant label in it and fixes the local part's own collisions.
func TestGitAuthor_TenantInAddressSwitchChoosesTheFallbackForm(t *testing.T) {
	off, on := false, true
	for name, tc := range map[string]struct {
		tenant, subject string
		sw              *bool
		want            string
	}{
		"off, plain":        {"acme", "alice", &off, "alice@users.loomcycle.invalid"},
		"off, mixed case":   {"Acme_Co", "Anna B", &off, gitEmailLocal("Anna B") + "@users.loomcycle.invalid"},
		"off, an address":   {"acme", "anna@example.com", &off, "anna-example.com@users.loomcycle.invalid"},
		"unset is on":       {"acme", "alice", nil, "alice@acme.users.loomcycle.invalid"},
		"on, plain":         {"acme", "alice", &on, "alice@acme.users.loomcycle.invalid"},
		"on, shared tenant": {"", "alice", &on, "alice@" + useraddr.DeploymentIDLabel(testDeploymentID) + ".users.loomcycle.invalid"},
		"on, lossy tenant":  {"a_b", "alice", &on, "alice@a-b-" + hash8("a_b") + ".users.loomcycle.invalid"},
		"on, lossy subject": {"acme", "Anna", &on, "anna-" + hash8("Anna") + "@acme.users.loomcycle.invalid"},
	} {
		run := tools.RunIdentityValue{UserID: tc.subject, TenantID: tc.tenant, AgentID: "a1"}
		a := userModeAuthor(&fakeGitDirectory{}, func(c *config.GitAuthorConfig) { c.TenantInAddress = tc.sw })
		author, _, person := a.identity(gitAuthorCtx(run), "", "")
		if !person || author.Email != tc.want {
			t.Errorf("%s: author email = %q (person %v), want %q", name, author.Email, person, tc.want)
		}
	}
}

// A verified address is used as it is, whatever the switch says.
func TestGitAuthor_VerifiedAddressIgnoresTenantInAddress(t *testing.T) {
	for _, sw := range []bool{false, true} {
		a := userModeAuthor(aliceDirectory(), func(c *config.GitAuthorConfig) { c.TenantInAddress = &sw })
		author, _, _ := a.identity(gitAuthorCtx(aliceRun()), "", "")
		if author.Email != "alice@corp.example" {
			t.Errorf("tenant_in_address %v: author email = %s, want the verified alice@corp.example", sw, author.Email)
		}
	}
}

func hash8(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}

// The agent trailer is added once: a message that already carries it (an
// amend) is left alone, and it joins the run trailer's paragraph.
func TestWithAgentTrailer_AddedOnceInTheTrailerParagraph(t *testing.T) {
	msg := withAgentTrailer(withRunTrailer("fix the thing", "r1"), "coder")
	want := "fix the thing\n\nLoomcycle-Run: r1\nLoomcycle-Agent: coder\n"
	if msg != want {
		t.Fatalf("message = %q, want %q", msg, want)
	}
	if again := withAgentTrailer(withRunTrailer(msg, "r1"), "coder"); again != want {
		t.Errorf("an amend repeated a trailer: %q", again)
	}
	if got := withAgentTrailer("no run", "coder"); got != "no run\n\nLoomcycle-Agent: coder\n" {
		t.Errorf("without a run trailer: %q", got)
	}
}
