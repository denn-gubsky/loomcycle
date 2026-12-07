// Package i18n words the few pages the Go server renders itself (RFC HQ P10)
// in the Web UI's languages: English, Ukrainian and Russian. Everything else a
// person reads is the React app's, with its own catalogs (web/src/i18n).
//
// The language is the one the reader chose in the Web UI (the loomcycle.lang
// cookie it sets), else the browser's Accept-Language, else English: the same
// order the Web UI follows with navigator.languages (web/src/i18n/language.ts).
package i18n

import (
	"net/http"
	"strings"

	"golang.org/x/text/language"
)

// Lang is a language the server pages are worded in.
type Lang string

const (
	En Lang = "en"
	Uk Lang = "uk"
	Ru Lang = "ru"
)

// CookieName is the cookie the Web UI's language menu sets
// (web/src/i18n/language.ts COOKIE_NAME).
const CookieName = "loomcycle.lang"

// supported lists the languages, English first.
var supported = []Lang{En, Uk, Ru}

func parse(v string) (Lang, bool) {
	for _, l := range supported {
		if strings.EqualFold(v, string(l)) {
			return l, true
		}
	}
	return "", false
}

// Pick is the language to word a page for r in: the reader's choice, else the
// first of the browser's preferred languages the pages have, else English.
func Pick(r *http.Request) Lang {
	if c, err := r.Cookie(CookieName); err == nil {
		if l, ok := parse(c.Value); ok {
			return l
		}
	}
	return fromAcceptLanguage(r.Header.Get("Accept-Language"))
}

func fromAcceptLanguage(header string) Lang {
	if header == "" {
		return En
	}
	tags, _, err := language.ParseAcceptLanguage(header)
	if err != nil || len(tags) == 0 {
		return En
	}
	// ParseAcceptLanguage orders the tags by q-value. Each is matched by its
	// base language only ("uk-UA" is uk): a matcher would also map, say,
	// Belarusian to Russian, a guess the reader did not make.
	for _, tag := range tags {
		base, _ := tag.Base()
		if l, ok := parse(base.String()); ok {
			return l
		}
	}
	return En
}

// T is the message key in l, with each {name} replaced by its value from
// args (name, value, name, value …). A key missing in l falls back to English;
// a key missing everywhere is returned as it is, which a test forbids.
func T(l Lang, key string, args ...string) string {
	msg, ok := messages[l][key]
	if !ok {
		msg, ok = messages[En][key]
	}
	if !ok {
		return key
	}
	for i := 0; i+1 < len(args); i += 2 {
		msg = strings.ReplaceAll(msg, "{"+args[i]+"}", args[i+1])
	}
	return msg
}
