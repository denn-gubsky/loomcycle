package search

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

const tavilyDefaultEndpoint = "https://api.tavily.com/search"

// tavilyMaxResults is Tavily's documented max_results ceiling (0–20).
const tavilyMaxResults = 20

// tavilyDriver is the Tavily driver — a RAG-purpose-built search API. POST with
// the key as a Bearer token + a JSON body {query, max_results}; results under
// results[] with the snippet in the "content" field.
//
// The option names follow Tavily's API reference (docs.tavily.com
// api-reference/endpoint/search, read 2026-11-29).
type tavilyDriver struct{ base }

// NewTavily constructs the Tavily driver.
func NewTavily(opts ...Option) Provider {
	d := &tavilyDriver{}
	for _, o := range opts {
		o(&d.base)
	}
	return d
}

func (d *tavilyDriver) ID() string                  { return "tavily" }
func (d *tavilyDriver) KeyEnvName() string          { return "TAVILY_API_KEY" }
func (d *tavilyDriver) Probe(context.Context) error { return nil }

// Honours: Tavily has a news topic, a language filter, a recency window, a
// safe-search flag, phrase matching and domain lists as fields. Its country
// is a lower-case English name from a fixed list and works only on the
// general topic, so a news search or a country outside that list is
// unsupported. A custom window is day-granular (start_date / end_date), so it
// is approximated. Tavily has no paging and no UI language.
func (d *tavilyDriver) Honours(q Query) map[QueryOption]Support {
	m := map[QueryOption]Support{
		OptVertical: Native, OptLanguage: Native,
		OptFreshness: Native, OptPublishedRange: Approximated,
		OptSafeSearch: Native, OptExact: Native,
		OptIncludeDomains: Native, OptExcludeDomains: Native,
	}
	if _, ok := tavilyCountry(q); ok {
		m[OptCountry] = Native
	}
	return m
}

// tavilyCountry is the country value to send ("" for ALL, which is no
// restriction), and whether Tavily can apply the query's country at all.
func tavilyCountry(q Query) (string, bool) {
	if q.Country == "ALL" {
		return "", true
	}
	if q.IsNews() {
		return "", false // country works on topic=general only
	}
	name, ok := tavilyCountries[q.Country]
	return name, ok
}

