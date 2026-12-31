package memory

import (
	_ "embed"
	"strings"
)

// The User Profile templates servers wrote at sign-up before they stopped doing so,
// oldest first; the third is today's. `sqlmem drop-empty-profiles` recognises a
// profile nobody edited by them, so these files never change.
var (
	//go:embed templates/user_root_v1.md
	userRootTemplateV1 string
	//go:embed templates/user_root_v2.md
	userRootTemplateV2 string
)

// ProfileSection is one chunk of a User Profile: its heading and the text under it.
type ProfileSection struct{ Title, Body string }

// UneditedProfile reports whether a stored profile's sections are one of the shipped
// templates as a server wrote it for a user of this display name, in any order. lost names the
// sections whose text is already gone, as an interrupted cleanup leaves them;
// their headings must still match. Whitespace is not compared.
func UneditedProfile(displayName string, sections []ProfileSection, lost map[string]bool) bool {
	for _, tpl := range []string{userRootTemplateV1, userRootTemplateV2, userRootTemplate, UserRootTemplateFor(displayName)} {
		want := profileSections(tpl)
		if len(want) != len(sections) {
			continue
		}
		same := true
		for _, s := range sections {
			body, ok := want[squash(s.Title)]
			if !ok || (body != squash(s.Body) && !lost[s.Title]) {
				same = false
				break
			}
			delete(want, squash(s.Title)) // a heading stands for one section
		}
		if same {
			return true
		}
	}
	return false
}

// profileSections maps a template's headings to the text under each.
func profileSections(md string) map[string]string {
	out := map[string]string{}
	title, body := "", []string{}
	flush := func() {
		if title != "" {
			out[title] = squash(strings.Join(body, "\n"))
		}
	}
	for _, line := range strings.Split(md, "\n") {
		if h := strings.TrimLeft(line, "#"); h != line && strings.HasPrefix(h, " ") {
			flush()
			title, body = squash(h), nil
			continue
		}
		body = append(body, line)
	}
	flush()
	return out
}

func squash(s string) string { return strings.Join(strings.Fields(s), " ") }
