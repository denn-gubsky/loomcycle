package erasure

import (
	"regexp"
	"strings"
)

var clearStmt = regexp.MustCompile(`(?s)UPDATE (\w+) SET (.*?)\s+WHERE`)

// DocumentPlaneClears is every table.column of the document plane that this
// package's statements write when they clear a subject.
func DocumentPlaneClears() (map[string]bool, error) {
	names, err := documentNameStmts("alice")
	if err != nil {
		return nil, err
	}
	stmts := append(names, syncBindingStmts("acme", "alice")...)
	stmts = append(stmts, docPlaneStmt{clear: renderActorClear}, docPlaneStmt{clear: pictureRequestClear})
	out := map[string]bool{}
	for _, st := range stmts {
		m := clearStmt.FindStringSubmatch(st.clear)
		if m == nil {
			continue
		}
		for _, set := range strings.Split(m[2], ", ") {
			if column, _, ok := strings.Cut(set, " = "); ok {
				out[m[1]+"."+column] = true
			}
		}
	}
	return out, nil
}
