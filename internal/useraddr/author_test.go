package useraddr

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

func h8(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}

// RFC IF §3.2: a tenant id the mapping keeps is its own label; one it
// changes, empties or must cut gets the 8-hex hash of the id.
func TestTenantLabel_KeepsCleanIDsAndHashesLossyOnes(t *testing.T) {
	long := strings.Repeat("a", 64)
	for in, want := range map[string]string{
		"acme":   "acme",
		"a-1":    "a-1",
		"Acme":   "acme-" + h8("Acme"),
		"a_b":    "a-b-" + h8("a_b"),
		"-acme-": "acme-" + h8("-acme-"),
		"_":      h8("_"),
		"":       h8(""),
		long:     strings.Repeat("a", 54) + "-" + h8(long),
	} {
		if got := TenantLabel(in); got != want {
			t.Errorf("TenantLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTenantLabel_IsAValidDNSLabel(t *testing.T) {
	for _, in := range []string{"", "_", "A", strings.Repeat("Z_", 32), strings.Repeat("a", 63), strings.Repeat("a", 64), "ab__cd"} {
		l := TenantLabel(in)
		if l == "" || len(l) > 63 || strings.HasPrefix(l, "-") || strings.HasSuffix(l, "-") || strings.Trim(l, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
			t.Errorf("TenantLabel(%q) = %q is not a DNS label", in, l)
		}
	}
	if got := TenantLabel(strings.Repeat("a", 63)); got != strings.Repeat("a", 63) {
		t.Errorf("a 63-character clean id was changed: %q", got)
	}
}

// Two different tenant ids that map to one text still get two labels.
func TestTenantLabel_DistinctIDsGetDistinctLabels(t *testing.T) {
	seen := map[string]string{}
	for _, in := range []string{"acme", "Acme", "ACME", "a_b", "a-b", "A_B", "", "default"} {
		l := TenantLabel(in)
		if prev, ok := seen[l]; ok {
			t.Errorf("TenantLabel(%q) = TenantLabel(%q) = %q", in, prev, l)
		}
		seen[l] = in
	}
}

// RFC IF §3.3: the local part keeps a lower-case safe subject and hashes
// one that lower-casing or mapping changed, so near-identical subjects
// are distinct addresses.
func TestLocal_KeepsSafeSubjectsAndSeparatesCollidingOnes(t *testing.T) {
	long := strings.Repeat("b", 80)
	for in, want := range map[string]string{
		"anna":             "anna",
		"anna-b":           "anna-b",
		"anna.b_c":         "anna.b_c",
		"Anna":             "anna-" + h8("Anna"),
		"anna b":           "anna-b-" + h8("anna b"),
		"Anna-B":           "anna-b-" + h8("Anna-B"),
		"anna@example.com": "anna-example.com-" + h8("anna@example.com"),
		"":                 h8(""),
		long:               strings.Repeat("b", 55) + "-" + h8(long),
	} {
		if got := Local(in); got != want {
			t.Errorf("Local(%q) = %q, want %q", in, got, want)
		}
		if got := Local(in); len(got) > 64 {
			t.Errorf("Local(%q) is %d characters, over 64", in, len(got))
		}
	}
	seen := map[string]string{}
	for _, in := range []string{"anna", "Anna", "anna b", "anna-b", "Anna-B", "anna@example.com", "anna-example.com"} {
		l := Local(in)
		if prev, ok := seen[l]; ok {
			t.Errorf("Local(%q) = Local(%q) = %q", in, prev, l)
		}
		seen[l] = in
	}
}

func TestPolicyFallback_FormBySwitch(t *testing.T) {
	off := Policy{Domain: "example.org"}
	on := Policy{Domain: "example.org", TenantInAddress: true, SharedTenantLabel: "d1a2b3c4"}
	unlabelled := Policy{Domain: "example.org", TenantInAddress: true}
	for name, tc := range map[string]struct {
		p                       Policy
		tenant, subject, wanted string
	}{
		"off keeps today's form":     {off, "acme", "Anna B", "Anna-B@users.example.org"},
		"off, empty subject":         {off, "acme", "", "agent@users.example.org"},
		"on, clean":                  {on, "acme", "anna", "anna@acme.users.example.org"},
		"on, shared tenant labelled": {on, "", "anna", "anna@d1a2b3c4.users.example.org"},
		"on, shared tenant no label": {unlabelled, "", "anna", "anna@users.example.org"},
		"on, label is only for \"\"": {on, "acme", "anna", "anna@acme.users.example.org"},
		"on, two tenants differ":     {on, "beta", "anna", "anna@beta.users.example.org"},
		"on, lossy tenant and user":  {on, "Acme_Co", "Anna", "anna-" + h8("Anna") + "@acme-co-" + h8("Acme_Co") + ".users.example.org"},
	} {
		got := tc.p.Fallback(tc.tenant, tc.subject)
		if got != tc.wanted {
			t.Errorf("%s: Fallback = %q, want %q", name, got, tc.wanted)
		}
		if !Usable(got) {
			t.Errorf("%s: %q is not usable as an address", name, got)
		}
	}
}

type fakeDir struct {
	user store.UserRow
	ids  []store.UserIdentityRow
	err  error
}

func (d fakeDir) UserGet(context.Context, string, string) (store.UserRow, error) {
	if d.err != nil {
		return store.UserRow{}, d.err
	}
	if d.user.Subject == "" {
		return store.UserRow{}, &store.ErrNotFound{Kind: "user"}
	}
	return d.user, nil
}

func (d fakeDir) UserIdentityListSubject(context.Context, string, string) ([]store.UserIdentityRow, error) {
	return d.ids, d.err
}

func TestPolicyAuthor_SourceSaysWhereTheAddressCameFrom(t *testing.T) {
	p := Policy{Domain: "loomcycle.invalid", TenantInAddress: true}
	ctx := context.Background()
	verified := fakeDir{
		user: store.UserRow{Subject: "anna", DisplayName: "Anna Karenina"},
		ids:  []store.UserIdentityRow{{Gate: "sso", Email: "anna@corp.example", EmailVerified: true, LastLoginAt: time.Now()}},
	}
	if got, want := p.Author(ctx, verified, "acme", "anna"), (Author{"Anna Karenina", "anna@corp.example", SourceVerified}); got != want {
		t.Errorf("verified: %+v, want %+v", got, want)
	}
	if got, want := p.Author(ctx, fakeDir{}, "acme", "anna"), (Author{"anna", "anna@acme.users.loomcycle.invalid", SourceFallback}); got != want {
		t.Errorf("no row: %+v, want %+v", got, want)
	}
	if got := p.Author(ctx, nil, "acme", "anna"); got.Source != SourceFallback || got.Email != "anna@acme.users.loomcycle.invalid" {
		t.Errorf("nil directory: %+v", got)
	}
	if got := p.Author(ctx, fakeDir{err: errors.New("down")}, "acme", "anna"); got.Source != SourceFallback {
		t.Errorf("store fault: %+v, want the fallback", got)
	}
}