func (d *tavilyDriver) Search(ctx context.Context, q Query, apiKey string) (Results, error) {
	text := q.Text
	if q.Exact {
		text = quotePhrase(text) // exact_match applies to the quoted phrase
	}
	max := q.MaxResults
	if max > tavilyMaxResults {
		max = tavilyMaxResults
	}
	req := map[string]any{"query": text, "max_results": max}
	if q.Exact {
		req["exact_match"] = true
	}
	if q.IsNews() {
		req["topic"] = "news"
	}
	if c, ok := tavilyCountry(q); ok && c != "" {
		req["country"] = c
	}
	if q.Language != "" {
		// language alone only boosts; filter_by_language makes it a filter, as
		// every other driver's language is.
		req["language"] = tavilyLanguage(q.Language)
		req["filter_by_language"] = true
	}
	window := false
	if q.Freshness != "" {
		req["time_range"] = string(q.Freshness)
		window = true
	}
	if !q.PublishedAfter.IsZero() {
		req["start_date"] = q.PublishedAfter.UTC().Format("2006-01-02")
		window = true
	}
	if !q.PublishedBefore.IsZero() {
		req["end_date"] = lastDay(q.PublishedBefore).Format("2006-01-02")
		window = true
	}
	// The news topic always dates its results; a dated general search must
	// ask. filter_by_published_date is not sent: it drops undated results,
	// which the circuit keeps and marks instead (RFC HK D3).
	if window && !q.IsNews() {
		req["include_published_date"] = true
	}
	if q.SafeSearch == SafeSearchModerate || q.SafeSearch == SafeSearchStrict {
		req["safe_search"] = true
	}
	if len(q.IncludeDomains) > 0 {
		req["include_domains"] = q.IncludeDomains
	}
	if len(q.ExcludeDomains) > 0 {
		req["exclude_domains"] = q.ExcludeDomains
	}
	reqBody, _ := json.Marshal(req)
	body, status, err := d.doJSON(ctx, "POST",
		firstNonEmpty(d.endpoint, tavilyDefaultEndpoint),
		map[string]string{"Authorization": "Bearer " + apiKey, "Content-Type": "application/json"},
		bytes.NewReader(reqBody))
	if err != nil {
		return Results{}, err
	}
	if status != 200 {
		return Results{}, fmt.Errorf("tavily: status %d: %s", status, truncate(body))
	}
	var parsed struct {
		Results []struct {
			Title         string   `json:"title"`
			URL           string   `json:"url"`
			Content       string   `json:"content"`
			Score         *float64 `json:"score"`
			PublishedDate *string  `json:"published_date"`
		} `json:"results"`
		Usage *struct {
			Credits *float64 `json:"credits"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return Results{}, fmt.Errorf("tavily: parse: %w", err)
	}
	out := make([]Result, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		res := Result{
			Title: r.Title, URL: r.URL, Snippet: r.Content,
			SourceHost: hostOf(r.URL), Score: r.Score,
		}
		if r.PublishedDate != nil {
			res.PublishedAt = parseTime(*r.PublishedDate)
		}
		out = append(out, res)
	}
	res := Results{Provider: "tavily", Results: out, Raw: body}
	if parsed.Usage != nil && parsed.Usage.Credits != nil {
		res.Usage = &Usage{Credits: parsed.Usage.Credits}
	}
	return res, nil
}

// tavilyLanguage is the language as Tavily takes it: an ISO 639-1 code, with
// a region only for Chinese ("zh-cn", "zh-tw"), as its reference shows. A
// region elsewhere ("uk-UA") is dropped, not sent as a value Tavily may refuse.
func tavilyLanguage(s string) string {
	l := strings.ToLower(s)
	if lang, _, ok := strings.Cut(l, "-"); ok && lang != "zh" {
		return lang
	}
	return l
}

// tavilyCountries maps ISO 3166-1 alpha-2 codes to Tavily's country enum, the
// lower-case English names its reference lists (read 2026-11-29). A code that
// is not here is unsupported, never guessed.
var tavilyCountries = map[string]string{
	"AF": "afghanistan", "AL": "albania", "DZ": "algeria", "AD": "andorra", "AO": "angola",
	"AR": "argentina", "AM": "armenia", "AU": "australia", "AT": "austria", "AZ": "azerbaijan",
	"BS": "bahamas", "BH": "bahrain", "BD": "bangladesh", "BB": "barbados", "BY": "belarus",
	"BE": "belgium", "BZ": "belize", "BJ": "benin", "BT": "bhutan", "BO": "bolivia",
	"BA": "bosnia and herzegovina", "BW": "botswana", "BR": "brazil", "BN": "brunei", "BG": "bulgaria",
	"BF": "burkina faso", "BI": "burundi", "KH": "cambodia", "CM": "cameroon", "CA": "canada",
	"CV": "cape verde", "CF": "central african republic", "TD": "chad", "CL": "chile", "CN": "china",
	"CO": "colombia", "KM": "comoros", "CG": "congo", "CR": "costa rica", "HR": "croatia",
	"CU": "cuba", "CY": "cyprus", "CZ": "czech republic", "DK": "denmark", "DJ": "djibouti",
	"DO": "dominican republic", "EC": "ecuador", "EG": "egypt", "SV": "el salvador", "GQ": "equatorial guinea",
	"ER": "eritrea", "EE": "estonia", "ET": "ethiopia", "FJ": "fiji", "FI": "finland",
	"FR": "france", "GA": "gabon", "GM": "gambia", "GE": "georgia", "DE": "germany",
	"GH": "ghana", "GR": "greece", "GT": "guatemala", "GN": "guinea", "HT": "haiti",
	"HN": "honduras", "HU": "hungary", "IS": "iceland", "IN": "india", "ID": "indonesia",
	"IR": "iran", "IQ": "iraq", "IE": "ireland", "IL": "israel", "IT": "italy",
	"JM": "jamaica", "JP": "japan", "JO": "jordan", "KZ": "kazakhstan", "KE": "kenya",
	"KW": "kuwait", "KG": "kyrgyzstan", "LV": "latvia", "LB": "lebanon", "LS": "lesotho",
	"LR": "liberia", "LY": "libya", "LI": "liechtenstein", "LT": "lithuania", "LU": "luxembourg",
	"MG": "madagascar", "MW": "malawi", "MY": "malaysia", "MV": "maldives", "ML": "mali",
	"MT": "malta", "MR": "mauritania", "MU": "mauritius", "MX": "mexico", "MD": "moldova",
	"MC": "monaco", "MN": "mongolia", "ME": "montenegro", "MA": "morocco", "MZ": "mozambique",
	"MM": "myanmar", "NA": "namibia", "NP": "nepal", "NL": "netherlands", "NZ": "new zealand",
	"NI": "nicaragua", "NE": "niger", "NG": "nigeria", "KP": "north korea", "MK": "north macedonia",
	"NO": "norway", "OM": "oman", "PK": "pakistan", "PA": "panama", "PG": "papua new guinea",
	"PY": "paraguay", "PE": "peru", "PH": "philippines", "PL": "poland", "PT": "portugal",
	"QA": "qatar", "RO": "romania", "RU": "russia", "RW": "rwanda", "SA": "saudi arabia",
	"SN": "senegal", "RS": "serbia", "SG": "singapore", "SK": "slovakia", "SI": "slovenia",
	"SO": "somalia", "ZA": "south africa", "KR": "south korea", "SS": "south sudan", "ES": "spain",
	"LK": "sri lanka", "SD": "sudan", "SE": "sweden", "CH": "switzerland", "SY": "syria",
	"TW": "taiwan", "TJ": "tajikistan", "TZ": "tanzania", "TH": "thailand", "TG": "togo",
	"TT": "trinidad and tobago", "TN": "tunisia", "TR": "turkey", "TM": "turkmenistan", "UG": "uganda",
	"UA": "ukraine", "AE": "united arab emirates", "GB": "united kingdom", "US": "united states", "UY": "uruguay",
	"UZ": "uzbekistan", "VE": "venezuela", "VN": "vietnam", "YE": "yemen", "ZM": "zambia",
	"ZW": "zimbabwe",
}
