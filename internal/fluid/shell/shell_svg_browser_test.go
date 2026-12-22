package shell

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/svg"
)

// TestShell_CleansADrawingAsTheCoreDoes — the page's cleanSVG and the core's
// internal/svg each rebuild an untrusted drawing (RFC IT §4.5). Both get the
// same files here, and the page must draw what the core would have stored.
//
// It needs a Chrome or Chromium (findChrome); without one it is skipped.
func TestShell_CleansADrawingAsTheCoreDoes(t *testing.T) {
	raw, err := os.ReadFile("../../svg/testdata/fixtures.json")
	if err != nil {
		t.Fatal(err)
	}
	var list []struct {
		Name string `json:"name"`
		In   string `json:"in"`
		// Out is the core's drawing, empty when it refuses the file.
		Out string `json:"out"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	for i := range list {
		if d, err := svg.Rebuild([]byte(list[i].In)); err == nil {
			list[i].Out = string(d.SVG)
		}
	}
	data, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	res, _ := servePage(t, strings.Replace(svgCheckJS, "{{FIXTURES}}", string(data), 1), false)
	if res.Checks != len(list) {
		t.Errorf("%d drawings checked, want %d", res.Checks, len(list))
	}
	for _, f := range res.Failures {
		t.Error(f)
	}
}

const svgCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const list = {{FIXTURES}};
  const tree = { id: "s", type: "screen", children: list.map((f, i) => ({ id: "f" + i, type: "image", svg: f.in })) };
  window.__emit("snapshot", { fluid: 1, rev: 1, tree, closed: false });
  await window.__settled("s");
  // An element as text: its name, its attributes in order, what is in it.
  // The page adds the role itself, and a namespace
  // declaration it keeps draws nothing.
  const plain = (el) => "<" + el.localName + [...el.attributes].filter((a) => !a.name.startsWith("xmlns") && a.name !== "role")
    .map((a) => " " + a.name + "=" + JSON.stringify(a.value)).sort().join("") + ">" +
    [...el.childNodes].map((c) => (c.nodeType === 1 ? plain(c) : JSON.stringify(c.nodeValue))).join("") + "</>";
  list.forEach((f, i) => {
    checks++;
    const el = document.querySelector('[data-fl-id="f' + i + '"]').querySelector("svg");
    const got = el ? plain(el) : "refused";
    const want = f.out ? plain(new DOMParser().parseFromString(f.out, "image/svg+xml").documentElement) : "refused";
    if (got !== want) failures.push(f.name + ": the page draws " + got + "\nthe core keeps " + want);
  });
  await fetch("./result", { method: "POST", body: JSON.stringify({ failures, checks }) });
})();`
