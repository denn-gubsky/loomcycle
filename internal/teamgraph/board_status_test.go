package teamgraph

import (
	"strings"
	"testing"
)

func boardTeam(dev, rev, qa string) string {
	return `{"entry":"dev","states":[{"state":"dev"` + dev + `,"handler":{"kind":"agent","agent":"x"}},` +
		`{"state":"rev"` + rev + `,"handler":{"kind":"agent","agent":"x"}},{"state":"qa"` + qa + `,"handler":{"kind":"agent","agent":"x"}},` +
		`{"state":"done","handler":{"kind":"terminal"}}],"transitions":[{"from":"dev","to":"rev","on":"success"},` +
		`{"from":"rev","to":"qa","on":"success"},{"from":"qa","to":"done","on":"success"}]}`
}

const mapped = `,"board_status":"review"`

func TestStateOnBoard_ResumesAtTheFirstStateTheStatusStandsFor(t *testing.T) {
	raw := boardTeam(`,"board_status":"in progress"`, mapped, mapped)
	d := mustParse(t, raw)
	if is := KeyIssues([]byte(raw), &d, nil); len(is) != 0 {
		t.Fatalf("key issues %v", is)
	}
	if err := Validate(d); err != nil {
		t.Fatal(err)
	}
	for status, want := range map[string]string{
		"in progress": "dev", "review": "rev", "done": "done",
		"qa": "qa", "dev": "dev", // written before the mapping
		"": "", "archived": "",
	} {
		if s, ok := StateOnBoard(d, status); s.ID != want || ok != (want != "") {
			t.Errorf("status %q resumes at %q (%v), want %q", status, s.ID, ok, want)
		}
	}
}

func TestValidate_BoardStatusThatIsAnotherStatesIDIsRefused(t *testing.T) {
	for _, v := range []string{"qa", strings.Repeat("x", 65), " review", "a\\nb"} {
		found := false
		for _, is := range ValidateAll(mustParse(t, boardTeam(`,"board_status":"`+v+`"`, "", ""))) {
			found = found || is.Path == "states[0].board_status" && is.State == "dev"
		}
		if !found {
			t.Errorf("board_status %q was accepted", v)
		}
	}
	if err := Validate(mustParse(t, boardTeam(`,"board_status":"dev"`, "", ""))); err != nil {
		t.Errorf("a state's own id: %v", err)
	}
}

// recordedBoardlessHash is Sign("t", …) of boardTeam with no board_status, as
// it was before the field existed.
const recordedBoardlessHash = "sha256:c04b6f121d120a5c727ab7d28f96c7095576ce0a8f38c6ab6708bbf4339f2a49"

func TestSign_BoardStatusIsContentAndItsAbsenceKeepsTheRecordedHash(t *testing.T) {
	if got := Sign("t", mustParse(t, boardTeam("", "", ""))); got != recordedBoardlessHash {
		t.Errorf("a definition without the field hashes %s, recorded %s", got, recordedBoardlessHash)
	}
	if Sign("t", mustParse(t, boardTeam("", mapped, ""))) == recordedBoardlessHash {
		t.Error("setting board_status did not change the hash")
	}
}
