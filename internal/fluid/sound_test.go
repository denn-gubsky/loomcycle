package fluid

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func soundNode(id string) string {
	return `{"id":"` + id + `","type":"sound","src":{"file":"` + id + `.mp3"}}`
}

func TestSound_ANodeIsHeldToItsShape(t *testing.T) {
	for props, want := range map[string]string{
		`"src":{"file":"a.mp3"},"volume":0.5,"label":"Ding"`: "",
		`"src":{"volume":{"name":"v","path":"a.ogg"}}`:       "",
		`"volume":1`:                                          "needs a src",
		`"src":{"file":"a.webm"}`:                             "a sound of the workspace",
		`"src":{"file":"a.mp4"}`:                              "a sound of the workspace",
		`"src":{"file":"a.mp3"},"volume":2`:                   "volume is a number from 0 to 1",
		`"src":{"file":"a.mp3"},"volume":"loud"`:              "volume is a number from 0 to 1",
		`"src":{"file":"a.mp3"},"on":{"press":{"event":"x"}}`: "gesture",
	} {
		_, err := renderRaw(t, effectTree(`{"id":"d","type":"sound",`+props+`}`))
		wantRefusal(t, props, err, want)
	}
}

func TestSound_AnEffectNamesASoundNode(t *testing.T) {
	for item, want := range map[string]string{
		`{"sound":"d"}`:                                 "",
		`{"sound":"d","volume":0,"delay_ms":5}`:         "",
		`{"sound":"d","volume":1.5}`:                    "volume is a number from 0 to 1",
		`{"sound":"t"}`:                                 "as a sound, and it is a text",
		`{"sound":"gone"}`:                              "not in the tree",
		`{"sound":"d","motion":"t","attention":"glow"}`: "must be",
		`{"motion":"t","attention":"glow","volume":1}`:  "must be",
	} {
		_, err := renderRaw(t, effectTree(soundNode("d")+`,{"id":"b","type":"button","text":"B","on":{"press":{"event":"e","effects":[`+item+`]}}}`))
		wantRefusal(t, item, err, want)
	}
}

// A patch that makes the target something else takes the sound effect away.
func TestSound_AnEffectGoesWithItsSound(t *testing.T) {
	tr, err := renderRaw(t, effectTree(soundNode("d")+`,{"id":"b","type":"button","text":"B","on":{"press":{"event":"e","effects":[{"sound":"d"},{"motion":"t","attention":"glow"}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	next, err := applyRaw(t, tr, `{"fluid":1,"kind":"patch","ops":[{"op":"replace","id":"d","node":{"id":"d","type":"text","text":"D"}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := FindNode(next, "b").On["press"].Effects; len(got) != 1 || got[0].Motion != "t" {
		t.Errorf("effects left: %+v", got)
	}
}

func TestSound_ATreeHoldsSixteen(t *testing.T) {
	var nodes []string
	for i := range MaxTreeSounds {
		nodes = append(nodes, soundNode(fmt.Sprintf("d%d", i)))
	}
	tr, err := renderRaw(t, effectTree(strings.Join(nodes, ",")))
	if err != nil {
		t.Fatal(err)
	}
	if got := SoundFiles(tr); len(got) != MaxTreeSounds || got[0] != "d0.mp3" {
		t.Errorf("sound files: %v", got)
	}
	if got := ClipFiles(tr); got != nil {
		t.Errorf("a sound is listed as a clip: %v", got)
	}
	_, err = applyRaw(t, tr, `{"fluid":1,"kind":"patch","ops":[{"op":"insert","parent":"s","node":`+soundNode("more")+`}]}`)
	wantRefusal(t, "one more", err, "17 sound nodes, over 16")
}

func TestSound_ItsSourceIsPinnedAsASound(t *testing.T) {
	tr, err := renderRaw(t, effectTree(`{"id":"d","type":"sound","src":{"volume":{"name":"v","path":"a.mp3"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	sites, _ := EditSources(tr)
	if len(sites) != 1 || sites[0].Role != SiteSound || sites[0].Node != "d" {
		t.Fatalf("sites: %+v", sites)
	}
	if got := SoundNodes(tr); !reflect.DeepEqual(got, []string{"d"}) {
		t.Errorf("sound nodes: %v", got)
	}
}
