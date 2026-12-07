package i18n

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"testing"
)

func TestPick_TheCookieWinsOverTheBrowser(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Accept-Language", "uk-UA,uk;q=0.9")
	r.AddCookie(&http.Cookie{Name: CookieName, Value: "ru"})
	if got := Pick(r); got != Ru {
		t.Fatalf("Pick = %q, want ru", got)
	}
}

func TestPick_FollowsAcceptLanguageWithoutACookie(t *testing.T) {
	for header, want := range map[string]Lang{
		"uk-UA,uk;q=0.9,en;q=0.8": Uk,
		"de-DE,ru;q=0.7":          Ru,
		"en-GB,uk;q=0.5":          En,
		"ru;q=0.2,uk;q=0.9":       Uk, // q-values, not order
		"de-DE,fr;q=0.8":          En,
		"be-BY":                   En, // no guess from a related language
		"":                        En,
		"not a header ;;; q=x,,,": En,
	} {
		r := httptest.NewRequest("GET", "/", nil)
		if header != "" {
			r.Header.Set("Accept-Language", header)
		}
		if got := Pick(r); got != want {
			t.Errorf("Accept-Language %q: Pick = %q, want %q", header, got, want)
		}
	}
}

func TestPick_IgnoresACookieNamingNoLanguageOfOurs(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Accept-Language", "uk")
	r.AddCookie(&http.Cookie{Name: CookieName, Value: "de"})
	if got := Pick(r); got != Uk {
		t.Fatalf("Pick = %q, want uk", got)
	}
}

func TestMessages_EveryLanguageHasEveryKeyAndPlaceholder(t *testing.T) {
	ph := regexp.MustCompile(`\{[a-z]+\}`)
	for key, en := range messages[En] {
		want := ph.FindAllString(en, -1)
		sort.Strings(want)
		for _, l := range supported[1:] {
			msg, ok := messages[l][key]
			if !ok || msg == "" {
				t.Errorf("%s: %s missing", l, key)
				continue
			}
			if msg == en {
				t.Errorf("%s: %s is the English text", l, key)
			}
			got := ph.FindAllString(msg, -1)
			sort.Strings(got)
			if len(got) != len(want) || (len(got) > 0 && got[0] != want[0]) {
				t.Errorf("%s: %s placeholders %v, English has %v", l, key, got, want)
			}
		}
	}
	for _, l := range supported[1:] {
		for key := range messages[l] {
			if _, ok := messages[En][key]; !ok {
				t.Errorf("%s: %s is not in the English table", l, key)
			}
		}
	}
}

func TestT_FillsPlaceholdersAndFallsBackToEnglish(t *testing.T) {
	if got := T(Uk, "oauth.tenant.body", "label", "Acme"); got != "Застосунок Acme виконує вхід лише для людей організації, яка його зареєструвала." {
		t.Errorf("T = %q", got)
	}
	if got := T(Lang("de"), "oauth.home"); got != "Go to loomcycle" {
		t.Errorf("T(de) = %q, want the English", got)
	}
}
