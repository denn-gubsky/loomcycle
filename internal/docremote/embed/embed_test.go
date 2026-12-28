package embed

import (
	"reflect"
	"testing"
)

func TestIn_ListsEachEmbedOnce(t *testing.T) {
	got := In("a ![[/kb/x]] [[/kb/link]] ![[/kb/Q&A]]", `![[/kb/x]] !\[\[inert\]\] ![[]]`)
	if want := []string{"![[/kb/x]]", "![[/kb/Q&A]]"}; !reflect.DeepEqual(got, want) {
		t.Errorf("In = %q, want %q", got, want)
	}
}
