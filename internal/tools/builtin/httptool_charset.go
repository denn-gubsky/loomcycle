package builtin

import (
	"bytes"
	"mime"
	"regexp"
	"strings"

	"golang.org/x/net/html/charset"
	"golang.org/x/text/encoding"
)

// charsetSniffBytes is how much of a text body is searched for an XML prolog
// or an HTML <meta> charset: the 1 KiB the HTML encoding sniffing algorithm
// uses.
const charsetSniffBytes = 1024

var (
	// xmlPrologEncoding is the encoding pseudo-attribute of an XML
	// declaration, which may only open the document.
	xmlPrologEncoding = regexp.MustCompile(`^\s*<\?xml\s[^>]*?encoding\s*=\s*["']([A-Za-z0-9._:-]+)["']`)
	// htmlMetaCharset covers both <meta charset="x"> and the http-equiv form,
	// whose content attribute reads "text/html; charset=x".
	htmlMetaCharset = regexp.MustCompile(`(?i)<meta\s[^>]*?charset\s*=\s*["']?\s*([A-Za-z0-9._:-]+)`)
)

// textEncoding is the encoding a text body declares, when it is not UTF-8:
// the Content-Type charset first, then (a body opening with an XML
// declaration) the prolog's encoding, then (HTML) a <meta> charset in head.
// It returns nil when nothing is declared, the label is unknown, or the
// declaration is UTF-8, so such a body goes through as it always did. A body
// that is not text is never decoded (RFC HO D2).
func textEncoding(contentType string, head []byte) (encoding.Encoding, string) {
	mt, params, err := mime.ParseMediaType(contentType)
	if err != nil || !decodableTextType(mt) {
		return nil, ""
	}
	if len(head) > charsetSniffBytes {
		head = head[:charsetSniffBytes]
	}
	label := params["charset"]
	if label == "" {
		// A feed is often served as text/xml or even text/plain; the prolog
		// is unambiguous wherever it appears, so it is read for any text type.
		if m := xmlPrologEncoding.FindSubmatch(bytes.TrimPrefix(head, []byte("\xef\xbb\xbf"))); m != nil {
			label = string(m[1])
		}
	}
	if label == "" && (mt == "text/html" || mt == "application/xhtml+xml") {
		if m := htmlMetaCharset.FindSubmatch(head); m != nil {
			label = string(m[1])
		}
	}
	if label == "" {
		return nil, ""
	}
	e, name := charset.Lookup(label)
	// "replacement" is WHATWG's sink for encodings unsafe to decode
	// (ISO-2022-KR and kin): it would turn the whole body into U+FFFD.
	if e == nil || name == "utf-8" || name == "replacement" {
		return nil, ""
	}
	return e, name
}

// decodableTextType is the set of media types whose bytes are text in a
// declared charset (RFC HO §3.2).
func decodableTextType(mt string) bool {
	switch {
	case strings.HasPrefix(mt, "text/"), strings.HasSuffix(mt, "+xml"):
		return true
	}
	switch mt {
	case "application/xml", "application/json", "application/javascript":
		return true
	}
	return false
}
