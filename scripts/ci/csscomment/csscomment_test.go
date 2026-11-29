// Package csscomment checks that no stylesheet loomcycle ships closes a comment
// early.
package csscomment

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// strayClose returns the 1-based line of the first "*/" that sits outside a
// comment and a string, or 0. A "*/" written inside a comment's prose (it was
// "--lc-text-*/--lc-font-mono") closes the comment there; the comment's real
// "*/" is then left outside one, which is what this finds. Vite's CSS pipeline
// tolerated it, Next.js (Turbopack's lightningcss) failed the host's build.
func strayClose(src string) (line int, unterminated bool) {
	line = 1
	inComment := false
	var quote byte
	for i := 0; i < len(src); i++ {
		c := src[i]
		if c == '\n' {
			line++
		}
		switch {
		case inComment:
			if c == '*' && i+1 < len(src) && src[i+1] == '/' {
				inComment = false
				i++
			}
		case quote != 0:
			if c == '\\' && i+1 < len(src) {
				if src[i+1] == '\n' {
					line++
				}
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '/' && i+1 < len(src) && src[i+1] == '*':
			inComment = true
			i++
		case c == '*' && i+1 < len(src) && src[i+1] == '/':
			return line, false
		}
	}
	return 0, inComment
}

func TestStrayClose_FindsAnEarlyClosedComment(t *testing.T) {
	src := "/* tokens --lc-text-*/--lc-font-mono) here */\n.a { color: red; }\n"
	if line, _ := strayClose(src); line != 1 {
		t.Fatalf("strayClose = %d, want 1", line)
	}
	ok := "/* tokens --lc-text-* and --lc-font-mono */\n.a { content: \"*/\"; }\n"
	if line, unterminated := strayClose(ok); line != 0 || unterminated {
		t.Fatalf("strayClose(ok) = %d, %v, want 0, false", line, unterminated)
	}
}

// TestShippedStylesheets_NoCommentClosesEarly walks the stylesheets of every
// published package and the Web UI.
func TestShippedStylesheets_NoCommentClosesEarly(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	checked := 0
	for _, dir := range []string{"packages", "web/src"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && (d.Name() == "node_modules" || d.Name() == "dist") {
				return filepath.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(path, ".css") {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			checked++
			rel, _ := filepath.Rel(root, path)
			if line, unterminated := strayClose(string(b)); line != 0 {
				t.Errorf("%s:%d: \"*/\" outside a comment — a comment closed early (a \"*/\" inside its text?)", rel, line)
			} else if unterminated {
				t.Errorf("%s: comment never closed", rel)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if checked < 5 {
		t.Fatalf("checked only %d stylesheets; the walk is not finding them", checked)
	}
}
