package builtin

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HO D5: a parent may label text with its own x-<name> kind, written out
// or forwarded by reference, and the child gets the label. A kind that only
// looks like one (upper case, too long) is dropped as any unknown kind is.
func TestAgentTool_SpawnKeepsAnExtensionKindWrittenOrForwarded(t *testing.T) {
	ctx := tools.WithRunUntrusted(authz.WithMode(context.Background(), authz.ModeCompat), []tools.UntrustedInput{
		{Kind: "x-feed", Text: "forwarded"},
		{Kind: "x-Feed", Text: "forwarded, bad label"},
	})
	r := &untrustedRunner{}
	res := execJSON(t, r.tool(), ctx,
		`{"name":"judge","prompt":"p","untrusted":[{"text":"a","kind":"x-articles"},{"text":"b","kind":"x-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},{"text":"c","kind":"articles"},{"ref":"input"}]}`)
	if res.IsError {
		t.Fatalf("spawn: %s", res.Text)
	}
	sameInputs(t, "the child", r.got["judge"], []tools.UntrustedInput{
		{Kind: "x-articles", Text: "a"},
		{Text: "b"},
		{Text: "c"},
		{Kind: "x-feed", Text: "forwarded"},
		{Text: "forwarded, bad label"},
	})
}
