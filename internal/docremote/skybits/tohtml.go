package skybits

import (
	"bytes"
	"fmt"
	"html"
	"regexp"
	"strings"

	"github.com/yuin/goldmark"
	gast "github.com/yuin/goldmark/ast"
	east "github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"

	"github.com/denn-gubsky/loomcycle/internal/docremote/embed"
)

// MaxMarkdownBytes bounds the Markdown ToHTML renders.
const MaxMarkdownBytes = 8 << 20

// md renders GitHub-flavoured Markdown (tables, strikethrough, task lists) as
// Skybits takes it. Raw HTML in the Markdown is never passed on (goldmark's
// default): a chunk's text goes out as text, whoever wrote it.
var md = goldmark.New(
	goldmark.WithExtensions(east.Table, east.Strikethrough, east.TaskList),
	goldmark.WithParserOptions(embed.Parser(), parser.WithASTTransformers(util.Prioritized(skybitsShape{}, 100))),
	goldmark.WithRendererOptions(renderer.WithNodeRenderers(util.Prioritized(skybitsRender{}, 100))),
)

// ToHTML renders a chunk's Markdown as HTML for Skybits.
func ToHTML(src string) (string, error) {
	if len(src) > MaxMarkdownBytes {
		return "", fmt.Errorf("skybits: the text is over %d bytes", MaxMarkdownBytes)
	}
	var b bytes.Buffer
	if err := md.Convert([]byte(src), &b); err != nil {
		return "", fmt.Errorf("skybits: render Markdown: %w", err)
	}
	out := strings.ReplaceAll(b.String(), "<!-- raw HTML omitted -->", "")
	out = urlAttrRe.ReplaceAllStringFunc(out, func(m string) string {
		i := strings.IndexByte(m, '"') + 1
		return m[:i] + embed.EscapeURL(m[i:])
	})
	return strings.TrimSpace(out), nil
}

// urlAttrRe is a URL in goldmark's output up to an IPv6 host, whose brackets
// goldmark escapes. Text cannot match: it holds no plain quote.
var urlAttrRe = regexp.MustCompile(` (?:href|src)="[A-Za-z][A-Za-z0-9+.-]*://[^/?#"]*%5[Dd]`)

// SectionHTML is a whole section: its heading at level (clamped to 1..6), then
// its body.
func SectionHTML(level int, title, body string) (string, error) {
	level = min(max(level, 1), 6)
	h, err := ToHTML(body)
	if err != nil {
		return "", err
	}
	head := fmt.Sprintf("<h%d>%s</h%d>", level, html.EscapeString(collapseSpace(strings.TrimSpace(title))), level)
	if h == "" {
		return head, nil
	}
	return head + "\n" + h, nil
}

// Canonical is a Markdown text as it reads back after a trip to Skybits: the
// form a sync compares in. A text that cannot be rendered is its own form.
func Canonical(src string) string {
	h, err := ToHTML(src)
	if err != nil {
		return strings.TrimSpace(src)
	}
	out, err := ToMarkdown(h)
	if err != nil {
		return strings.TrimSpace(src)
	}
	return out
}

// CanonicalTitle is a heading as it reads back: plain text, spaces collapsed.
func CanonicalTitle(t string) string { return collapseSpace(strings.TrimSpace(t)) }

// skybitsShape marks task lists the way Skybits keeps them
// (`<ul data-type="tasklist">`, `<li data-checked>`), and turns an image whose
// source is not an http(s) URL into its alt text: Skybits cannot fetch a
// loomcycle chunk image, and an image must first be uploaded there.
type skybitsShape struct{}

func (skybitsShape) Transform(doc *gast.Document, reader text.Reader, _ parser.Context) {
	src := reader.Source()
	var images []*gast.Image
	_ = gast.Walk(doc, func(n gast.Node, entering bool) (gast.WalkStatus, error) {
		if !entering {
			return gast.WalkContinue, nil
		}
		switch v := n.(type) {
		case *extast.TaskCheckBox:
			li := v.Parent()
			for li != nil && li.Kind() != gast.KindListItem {
				li = li.Parent()
			}
			if li == nil {
				return gast.WalkContinue, nil
			}
			checked := "false"
			if v.IsChecked {
				checked = "true"
			}
			li.SetAttributeString("data-checked", []byte(checked))
			if l := li.Parent(); l != nil {
				l.SetAttributeString("data-type", []byte("tasklist"))
			}
		case *gast.Image:
			d := string(v.Destination)
			if !strings.HasPrefix(d, "https://") && !strings.HasPrefix(d, "http://") {
				images = append(images, v)
			}
		}
		return gast.WalkContinue, nil
	})
	for _, im := range images {
		alt := string(im.Text(src)) //nolint:staticcheck // the alt text as goldmark collects it
		if p := im.Parent(); p != nil {
			p.ReplaceChild(p, im, gast.NewString([]byte(alt)))
		}
	}
}

// skybitsRender drops the checkbox goldmark draws for a task item: the item's
// data-checked attribute carries it, and Skybits draws its own.
type skybitsRender struct{}

func (skybitsRender) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(extast.KindTaskCheckBox, func(w util.BufWriter, _ []byte, _ gast.Node, _ bool) (gast.WalkStatus, error) {
		return gast.WalkContinue, nil
	})
}
