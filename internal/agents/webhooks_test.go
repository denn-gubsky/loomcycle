package agents

import (
	"strings"
	"testing"
)

// RFC HX: a Markdown agent's frontmatter carries its webhooks grant.
func TestParseAgent_WebhooksReachTheAgent(t *testing.T) {
	for _, tc := range []struct {
		name, line, want string
	}{
		{"absent", "", ""},
		{"empty", "webhooks: []\n", ""},
		{"two names", "webhooks: [deploy, notify]\n", "deploy,notify"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := parseAgent([]byte("---\nname: caller\ndescription: d\n" + tc.line + "---\nbody\n"))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(a.Webhooks, ","); got != tc.want {
				t.Errorf("Webhooks = %q, want %q", got, tc.want)
			}
		})
	}
}

// webhooks is authority, not authored behaviour: two agents differing only in
// it hash identically on the yaml path and the overlay path, so every existing
// definition's hash stays byte-stable.
func TestSign_WebhooksAreNotPartOfTheHash(t *testing.T) {
	bare := FromYAMLAgent(&Agent{Name: "x", SystemPrompt: "p"})
	with := FromYAMLAgent(&Agent{Name: "x", SystemPrompt: "p", Webhooks: []string{"deploy"}})
	if Sign(bare) != Sign(with) {
		t.Error("webhooks leaked into the yaml-path hash")
	}
	a, err := FromOverlay([]byte(`{"system_prompt":"p"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := FromOverlay([]byte(`{"system_prompt":"p","webhooks":["deploy"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if Sign(a) != Sign(b) {
		t.Error("webhooks leaked into the overlay-path hash")
	}
}
