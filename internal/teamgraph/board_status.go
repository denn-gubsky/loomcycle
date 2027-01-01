package teamgraph

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxBoardStatusBytes bounds a state's board_status: it is a board's column
// name, not text.
const MaxBoardStatusBytes = 64

// validateBoardStatus checks each state's `board_status`. One that is another
// state's id is refused: a chunk holding it could then mean either state.
func validateBoardStatus(out *issues, d Definition, states map[string]State) {
	for i, s := range d.States {
		v := s.BoardStatus
		if v == "" {
			continue
		}
		at := statePath(i) + ".board_status"
		if len(v) > MaxBoardStatusBytes || !utf8.ValidString(v) || strings.TrimSpace(v) != v ||
			strings.ContainsFunc(v, func(r rune) bool { return !unicode.IsPrint(r) }) {
			out.add(&Issue{Path: at, State: s.ID,
				Msg: fmtBoardStatus(s.ID, "must be 1 to 64 bytes of printable text with no space at either end")})
			continue
		}
		if _, other := states[v]; other && v != s.ID {
			out.add(&Issue{Path: at, State: s.ID,
				Msg: fmtBoardStatus(s.ID, "is the id of another state, so a chunk with that status could mean either; use another name")})
		}
	}
}

func fmtBoardStatus(state, what string) string {
	return fmt.Sprintf("team definition: state %q `board_status` %s", state, what)
}
