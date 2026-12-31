package conformance

import (
	"bytes"
	"context"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"

	_ "github.com/denn-gubsky/loomcycle/internal/providers/anthropic"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/codejs"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/deepseek"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/gemini"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/llamacpp"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/mock"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/ollama"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/openai"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/vllm"
)

// TestDrivers_KeepTheStreamContract runs every case through every driver. A
// case the driver does not handle yet is listed in its Gaps; closing one means
// deleting its line, and this test says so.
func TestDrivers_KeepTheStreamContract(t *testing.T) {
	for _, e := range Entries() {
		for _, c := range append(Recorded(), Failures()...) {
			t.Run(e.Driver+"/"+string(c), func(t *testing.T) {
				t.Parallel()
				gap, known := e.Gaps[c]
				if !e.Applies(c) {
					if known {
						t.Fatal("a gap is listed for a case the dialect cannot have")
					}
					return
				}
				p, stop, err := e.Start(c)
				if err != nil {
					t.Fatal(err)
				}
				defer stop()
				ch, err := p.Call(context.Background(), e.Request(c))
				if err != nil {
					t.Fatalf("Call: %v", err)
				}
				var events []providers.Event
				for ev := range ch {
					events = append(events, ev)
				}
				bad := e.Check(c, events)
				switch {
				case len(bad) > 0 && !known:
					t.Errorf("breaks the stream contract:\n  %s", strings.Join(bad, "\n  "))
				case len(bad) == 0 && known && !gap.Sometimes:
					t.Errorf("handled now: delete its line from the driver's Gaps (%s)", gap.Why)
				}
			})
		}
	}
}

// TestEntries_CoverEveryRegisteredDriver: a driver added to the registry needs
// a conformance entry, or a reason in NoWire.
func TestEntries_CoverEveryRegisteredDriver(t *testing.T) {
	listed := map[string]bool{}
	for d := range NoWire {
		listed[d] = true
	}
	for _, e := range Entries() {
		if listed[e.Driver] {
			t.Errorf("driver %q is listed twice", e.Driver)
		}
		listed[e.Driver] = true
	}
	registered := providers.RegisteredDrivers()
	for _, d := range registered {
		if !listed[d] {
			t.Errorf("driver %q has no conformance entry: add one to Entries, with recordings", d)
		}
	}
	for d := range listed {
		if !slices.Contains(registered, d) {
			t.Errorf("driver %q is listed but not registered", d)
		}
	}
}

// TestRecordings_AreListedAndScrubbed: every file says where it came from, and
// none holds an id, a signature or a time.
func TestRecordings_AreListedAndScrubbed(t *testing.T) {
	listed, err := Recordings()
	if err != nil {
		t.Fatal(err)
	}
	err = fs.WalkDir(testdata, "testdata", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path == "testdata/recordings.json" {
			return err
		}
		name := strings.TrimPrefix(path, "testdata/")
		if o := listed[name].Origin; o != "recorded" && o != "written" {
			t.Errorf("%s: origin %q in recordings.json, want recorded or written", name, o)
		}
		delete(listed, name)
		raw, err := testdata.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Equal(Scrub(raw), raw) {
			t.Errorf("%s holds a value Scrub removes", name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for name := range listed {
		t.Errorf("recordings.json lists %s, which does not exist", name)
	}
}

func TestScrub(t *testing.T) {
	in := `{"id":"msg_01","created":1767170000,"created_at":"2026-12-31T10:00:00Z","x":[{"id": "toolu_9"},{"id":"msg_01"}],"signature":"Eq==","system_fingerprint":null,"text":"id"}`
	want := `{"id":"scrubbed-1","created":0,"created_at":"2026-01-01T00:00:00Z","x":[{"id": "scrubbed-2"},{"id":"scrubbed-1"}],"signature":"scrubbed-3","system_fingerprint":null,"text":"id"}`
	got := Scrub([]byte(in))
	if string(got) != want {
		t.Errorf("Scrub =\n%s\nwant\n%s", got, want)
	}
	if again := Scrub(got); !bytes.Equal(again, got) {
		t.Errorf("scrubbing twice changed it to %s", again)
	}
}
