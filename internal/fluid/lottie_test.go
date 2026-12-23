package fluid

import (
	"fmt"
	"strings"
	"testing"
)

func lottieNode(id string) string {
	return `{"id":"` + id + `","type":"lottie","src":{"file":"` + id + `.json"}}`
}

func TestLottie_ANodeIsHeldToItsShape(t *testing.T) {
	for props, want := range map[string]string{
		`"src":{"file":"a.json"},"loop":false,"autoplay":false,"speed":2,"label":"Hi","width":"md","aspect":"1:1","fit":"cover"`: "",
		`"src":{"volume":{"name":"v","path":"a.lottie"}},"on":{"complete":{"event":"done"}}`:                                     "",
		`"loop":true`:                                          "needs a src",
		`"src":{"file":"a.svg"}`:                               "a Lottie animation of the workspace",
		`"src":{"file":".x/a.json"}`:                           "a Lottie animation of the workspace",
		`"src":{"file":"a.json"},"speed":0`:                    "speed is a number from 0.1 to 10",
		`"src":{"file":"a.json"},"loop":"yes"`:                 "loop must be a boolean",
		`"src":{"file":"a.json"},"width":"huge"`:               "width",
		`"src":{"file":"a.json"},"on":{"press":{"event":"x"}}`: "gesture",
	} {
		_, err := renderRaw(t, effectTree(`{"id":"d","type":"lottie",`+props+`}`))
		wantRefusal(t, props, err, want)
	}
}

func TestLottie_AnEffectPlaysOrStopsALottieNode(t *testing.T) {
	for item, want := range map[string]string{
		`{"lottie":"d"}`: "",
		`{"lottie":"d","segment":"burst","loop":true,"speed":0.5,"delay_ms":5}`: "",
		`{"lottie":"d","segment":[30,10]}`:                                      "",
		`{"lottie":"d","stop":true}`:                                            "",
		`{"lottie":"d","stop":true,"loop":true}`:                                "takes no segment",
		`{"lottie":"d","segment":[5,5]}`:                                        "two different frames",
		`{"lottie":"d","segment":[5]}`:                                          "two different frames",
		`{"lottie":"d","segment":""}`:                                           "the name of a marker",
		`{"lottie":"d","segment":{"a":1}}`:                                      "the name of a marker",
		`{"lottie":"d","speed":11}`:                                             "speed is a number",
		`{"lottie":"d","volume":1}`:                                             "unknown field",
		`{"lottie":"t"}`:                                                        "as a lottie, and it is a text",
		`{"lottie":"gone"}`:                                                     "not in the tree",
		`{"lottie":""}`:                                                         "lottie is the id",
	} {
		_, err := renderRaw(t, effectTree(lottieNode("d")+`,{"id":"b","type":"button","text":"B","on":{"press":{"event":"e","effects":[`+item+`]}}}`))
		wantRefusal(t, item, err, want)
	}
}

func TestLottie_ATreeHoldsTwelve(t *testing.T) {
	var nodes []string
	for i := range MaxTreeLotties {
		nodes = append(nodes, lottieNode(fmt.Sprintf("d%d", i)))
	}
	tr, err := renderRaw(t, effectTree(strings.Join(nodes, ",")))
	if err != nil {
		t.Fatal(err)
	}
	if got := LottieFiles(tr); len(got) != MaxTreeLotties || got[0] != "d0.json" {
		t.Errorf("files: %v", got)
	}
	if ClipFiles(tr) != nil || SoundFiles(tr) != nil || PictureFiles(tr) != nil {
		t.Error("a lottie is listed as another kind of file")
	}
	_, err = applyRaw(t, tr, `{"fluid":1,"kind":"patch","ops":[{"op":"insert","parent":"s","node":`+lottieNode("more")+`}]}`)
	wantRefusal(t, "one more", err, "13 lottie nodes, over 12")
}
