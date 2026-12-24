package connector

import (
	"errors"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

func TestAnswerForInterrupt_SpellsAnOfferedActionAndRefusesTheRest(t *testing.T) {
	brk := store.InterruptRow{WalkPause: &store.WalkPause{Type: store.WalkPauseBreakpoint, Pending: 3,
		Answers: []string{"continue", "release", "abort"}}}
	capped := store.InterruptRow{WalkPause: &store.WalkPause{Type: store.WalkPauseIterationCap, RerouteTo: []string{"draft"},
		Answers: []string{"continue", "reroute", "abort"}}}
	whole := store.InterruptRow{WalkPause: &store.WalkPause{Type: store.WalkPauseBreakpoint, Pending: 3,
		Answers: []string{"continue", "abort"}}}
	plain := store.InterruptRow{}

	for name, tc := range map[string]struct {
		row    store.InterruptRow
		answer string
		act    InterruptAction
		want   string // "" = refused
	}{
		"a text answer is untouched": {brk, "release:9", InterruptAction{}, "release:9"},
		"continue":                   {brk, "", InterruptAction{Action: "continue"}, "continue"},
		"abort":                      {capped, "", InterruptAction{Action: "abort"}, "abort"},
		"release":                    {brk, "", InterruptAction{Action: "release", Count: 3}, "release:3"},
		"reroute":                    {capped, "", InterruptAction{Action: "reroute", State: "draft"}, "reroute:draft"},

		"release without a count":              {brk, "", InterruptAction{Action: "release"}, ""},
		"release of too many":                  {brk, "", InterruptAction{Action: "release", Count: 4}, ""},
		"release of a negative":                {brk, "", InterruptAction{Action: "release", Count: -1}, ""},
		"reroute to an unknown":                {capped, "", InterruptAction{Action: "reroute", State: "nope"}, ""},
		"reroute without a state":              {capped, "", InterruptAction{Action: "reroute"}, ""},
		"an action not offered":                {brk, "", InterruptAction{Action: "reroute", State: "draft"}, ""},
		"an unknown action":                    {brk, "", InterruptAction{Action: "contineu"}, ""},
		"action and answer":                    {brk, "continue", InterruptAction{Action: "continue"}, ""},
		"a count without its action":           {brk, "", InterruptAction{Count: 1}, ""},
		"a count on continue":                  {brk, "", InterruptAction{Action: "continue", Count: 1}, ""},
		"a state on abort":                     {capped, "", InterruptAction{Action: "abort", State: "draft"}, ""},
		"release in words where there is none": {whole, " Release:1", InterruptAction{}, ""},
		"release where there is none":          {whole, "", InterruptAction{Action: "release", Count: 1}, ""},
		"other words where there is none":      {whole, "stop", InterruptAction{}, "stop"},
		"an ordinary question":                 {plain, "", InterruptAction{Action: "continue"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := AnswerForInterrupt(tc.row, tc.answer, tc.act)
			if got != tc.want || (tc.want == "") != errors.Is(err, ErrInterruptInvalidAnswer) {
				t.Errorf("= %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
