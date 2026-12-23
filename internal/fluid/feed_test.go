package fluid

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestParseFeeds_ReadsAChannelFeed(t *testing.T) {
	feeds, err := ParseFeeds(json.RawMessage(`{"scores": {"channel": "football-live",
		"pick": {"home": "/home", "away": "/away"}, "into": "/match",
		"append": {"from": "/minute", "into": "/series/minute", "max": 90},
		"stale_after_s": 120, "replay": false}}`), FeedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f := feeds["scores"]
	if f.Channel != "football-live" || f.Into != "/match" || f.Append.Max != 90 || f.StaleAfterS != 120 || f.Replays() {
		t.Fatalf("feed = %+v", f)
	}
	if got := f.Pointers(); len(got) != 2 || got[0] != "/match" || got[1] != "/series/minute" {
		t.Fatalf("pointers = %v", got)
	}
}

func TestParseFeeds_ReadsARouteFeed(t *testing.T) {
	feeds, err := ParseFeeds(json.RawMessage(`{"kyiv": {"route": "open-meteo",
		"path": "v1/forecast?latitude=50.45&current=temperature_2m", "every_s": 300,
		"pick": {"temp": "/current/temperature_2m"}, "into": "/weather/kyiv"}}`), FeedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f := feeds["kyiv"]
	if !f.Polls() || f.Route != "open-meteo" || f.Path != "v1/forecast?latitude=50.45&current=temperature_2m" || f.Interval() != 300*time.Second {
		t.Fatalf("feed = %+v", f)
	}
	if got := f.staleAfter(); got != 900 {
		t.Fatalf("stale after = %d, want three intervals (900)", got)
	}
}

func TestParseFeeds_ReadsAnMCPFeed(t *testing.T) {
	feeds, err := ParseFeeds(json.RawMessage(`{"flight": {"mcp": {"server": "flights", "tool": "status", "args": {"flight": "LH1490"}},
		"every_s": 60, "pick": {"gate": "/gate", "eta": "/estimated_arrival"}, "into": "/flight"}}`), FeedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f := feeds["flight"]
	if f.MCP == nil || f.MCP.Server != "flights" || f.MCP.Tool != "status" || string(f.MCP.Args) != `{"flight": "LH1490"}` {
		t.Fatalf("mcp = %+v", f.MCP)
	}
	if !f.Polls() || f.Interval() != time.Minute {
		t.Fatalf("polls = %v, interval = %v", f.Polls(), f.Interval())
	}
	if got := f.staleAfter(); got != 180 {
		t.Fatalf("stale after = %d, want three intervals", got)
	}
	// args may be left out: the tool is called with {}.
	if _, err := ParseFeeds(json.RawMessage(`{"a": {"mcp": {"server": "s", "tool": "t"}, "every_s": 10, "pick": "/x", "into": "/y"}}`), FeedOptions{}); err != nil {
		t.Fatalf("no args: %v", err)
	}
}

func TestParseFeeds_RefusesMCPArgsOverTheBound(t *testing.T) {
	big := `{"k": "` + strings.Repeat("x", MaxFeedArgsBytes) + `"}`
	_, err := ParseFeeds(json.RawMessage(`{"a": {"mcp": {"server": "s", "tool": "t", "args": `+big+`}, "every_s": 60, "pick": "/x", "into": "/y"}}`), FeedOptions{})
	if DataErrorCode(err) != FeedCodeInvalid || !strings.Contains(err.Error(), "mcp.args") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseFeeds_TheIntervalFloorIsTheOperators(t *testing.T) {
	raw := json.RawMessage(`{"a": {"route": "r", "every_s": 3, "pick": "/x", "into": "/y"}}`)
	if _, err := ParseFeeds(raw, FeedOptions{}); DataErrorCode(err) != FeedCodeInvalid {
		t.Fatalf("every_s 3 under the default floor: err = %v", err)
	}
	if _, err := ParseFeeds(raw, FeedOptions{MinIntervalS: 2}); err != nil {
		t.Fatalf("every_s 3 over a floor of 2: %v", err)
	}
	// A floor set under the least is held to it.
	low := json.RawMessage(`{"a": {"route": "r", "every_s": 1, "pick": "/x", "into": "/y"}}`)
	if _, err := ParseFeeds(low, FeedOptions{MinIntervalS: 1}); DataErrorCode(err) != FeedCodeInvalid {
		t.Fatalf("every_s 1: err = %v, want refused under the least floor of 2", err)
	}
}

func TestApplyFeedFailure_WritesTheErrorAsStatusAndKeepsTheValues(t *testing.T) {
	f := Feed{Route: "r", EveryS: 60, Pick: json.RawMessage(`"/t"`), Into: "/temp"}
	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	ok, err := ApplyFeedMessage(Data{}, "w", f, []byte(`{"t": 4}`), t0, DataOptions{})
	if err != nil || ok.Err != nil {
		t.Fatalf("err = %v / %v", err, ok.Err)
	}
	fail, err := ApplyFeedFailure(ok.Data, "w", f, "upstream answered 503", t0.Add(time.Minute), DataOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if fail.Err == nil || fail.Status.OK || fail.Status.Error != "upstream answered 503" {
		t.Fatalf("status = %+v, err = %v", fail.Status, fail.Err)
	}
	if fail.Status.LastOK != FeedTime(t0) || fail.Status.StaleAfterS != 180 {
		t.Fatalf("status = %+v, want last_ok kept and stale after three intervals", fail.Status)
	}
	if v := fmt.Sprint(fail.Data.Values["temp"]); v != "4" {
		t.Fatalf("temp = %v, want the last value kept", v)
	}
}

func TestParseFeeds_EmptyObjectIsNoFeeds(t *testing.T) {
	feeds, err := ParseFeeds(json.RawMessage(`{}`), FeedOptions{})
	if err != nil || len(feeds) != 0 {
		t.Fatalf("feeds = %v, err = %v", feeds, err)
	}
}

func TestParseFeeds_RefusesWhatCannotRun(t *testing.T) {
	cases := map[string]struct{ raw, code string }{
		"null":            {`null`, FeedCodeInvalid},
		"array":           {`[]`, FeedCodeInvalid},
		"no source":       {`{"a": {"pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"two sources":     {`{"a": {"channel": "c", "route": "r", "every_s": 60, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"channel every_s": {`{"a": {"channel": "c", "pick": "/x", "into": "/y", "every_s": 60}}`, FeedCodeInvalid},
		"channel path":    {`{"a": {"channel": "c", "path": "v1", "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"route no every":  {`{"a": {"route": "r", "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"route too often": {`{"a": {"route": "r", "every_s": 9, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"route too rare":  {`{"a": {"route": "r", "every_s": 86401, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"route replay":    {`{"a": {"route": "r", "every_s": 60, "replay": true, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"route bad name":  {`{"a": {"route": "Open_Meteo", "every_s": 60, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"path absolute":   {`{"a": {"route": "r", "path": "/v1", "every_s": 60, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"path url":        {`{"a": {"route": "r", "path": "https://evil.test/", "every_s": 60, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"path dotdot":     {`{"a": {"route": "r", "path": "v1/../admin", "every_s": 60, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"path space":      {`{"a": {"route": "r", "path": "v1/a b", "every_s": 60, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"mcp no server":   {`{"a": {"mcp": {"tool": "t"}, "every_s": 60, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"mcp no tool":     {`{"a": {"mcp": {"server": "s"}, "every_s": 60, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"mcp empty":       {`{"a": {"mcp": {}, "every_s": 60, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"mcp space name":  {`{"a": {"mcp": {"server": "s", "tool": "a b"}, "every_s": 60, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"mcp args array":  {`{"a": {"mcp": {"server": "s", "tool": "t", "args": [1]}, "every_s": 60, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"mcp args string": {`{"a": {"mcp": {"server": "s", "tool": "t", "args": "x"}, "every_s": 60, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"mcp unknown key": {`{"a": {"mcp": {"server": "s", "tool": "t", "method": "GET"}, "every_s": 60, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"mcp no every":    {`{"a": {"mcp": {"server": "s", "tool": "t"}, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"mcp too often":   {`{"a": {"mcp": {"server": "s", "tool": "t"}, "every_s": 9, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"mcp path":        {`{"a": {"mcp": {"server": "s", "tool": "t"}, "path": "v1", "every_s": 60, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"mcp replay":      {`{"a": {"mcp": {"server": "s", "tool": "t"}, "replay": true, "every_s": 60, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"mcp and route":   {`{"a": {"mcp": {"server": "s", "tool": "t"}, "route": "r", "every_s": 60, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"mcp server __":   {`{"a": {"mcp": {"server": "a__b", "tool": "c"}, "every_s": 60, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"mcp and channel": {`{"a": {"mcp": {"server": "s", "tool": "t"}, "channel": "c", "every_s": 60, "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"unknown key":     {`{"a": {"channel": "c", "pick": "/x", "into": "/y", "every_s": 5}}`, FeedCodeInvalid},
		"pick no into":    {`{"a": {"channel": "c", "pick": "/x"}}`, FeedCodeInvalid},
		"writes nothing":  {`{"a": {"channel": "c"}}`, FeedCodeInvalid},
		"into root":       {`{"a": {"channel": "c", "pick": "/x", "into": ""}}`, FeedCodeInvalid},
		"into _feeds":     {`{"a": {"channel": "c", "pick": "/x", "into": "/_feeds/a"}}`, FeedCodeInvalid},
		"append _feeds":   {`{"a": {"channel": "c", "append": {"from": "/x", "into": "/_feeds"}}}`, FeedCodeInvalid},
		"bad pointer":     {`{"a": {"channel": "c", "pick": "x", "into": "/y"}}`, FeedCodeInvalid},
		"empty pick name": {`{"a": {"channel": "c", "pick": {"": "/x"}, "into": "/y"}}`, FeedCodeInvalid},
		"bad name":        {`{"1a": {"channel": "c", "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"slash name":      {`{"a/b": {"channel": "c", "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
		"overlap":         {`{"a": {"channel": "c", "pick": "/x", "into": "/y", "append": {"from": "/x", "into": "/y/s"}}}`, FeedCodeInvalid},
		"max too big":     {`{"a": {"channel": "c", "append": {"from": "/x", "into": "/s", "max": 1001}}}`, FeedCodeInvalid},
		"stale negative":  {`{"a": {"channel": "c", "pick": "/x", "into": "/y", "stale_after_s": -1}}`, FeedCodeInvalid},
		"duplicate key":   {`{"a": {"channel": "c", "channel": "d", "pick": "/x", "into": "/y"}}`, FeedCodeInvalid},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseFeeds(json.RawMessage(c.raw), FeedOptions{})
			if got := DataErrorCode(err); got != c.code {
				t.Fatalf("code = %q (%v), want %q", got, err, c.code)
			}
		})
	}
}

func TestParseFeeds_RefusesMoreThanTheBound(t *testing.T) {
	var b strings.Builder
	b.WriteString("{")
	for i := 0; i < 3; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`"f` + string(rune('a'+i)) + `": {"channel": "c", "pick": "/x", "into": "/y` + string(rune('a'+i)) + `"}`)
	}
	b.WriteString("}")
	if _, err := ParseFeeds(json.RawMessage(b.String()), FeedOptions{MaxFeeds: 2}); DataErrorCode(err) != FeedCodeTooMany {
		t.Fatalf("err = %v, want too_many_feeds", err)
	}
	if _, err := ParseFeeds(json.RawMessage(b.String()), FeedOptions{MaxFeeds: 3}); err != nil {
		t.Fatal(err)
	}
}

func mustFeed(t *testing.T, raw string) Feed {
	t.Helper()
	feeds, err := ParseFeeds(json.RawMessage(`{"f": `+raw+`}`), FeedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return feeds["f"]
}

func feedStatusOf(t *testing.T, d Data) FeedStatus {
	t.Helper()
	s, ok := lastStatus(d, "f")
	if !ok {
		t.Fatalf("no status in %v", d.Values)
	}
	return s
}

var feedNow = time.Date(2026, 12, 7, 18, 30, 0, 0, time.UTC)

func TestApplyFeedMessage_WritesPicksAndStatus(t *testing.T) {
	f := mustFeed(t, `{"channel": "c", "pick": {"home": "/score/home", "away": "/score/away"}, "into": "/match", "stale_after_s": 60}`)
	cur := Data{Rev: 3, Values: map[string]any{"title": "x"}}
	w, err := ApplyFeedMessage(cur, "f", f, []byte(`{"score": {"home": 2, "away": 1}, "noise": true}`), feedNow, DataOptions{})
	if err != nil || w.Err != nil {
		t.Fatalf("err = %v / %v", err, w.Err)
	}
	if w.Data.Rev != 4 {
		t.Fatalf("rev = %d, want 4", w.Data.Rev)
	}
	got, _ := json.Marshal(w.Data.Values["match"])
	if string(got) != `{"away":1,"home":2}` {
		t.Fatalf("match = %s", got)
	}
	s := feedStatusOf(t, w.Data)
	if !s.OK || s.At != "2026-12-07T18:30:00.000Z" || s.LastOK != s.At || s.Error != "" || s.StaleAfterS != 60 || len(s.Into) != 1 {
		t.Fatalf("status = %+v", s)
	}
	if cur.Rev != 3 || cur.Values["match"] != nil {
		t.Fatal("cur was changed")
	}
}

func TestApplyFeedMessage_SinglePointerSetsTheValueItself(t *testing.T) {
	f := mustFeed(t, `{"channel": "c", "pick": "/temp", "into": "/kyiv/temp"}`)
	w, err := ApplyFeedMessage(Data{}, "f", f, []byte(`{"temp": 21.5}`), feedNow, DataOptions{})
	if err != nil || w.Err != nil {
		t.Fatalf("err = %v / %v", err, w.Err)
	}
	kyiv := w.Data.Values["kyiv"].(map[string]any)
	if kyiv["temp"].(json.Number).String() != "21.5" {
		t.Fatalf("kyiv = %v", kyiv)
	}
}

func TestApplyFeedMessage_AppendStampsArrivalAndKeepsMax(t *testing.T) {
	f := mustFeed(t, `{"channel": "c", "append": {"from": "/v", "into": "/series", "max": 2}}`)
	d := Data{}
	for i, v := range []string{`{"v": 1}`, `{"v": 2}`, `{"v": 3}`} {
		w, err := ApplyFeedMessage(d, "f", f, []byte(v), feedNow.Add(time.Duration(i)*time.Second), DataOptions{})
		if err != nil || w.Err != nil {
			t.Fatalf("err = %v / %v", err, w.Err)
		}
		d = w.Data
	}
	got, _ := json.Marshal(d.Values["series"])
	want := `[{"t":"2026-12-07T18:30:01.000Z","v":2},{"t":"2026-12-07T18:30:02.000Z","v":3}]`
	if string(got) != want {
		t.Fatalf("series = %s, want %s", got, want)
	}
}

func TestApplyFeedMessage_AFailureWritesOnlyTheStatusAndKeepsLastOK(t *testing.T) {
	f := mustFeed(t, `{"channel": "c", "pick": "/temp", "into": "/temp"}`)
	ok, err := ApplyFeedMessage(Data{}, "f", f, []byte(`{"temp": 1}`), feedNow, DataOptions{})
	if err != nil || ok.Err != nil {
		t.Fatal(err, ok.Err)
	}
	later := feedNow.Add(time.Minute)
	for name, payload := range map[string]string{
		"missing pick": `{"other": 2}`,
		"not json":     `not json`,
		"too large":    `{"temp": "` + strings.Repeat("x", MaxPickBytes) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			w, err := ApplyFeedMessage(ok.Data, "f", f, []byte(payload), later, DataOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if w.Err == nil {
				t.Fatal("no feed error")
			}
			if w.Data.Values["temp"].(json.Number).String() != "1" {
				t.Fatalf("temp = %v, want the old value", w.Data.Values["temp"])
			}
			s := feedStatusOf(t, w.Data)
			if s.OK || s.Error == "" || s.At != FeedTime(later) || s.LastOK != FeedTime(feedNow) {
				t.Fatalf("status = %+v", s)
			}
		})
	}
}

func TestApplyFeedMessage_ValuesOverTheModelBoundFailAsStatus(t *testing.T) {
	f := mustFeed(t, `{"channel": "c", "pick": "/s", "into": "/s"}`)
	w, err := ApplyFeedMessage(Data{}, "f", f, []byte(`{"s": "`+strings.Repeat("y", 2000)+`"}`), feedNow, DataOptions{MaxBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if DataErrorCode(w.Err) != DataCodeTooLarge || w.Data.Values["s"] != nil {
		t.Fatalf("err = %v, values = %v", w.Err, w.Data.Values)
	}
}

func TestFeedErrorLine_IsOneBoundedLine(t *testing.T) {
	got := FeedErrorLine("upstream\nanswered   503 " + strings.Repeat("é", 300))
	if strings.Contains(got, "\n") || len(got) > MaxFeedErrorBytes || !strings.HasPrefix(got, "upstream answered 503") {
		t.Fatalf("line = %q (%d bytes)", got, len(got))
	}
}

func TestPruneFeedStatus_RemovesOnlyFeedsNotKept(t *testing.T) {
	d := Data{}
	for _, name := range []string{"a", "b"} {
		w, err := ApplyFeedMessage(d, name, mustFeed(t, `{"channel": "c", "pick": "/x", "into": "/`+name+`"}`), []byte(`{"x": 1}`), feedNow, DataOptions{})
		if err != nil {
			t.Fatal(err)
		}
		d = w.Data
	}
	next, changed, err := PruneFeedStatus(d, map[string]bool{"a": true}, DataOptions{})
	if err != nil || !changed {
		t.Fatal(err, changed)
	}
	feeds := next.Values[FeedsKey].(map[string]any)
	if _, ok := feeds["b"]; ok || feeds["a"] == nil {
		t.Fatalf("feeds = %v", feeds)
	}
	if next.Values["b"] == nil {
		t.Fatal("a pruned feed's values must stay")
	}
	none, changed, err := PruneFeedStatus(next, nil, DataOptions{})
	if err != nil || !changed || none.Values[FeedsKey] != nil {
		t.Fatalf("values = %v, changed = %v, err = %v", none.Values, changed, err)
	}
	same, changed, err := PruneFeedStatus(none, nil, DataOptions{})
	if err != nil || changed || same.Rev != none.Rev {
		t.Fatalf("a prune with nothing to remove changed the model: %v %v", changed, err)
	}
}

func TestParseStoredFeeds_RoundTrips(t *testing.T) {
	s := StoredFeeds{Rev: 2, Feeds: map[string]StoredFeed{"f": {
		Feed:   mustFeed(t, `{"channel": "c", "pick": "/x", "into": "/y"}`),
		Source: FeedSource{Channel: "c", Scope: "user", ScopeID: "u1"},
		Cursor: "42", Fails: 1,
	}}}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseStoredFeeds(b)
	if err != nil {
		t.Fatal(err)
	}
	if back.Rev != 2 || back.Feeds["f"].Cursor != "42" || back.Feeds["f"].Source.ScopeID != "u1" || back.Feeds["f"].Into != "/y" {
		t.Fatalf("back = %+v", back)
	}
	empty, err := ParseStoredFeeds(nil)
	if err != nil || empty.Feeds == nil {
		t.Fatal(err)
	}
}

func TestParseFeeds_StoreSources(t *testing.T) {
	const doc, sql = `"document":{"scope":"user","chunk_id":"c1"}`, `"sql":{"scope":"user","query":"SELECT 1 AS a"}`
	for body, want := range map[string]string{
		doc:                    "every_s must be 5",
		doc + `,"every_s":10`:  "",
		sql + `,"every_s":10`:  "",
		sql:                    "every_s must be 10",
		sql + `,"every_s":5`:   "every_s must be 10",
		doc + `,"every_s":2`:   "every_s must be 5",
		doc + "," + sql:        "more than one source",
		doc + `,"path":"x"`:    "path is a route feed's",
		doc + `,"replay":true`: "replay a channel feed's",
		`"document":{"scope":"run","chunk_id":"c1"}`:         "document needs scope",
		`"sql":{"scope":"user","query":" "},"every_s":10`:    "sql needs scope",
		`"document":{"scope":"user","chunk_id":"c1","at":1}`: "unknown field",
	} {
		feeds, err := ParseFeeds([]byte(`{"a":{`+body+`,"pick":"/x","into":"/x"}}`), FeedOptions{MinIntervalS: 5})
		if want == "" {
			if err != nil || !feeds["a"].Polls() || feeds["a"].EveryS < 5 {
				t.Errorf("%s: %+v, %v", body, feeds["a"], err)
			}
		} else if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", body, err, want)
		}
	}
}
