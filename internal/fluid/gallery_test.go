package fluid

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestValidate_AGallerysRules(t *testing.T) {
	img := func(id string) string { return `{"id":"` + id + `","type":"image","emoji":"x"}` }
	many := func(n int) string {
		var l []string
		for i := range n {
			l = append(l, img(fmt.Sprintf("i%d", i)))
		}
		return strings.Join(l, ",")
	}
	for name, c := range map[string]struct {
		props, children string
		ok              bool
	}{
		"plain":            {``, img("a"), true},
		"empty":            {``, ``, true},
		"every prop":       {`"label":"Trip","layout":"row","aspect":"4:3","columns":6,`, img("a"), true},
		"the most images":  {``, many(MaxGalleryImages), true},
		"too many":         {``, many(MaxGalleryImages + 1), false},
		"a text":           {``, img("a") + `,{"id":"t","type":"text","text":"x"}`, false},
		"another layout":   {`"layout":"masonry",`, img("a"), false},
		"another aspect":   {`"aspect":"5:1",`, img("a"), false},
		"no column":        {`"columns":0,`, img("a"), false},
		"seven columns":    {`"columns":7,`, img("a"), false},
		"a part of column": {`"columns":1.5,`, img("a"), false},
		"a label object":   {`"label":{},`, img("a"), false},
	} {
		err := writeNode(`{"id":"g","type":"gallery",` + c.props + `"children":[` + c.children + `]}`)
		if c.ok != (err == nil) || err != nil && !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ok %v", name, err, c.ok)
		}
	}
}

// A patch may not put anything but an image in a gallery either.
func TestApply_AGalleryTakesOnlyImages(t *testing.T) {
	tree := rendered(t, `{"id":"root","type":"screen","children":[{"id":"g","type":"gallery","children":[]}]}`)
	for node, ok := range map[string]bool{`{"id":"a","type":"image","emoji":"x"}`: true, `{"id":"a","type":"button","label":"x"}`: false} {
		_, err := patch(t, tree, `[{"op":"insert","parent":"g","node":`+node+`}]`)
		if ok != (err == nil) {
			t.Errorf("%s: err = %v, want ok %v", node, err, ok)
		}
	}
}

// A snapshot's tap on a gallery's image lands on what enlarges it.
func TestSnapshotTapPart_ReachesAGallerysImageByItsTile(t *testing.T) {
	tree := rendered(t, `{"id":"g","type":"gallery","children":[{"id":"a","type":"image","emoji":"x"},{"id":"b","type":"image","emoji":"y"}]}`)
	if node, part, index, ok := SnapshotTapPart(tree, "b"); node != "g" || part != "tile" || index != 1 || !ok {
		t.Errorf("%q %q %d %v, want g tile 1 true", node, part, index, ok)
	}
}
