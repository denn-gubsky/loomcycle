package fluid

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Feeds the core runs (RFC HR §3.2): a surface declares where values come
// from, and the core keeps its data model filled from there without a model
// turn. This file holds what every feed shares: the declaration the agent
// sends, the form the core stores (with what it resolved and where it has
// read to), and how one message of a source becomes a data write. The
// sources themselves are run elsewhere: the channel source (P2), the route
// source (P3) and the mcp source (P4).

// Bounds of the feeds of one surface (RFC HR D9).
const (
	// DefaultMaxFeeds is workspace.surface.max_feeds' default.
	DefaultMaxFeeds = 8
	// MaxMaxFeeds is the most an operator may set it to.
	MaxMaxFeeds = 64
	// MaxPickBytes bounds what one feed picks from one message.
	MaxPickBytes = 16 << 10
	// MaxFeedNameBytes bounds a feed's name, a key under FeedsKey.
	MaxFeedNameBytes = 64
	// MaxPicks bounds the names of one pick map.
	MaxPicks = 32
	// MaxFeedErrorBytes bounds the error line a feed's status carries.
	MaxFeedErrorBytes = 200
	// MaxStaleAfterS bounds stale_after_s: a day.
	MaxStaleAfterS = 86400
	// DefaultMinIntervalS is workspace.surface.feed_min_interval_s'
	// default: the least every_s of a polling feed.
	DefaultMinIntervalS = 10
	// LeastMinIntervalS is the lowest an operator may set that floor to.
	LeastMinIntervalS = 2
	// MaxEveryS bounds every_s: a day.
	MaxEveryS = 86400
	// MaxFeedPathBytes bounds a route feed's path.
	MaxFeedPathBytes = 2048
	// MaxFeedArgsBytes bounds an mcp feed's args, fixed at declaration.
	MaxFeedArgsBytes = 16 << 10
	// MaxFeedMCPNameBytes bounds an mcp feed's server and tool names.
	MaxFeedMCPNameBytes = 128
	// LeastSQLIntervalS is the least every_s of a sql feed, whatever the
	// operator's floor (RFC IR §4.10).
	LeastSQLIntervalS = 10
	// staleIntervals is how many intervals a polling feed's values stay
	// fresh on the page without a success (RFC HR §3.2).
	staleIntervals = 3
)

// Codes a feed refusal carries, beside the data codes.
const (
	FeedCodeInvalid = "invalid_feed"
	FeedCodeTooMany = "too_many_feeds"
)

func feedErrorf(code, format string, a ...any) error {
	return &DataError{Code: code, Msg: fmt.Sprintf(format, a...)}
}

// Feed is one feed as the agent declares it. It names exactly one source:
// a channel (§3.4), a route (§3.3), an MCP tool (§3.5), or a document's
// chunk or a SQL Memory query (RFC IR §4.10).
type Feed struct {
	// Channel is the channel whose messages fill the feed (§3.4), by the
	// name the agent's Channel tool knows it by.
	Channel string `json:"channel,omitempty"`
	// Route is the workspace route a route feed GETs (§3.3), by its name;
	// Path is the rest of the URL under the route, with its query; EveryS
	// is how often, in seconds.
	Route  string `json:"route,omitempty"`
	Path   string `json:"path,omitempty"`
	EveryS int    `json:"every_s,omitempty"`
	// MCP is the MCP tool an mcp feed calls every EveryS seconds (§3.5),
	// with arguments fixed here.
	MCP *FeedMCP `json:"mcp,omitempty"`
	// Document is the chunk a document feed reads every EveryS seconds, and
	// SQL the read-only query a sql feed runs.
	Document *FeedDocument `json:"document,omitempty"`
	SQL      *FeedSQL      `json:"sql,omitempty"`
	// Pick is a pointer, or a map of names to pointers, into what the
	// source produced. With Into, what it picks is written there.
	Pick json.RawMessage `json:"pick,omitempty"`
	// Into is the pointer the picked value is set at.
	Into string `json:"into,omitempty"`
	// Append adds one picked value to an array, stamped with the time it
	// arrived ({t, v}): how a chart's series grows.
	Append *FeedAppend `json:"append,omitempty"`
	// StaleAfterS marks the values stale on the page when the last success
	// is older. A route feed without one uses three intervals.
	StaleAfterS int `json:"stale_after_s,omitempty"`
	// Replay applies the channel's latest retained message at declaration;
	// nil is true. A channel feed's only.
	Replay *bool `json:"replay,omitempty"`
}

// FeedMCP is an mcp feed's call: a tool of a registered MCP server, by the
// server's name and the tool's, and its arguments.
type FeedMCP struct {
	Server string          `json:"server"`
	Tool   string          `json:"tool"`
	Args   json.RawMessage `json:"args,omitempty"`
}

// FeedDocument is the chunk a document feed reads.
type FeedDocument struct {
	Scope   string `json:"scope"`
	ChunkID string `json:"chunk_id"`
}

// FeedSQL is the query a sql feed runs.
type FeedSQL struct {
	Scope string `json:"scope"`
	Query string `json:"query"`
}

// FeedAppend is a feed's append: the value at From added to the array at
// Into, which keeps its newest Max.
type FeedAppend struct {
	From string `json:"from"`
	Into string `json:"into"`
	Max  int    `json:"max,omitempty"`
}

// Replays reports whether the feed applies the latest retained message at
// declaration.
func (f Feed) Replays() bool { return f.Replay == nil || *f.Replay }

// Polls reports whether the feed is one the core polls, rather than one
// pushed to it (a channel).
func (f Feed) Polls() bool { return f.Route != "" || f.MCP != nil || f.FromStore() }

// FromStore reports whether the feed reads the core's own store: a
// document's chunk or a SQL Memory query.
func (f Feed) FromStore() bool { return f.Document != nil || f.SQL != nil }

// Interval is how often a polling feed is fetched; zero for a channel.
func (f Feed) Interval() time.Duration { return time.Duration(f.EveryS) * time.Second }

// staleAfter is the age past which the page marks the feed's values stale:
// stale_after_s as declared, else three intervals of a polling feed, else
// never (0).
func (f Feed) staleAfter() int {
	if f.StaleAfterS > 0 || !f.Polls() {
		return f.StaleAfterS
	}
	return staleIntervals * f.EveryS
}

// FeedOptions bound a declaration.
type FeedOptions struct {
	// MaxFeeds is workspace.surface.max_feeds; zero is DefaultMaxFeeds.
	MaxFeeds int
	// MinIntervalS is workspace.surface.feed_min_interval_s; zero is
	// DefaultMinIntervalS.
	MinIntervalS int
}

func (o FeedOptions) minInterval() int {
	switch {
	case o.MinIntervalS <= 0:
		return DefaultMinIntervalS
	case o.MinIntervalS < LeastMinIntervalS:
		return LeastMinIntervalS
	}
	return o.MinIntervalS
}

func (o FeedOptions) maxFeeds() int {
	switch {
	case o.MaxFeeds <= 0:
		return DefaultMaxFeeds
	case o.MaxFeeds > MaxMaxFeeds:
		return MaxMaxFeeds
	}
	return o.MaxFeeds
}

// ParseFeeds reads a surface's feeds as the agent sent them: an object of
// names to feeds, {} for none (RFC HR D14: the set replaces the stored one
// whole). Every feed is checked here; whether the run may read its source
// is the caller's to check.
func ParseFeeds(raw json.RawMessage, opt FeedOptions) (map[string]Feed, error) {
	if isNull(raw) {
		return nil, feedErrorf(FeedCodeInvalid, "feeds must be an object of names to feeds ({} removes them)")
	}
	if err := strictKeys(raw); err != nil {
		return nil, feedErrorf(FeedCodeInvalid, "%s", strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "))
	}
	var named map[string]json.RawMessage
	if err := json.Unmarshal(raw, &named); err != nil || named == nil {
		return nil, feedErrorf(FeedCodeInvalid, "feeds must be an object of names to feeds ({} removes them)")
	}
	if len(named) > opt.maxFeeds() {
		return nil, feedErrorf(FeedCodeTooMany, "%d feeds, over the %d a surface may have", len(named), opt.maxFeeds())
	}
	out := make(map[string]Feed, len(named))
	for _, name := range sortedKeys(named) {
		f, err := parseFeed(name, named[name], opt)
		if err != nil {
			return nil, err
		}
		out[name] = f
	}
	return out, nil
}

func parseFeed(name string, raw json.RawMessage, opt FeedOptions) (Feed, error) {
	if err := checkFeedName(name); err != nil {
		return Feed{}, err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil || keys == nil {
		return Feed{}, feedErrorf(FeedCodeInvalid, "feed %s must be an object", name)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var f Feed
	if err := dec.Decode(&f); err != nil {
		return Feed{}, feedErrorf(FeedCodeInvalid, "feed %s: %v", name, err)
	}
	if err := checkSource(name, f, opt); err != nil {
		return Feed{}, err
	}
	hasPick, hasInto := !isNull(f.Pick), f.Into != ""
	if hasPick != hasInto {
		return Feed{}, feedErrorf(FeedCodeInvalid, "feed %s: pick and into go together", name)
	}
	if !hasPick && f.Append == nil {
		return Feed{}, feedErrorf(FeedCodeInvalid, "feed %s writes nothing: give it pick and into, or append", name)
	}
	if hasPick {
		if _, err := parsePick(f.Pick); err != nil {
			return Feed{}, feedErrorf(FeedCodeInvalid, "feed %s: pick: %s", name, dataMsg(err))
		}
		if err := checkTarget(f.Into); err != nil {
			return Feed{}, feedErrorf(FeedCodeInvalid, "feed %s: into: %s", name, dataMsg(err))
		}
	}
	if a := f.Append; a != nil {
		if _, err := ParsePointer(a.From); err != nil {
			return Feed{}, feedErrorf(FeedCodeInvalid, "feed %s: append.from: %s", name, dataMsg(err))
		}
		if err := checkTarget(a.Into); err != nil {
			return Feed{}, feedErrorf(FeedCodeInvalid, "feed %s: append.into: %s", name, dataMsg(err))
		}
		if a.Max < 0 || a.Max > MaxAppend {
			return Feed{}, feedErrorf(FeedCodeInvalid, "feed %s: append.max must be 1 to %d", name, MaxAppend)
		}
		if hasPick && overlaps(f.Into, a.Into) {
			return Feed{}, feedErrorf(FeedCodeInvalid, "feed %s: into and append.into overlap", name)
		}
	}
	if f.StaleAfterS < 0 || f.StaleAfterS > MaxStaleAfterS {
		return Feed{}, feedErrorf(FeedCodeInvalid, "feed %s: stale_after_s must be 0 to %d", name, MaxStaleAfterS)
	}
	return f, nil
}

// checkSource holds a feed to exactly one source, with only that source's
// keys.
func checkSource(name string, f Feed, opt FeedOptions) error {
	hasChannel, hasRoute, hasMCP := strings.TrimSpace(f.Channel) != "", f.Route != "", f.MCP != nil
	n := 0
	for _, has := range []bool{hasChannel, hasRoute, hasMCP, f.Document != nil, f.SQL != nil} {
		if has {
			n++
		}
	}
	switch {
	case n > 1:
		return feedErrorf(FeedCodeInvalid, "feed %s names more than one source: give it one of channel, route, mcp, document or sql", name)
	case hasMCP:
		return checkMCPFeed(name, f, opt)
	case f.FromStore():
		return checkStoreFeed(name, f, opt)
	case hasChannel:
		if len(f.Channel) > 256 || strings.ContainsAny(f.Channel, "\x00\n\r") {
			return feedErrorf(FeedCodeInvalid, "feed %s: %q is not a channel name", name, f.Channel)
		}
		if f.Path != "" || f.EveryS != 0 {
			return feedErrorf(FeedCodeInvalid, "feed %s: path and every_s are a polling feed's; a channel feed is pushed to", name)
		}
		return nil
	case hasRoute:
		return checkRouteFeed(name, f, opt)
	}
	return feedErrorf(FeedCodeInvalid, "feed %s names no source: give it a channel, a route, mcp, document or sql", name)
}

// checkMCPFeed checks an mcp feed's own keys. Whether the run may call the
// tool (the definition's feed_tools, a tool the agent holds, a server of
// its tenant that does not declare it destructive) is the caller's to
// check.
func checkMCPFeed(name string, f Feed, opt FeedOptions) error {
	m := f.MCP
	if !mcpServerPart(m.Server) || !mcpPart(m.Tool) {
		return feedErrorf(FeedCodeInvalid, "feed %s: mcp needs server and tool, the registered server's name and its tool's (each 1 to %d characters, no spaces, no __ in the server's)", name, MaxFeedMCPNameBytes)
	}
	if !isNull(m.Args) {
		if len(m.Args) > MaxFeedArgsBytes {
			return feedErrorf(FeedCodeInvalid, "feed %s: mcp.args is over %d bytes", name, MaxFeedArgsBytes)
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(m.Args, &obj); err != nil || obj == nil {
			return feedErrorf(FeedCodeInvalid, "feed %s: mcp.args must be an object, the tool's arguments", name)
		}
	}
	if f.Path != "" {
		return feedErrorf(FeedCodeInvalid, "feed %s: path is a route feed's; an mcp feed takes mcp.args", name)
	}
	if f.Replay != nil {
		return feedErrorf(FeedCodeInvalid, "feed %s: replay is a channel feed's; an mcp feed is called once when declared", name)
	}
	if least := opt.minInterval(); f.EveryS < least || f.EveryS > MaxEveryS {
		return feedErrorf(FeedCodeInvalid, "feed %s: every_s must be %d to %d", name, least, MaxEveryS)
	}
	return nil
}

// checkStoreFeed checks a document or a sql feed's own keys. Whether the run
// may read what it names is the caller's to check.
func checkStoreFeed(name string, f Feed, opt FeedOptions) error {
	least := opt.minInterval()
	if d := f.Document; d != nil {
		if !oneOf(d.Scope, sourceScopes...) || !sourceRef.MatchString(d.ChunkID) {
			return feedErrorf(FeedCodeInvalid, "feed %s: document needs scope (agent, user or tenant) and chunk_id", name)
		}
	} else {
		least = max(least, LeastSQLIntervalS)
		if q := f.SQL; !oneOf(q.Scope, sourceScopes...) || strings.TrimSpace(q.Query) == "" || len(q.Query) > MaxRowsQuery {
			return feedErrorf(FeedCodeInvalid, "feed %s: sql needs scope (agent, user or tenant) and query, at most %d bytes", name, MaxRowsQuery)
		}
	}
	if f.Path != "" || f.Replay != nil {
		return feedErrorf(FeedCodeInvalid, "feed %s: path is a route feed's and replay a channel feed's", name)
	}
	if f.EveryS < least || f.EveryS > MaxEveryS {
		return feedErrorf(FeedCodeInvalid, "feed %s: every_s must be %d to %d", name, least, MaxEveryS)
	}
	return nil
}

// mcpPart is a server's or a tool's name as an mcp feed may give it.
func mcpPart(s string) bool {
	return s != "" && len(s) <= MaxFeedMCPNameBytes && !strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r == 0x7f })
}

// mcpServerPart is a server's name as an mcp feed may give it: an mcpPart
// with no "__". A run knows a tool as mcp__<server>__<tool>, and the first
// "__" after the prefix ends the server's name wherever that name is read
// back (the access-control rules among them); a server name holding one
// would let {server: "a", tool: "b__c"} and {server: "a__b", tool: "c"} name
// the same feed tool while calling two different tools.
func mcpServerPart(s string) bool { return mcpPart(s) && !strings.Contains(s, "__") }

// checkRouteFeed checks a route feed's own keys. Whether the workspace holds
// the route is the caller's to check; the path is held under the route's
// URL again by the proxy that sends it.
func checkRouteFeed(name string, f Feed, opt FeedOptions) error {
	if !routeName(f.Route) {
		return feedErrorf(FeedCodeInvalid, "feed %s: %q is not a route name", name, f.Route)
	}
	if f.Replay != nil {
		return feedErrorf(FeedCodeInvalid, "feed %s: replay is a channel feed's; a route feed is fetched once when declared", name)
	}
	if len(f.Path) > MaxFeedPathBytes {
		return feedErrorf(FeedCodeInvalid, "feed %s: path is over %d bytes", name, MaxFeedPathBytes)
	}
	if strings.HasPrefix(f.Path, "/") || strings.Contains(f.Path, "://") || strings.ContainsFunc(f.Path, func(r rune) bool { return r < 0x21 || r == 0x7f }) {
		return feedErrorf(FeedCodeInvalid, "feed %s: path is the rest of the URL under the route, with no leading / and no spaces, e.g. v1/forecast?latitude=50.45", name)
	}
	p, _, _ := strings.Cut(f.Path, "?")
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." || seg == "." {
			return feedErrorf(FeedCodeInvalid, "feed %s: path may not hold . or .. segments", name)
		}
	}
	if least := opt.minInterval(); f.EveryS < least || f.EveryS > MaxEveryS {
		return feedErrorf(FeedCodeInvalid, "feed %s: every_s must be %d to %d", name, least, MaxEveryS)
	}
	return nil
}

// routeName is a route's name as config allows it: a lowercase letter, then
// lowercase letters, digits or -, under 64 characters.
func routeName(s string) bool {
	if s == "" || len(s) >= 64 {
		return false
	}
	for i, r := range s {
		if !(r >= 'a' && r <= 'z' || i > 0 && (r >= '0' && r <= '9' || r == '-')) {
			return false
		}
	}
	return true
}

// checkFeedName holds a name to a plain key: it is written as a key under
// FeedsKey and read back by the page.
func checkFeedName(name string) error {
	if name == "" || len(name) > MaxFeedNameBytes {
		return feedErrorf(FeedCodeInvalid, "a feed's name is 1 to %d characters", MaxFeedNameBytes)
	}
	for i, r := range name {
		letter := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
		if !(letter || i > 0 && (r >= '0' && r <= '9' || r == '_' || r == '-')) {
			return feedErrorf(FeedCodeInvalid, "feed name %q: a letter, then letters, digits, _ or -", name)
		}
	}
	return nil
}

// checkTarget is a pointer a feed may write at: under the root, not under
// FeedsKey.
func checkTarget(p string) error {
	tokens, err := ParsePointer(p)
	if err != nil {
		return err
	}
	if len(tokens) == 0 {
		return dataErrorf(DataCodeInvalidPointer, "must name a value under the root, e.g. /weather")
	}
	if tokens[0] == FeedsKey {
		return dataErrorf(DataCodeReservedPath, "/%s is the core's: it keeps the feeds' status there", FeedsKey)
	}
	return nil
}

// overlaps reports whether one pointer is the other or under it.
func overlaps(a, b string) bool {
	return a == b || strings.HasPrefix(b, a+"/") || strings.HasPrefix(a, b+"/")
}

// parsePick reads a pick: one pointer (a string), or names to pointers.
// A single pointer comes back under the name "".
func parsePick(raw json.RawMessage) (map[string]string, error) {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		if _, err := ParsePointer(one); err != nil {
			return nil, err
		}
		return map[string]string{"": one}, nil
	}
	var many map[string]string
	if err := json.Unmarshal(raw, &many); err != nil || len(many) == 0 {
		return nil, dataErrorf(DataCodeInvalidOp, "must be a pointer, or an object of names to pointers")
	}
	if len(many) > MaxPicks {
		return nil, dataErrorf(DataCodeInvalidOp, "%d names, over %d", len(many), MaxPicks)
	}
	for k, p := range many {
		if k == "" {
			return nil, dataErrorf(DataCodeInvalidOp, "a name may not be empty")
		}
		if _, err := ParsePointer(p); err != nil {
			return nil, err
		}
	}
	return many, nil
}

// dataMsg is a refusal's message without the package prefix.
func dataMsg(err error) string {
	return strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": ")
}

// Pointers is every pointer the feed writes values at, for its status: the
// page marks the nodes bound under them stale.
func (f Feed) Pointers() []string {
	var out []string
	if f.Into != "" {
		out = append(out, f.Into)
	}
	if f.Append != nil {
		out = append(out, f.Append.Into)
	}
	return out
}

// StoredFeeds is a surface's feeds as the core keeps them on the exposure
// (fluid_feeds): each feed as declared, what the core resolved for it, and
// where it has read to. Rev moves with every write, so two writers of the
// same set never lose each other's.
type StoredFeeds struct {
	Rev   int                   `json:"rev"`
	Feeds map[string]StoredFeed `json:"feeds"`
}

// StoredFeed is one stored feed.
type StoredFeed struct {
	Feed
	// Source is where the core reads, resolved when the feed was declared
	// and never from the agent's words: the channel's stored name, scope
	// and scope id.
	Source FeedSource `json:"source"`
	// Cursor is the id of the last channel message the feed applied; the
	// feed reads after it and never acks, claims or leases a message. A
	// route feed has none.
	Cursor string `json:"cursor,omitempty"`
	// Started is set once the core first read the source, so a feed that
	// asked for no replay of an empty channel still applies the first
	// message that arrives (an empty Cursor alone cannot tell the two
	// apart). A route feed is fetched once when declared, watched or not,
	// and Started records that it was.
	Started bool `json:"started,omitempty"`
	// Fails counts failures in a row; Noted is set once the failure note
	// went to the agent, and cleared by a success.
	Fails int  `json:"fails,omitempty"`
	Noted bool `json:"noted,omitempty"`
}

// FeedSource is a feed's resolved source: a channel feed's stored channel,
// scope and scope id, a route feed's route, or an mcp feed's tool (the name
// the run knows it by) and the agent it is called as.
type FeedSource struct {
	Channel string `json:"channel,omitempty"`
	Scope   string `json:"scope,omitempty"`
	ScopeID string `json:"scope_id,omitempty"`
	Route   string `json:"route,omitempty"`
	// Tool is the mcp feed's tool as the run knows it, mcp__<server>__<tool>,
	// checked against the definition's feed_tools at declaration; a document
	// feed's is Document and a sql feed's Memory, with Scope the one scope the
	// declaring run read.
	Tool string `json:"tool,omitempty"`
	// Agent is the agent whose run declared the feed: its stored credentials
	// ($cred:) and its agent scope resolve for it when the core reads.
	Agent string `json:"agent,omitempty"`
	// ACL is the caller whose access-control rules the declaring run was
	// held to, nil for a run held to none. The core reads that caller's
	// rules again before each call or read of a polled feed, as a run following its
	// caller's rules live does, so a tool denied since is no longer called.
	ACL *FeedACLSubject `json:"acl,omitempty"`
	// Origin is what the caller's conditional rules read of the declaring
	// run; nil for a feed stored before it was kept.
	Origin *FeedOrigin `json:"origin,omitempty"`
	// Isolated is the declaring run's isolation: kept off the tenant scope.
	Isolated bool `json:"isolated,omitempty"`
}

// FeedOrigin is the run a feed was declared in, as a rule's condition sees
// it (authz.Context), so a later read is judged as that run's own would be.
type FeedOrigin struct {
	Transport   string `json:"transport,omitempty"`
	SourceIP    string `json:"source_ip,omitempty"`
	NoClient    bool   `json:"no_client,omitempty"`
	Depth       int    `json:"depth,omitempty"`
	Interactive bool   `json:"interactive,omitempty"`
}

// FeedACLSubject is the caller an mcp feed's rules are read for: the
// subject a run's access-control set was compiled for (authz.Subject),
// none of it secret.
type FeedACLSubject struct {
	TenantID   string   `json:"tenant_id"`
	ID         string   `json:"id"`
	Groups     []string `json:"groups,omitempty"`
	TokenDefID string   `json:"token_def_id,omitempty"`
	Class      string   `json:"class,omitempty"`
	// HeldTo is the other callers whose rules bound the declaring run too
	// (authz.Effective.HeldTo).
	HeldTo []FeedACLSubject `json:"held_to,omitempty"`
}

// ParseStoredFeeds reads fluid_feeds; nothing stored is no feeds.
func ParseStoredFeeds(raw []byte) (StoredFeeds, error) {
	if isNull(raw) {
		return StoredFeeds{Feeds: map[string]StoredFeed{}}, nil
	}
	var s StoredFeeds
	if err := json.Unmarshal(raw, &s); err != nil {
		return StoredFeeds{}, invalidf("stored feeds: %v", err)
	}
	if s.Feeds == nil {
		s.Feeds = map[string]StoredFeed{}
	}
	return s, nil
}

// Names is the stored feeds' names in order.
func (s StoredFeeds) Names() []string { return sortedKeys(s.Feeds) }

// FeedStatus is what the core writes at /_feeds/<name> after each attempt
// or message (RFC HR §3.2). Into and StaleAfterS let the page mark the
// nodes bound under the feed stale without knowing the declaration.
type FeedStatus struct {
	OK          bool     `json:"ok"`
	At          string   `json:"at"`
	LastOK      string   `json:"last_ok,omitempty"`
	Error       string   `json:"error,omitempty"`
	Into        []string `json:"into"`
	StaleAfterS int      `json:"stale_after_s,omitempty"`
	// StaleSince is when the feed stopped because its surface parked (RFC
	// IH D30): its values are kept as they were, and the page marks them
	// stale whatever their age. The feed's next write, once a run adopts
	// the surface, leaves it out.
	StaleSince string `json:"stale_since,omitempty"`
}

// FeedTime is how a feed writes an instant: RFC 3339 in UTC, to the
// millisecond.
func FeedTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z07:00") }

// FeedErrorLine is an error as a feed's status shows it: one line, bounded.
// The caller passes only text that holds no credential.
func FeedErrorLine(msg string) string {
	msg = strings.Join(strings.Fields(msg), " ")
	if len(msg) <= MaxFeedErrorBytes {
		return msg
	}
	cut := MaxFeedErrorBytes - len("…")
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return msg[:cut] + "…"
}

// FeedWrite is one message's effect on the data model.
type FeedWrite struct {
	// Data is the model after the write, one revision up.
	Data Data
	// Status is what was written at /_feeds/<name>.
	Status FeedStatus
	// Err is why the message's values were not written (Data then holds
	// only the status); nil when they were.
	Err error
}

// ApplyFeedMessage writes what feed name picks from payload into cur, with
// the feed's status, as one data write. A payload that is not JSON, a pick
// that names nothing, or values the model has no room for write the status
// alone, with the error: a feed's failure is recorded, never returned. An
// error comes back only when not even the status can be written.
func ApplyFeedMessage(cur Data, name string, f Feed, payload []byte, now time.Time, opt DataOptions) (FeedWrite, error) {
	status := newStatus(cur, name, f, now)
	ops, err := feedOps(f, payload, now)
	if err == nil {
		ok := status
		ok.OK, ok.LastOK = true, status.At
		next, aerr := writeWithStatus(cur, ops, name, ok, opt)
		if aerr == nil {
			return FeedWrite{Data: next, Status: ok}, nil
		}
		err = aerr
	}
	status.Error = FeedErrorLine(dataMsg(err))
	next, serr := writeWithStatus(cur, nil, name, status, opt)
	if serr != nil {
		return FeedWrite{}, serr
	}
	return FeedWrite{Data: next, Status: status, Err: err}, nil
}

// ApplyFeedFailure writes the status of an attempt that brought nothing to
// pick from: a route feed's fetch that failed. line is the reason, one line
// that holds no credential. As ApplyFeedMessage, the write's Err is the
// failure, and an error comes back only when the status cannot be written.
func ApplyFeedFailure(cur Data, name string, f Feed, line string, now time.Time, opt DataOptions) (FeedWrite, error) {
	status := newStatus(cur, name, f, now)
	status.Error = FeedErrorLine(line)
	next, err := writeWithStatus(cur, nil, name, status, opt)
	if err != nil {
		return FeedWrite{}, err
	}
	return FeedWrite{Data: next, Status: status, Err: errors.New(status.Error)}, nil
}

// newStatus is a feed's status for an attempt at now, carrying the last
// success the model holds.
func newStatus(cur Data, name string, f Feed, now time.Time) FeedStatus {
	status := FeedStatus{At: FeedTime(now), Into: f.Pointers(), StaleAfterS: f.staleAfter()}
	if prev, ok := lastStatus(cur, name); ok {
		status.LastOK = prev.LastOK
	}
	return status
}

// PruneFeedStatus removes the status of every feed not in keep, so a feed
// set that replaced another leaves no status behind for the page to read.
// It reports whether anything was removed; cur is returned unchanged when
// nothing was.
func PruneFeedStatus(cur Data, keep map[string]bool, opt DataOptions) (Data, bool, error) {
	feeds, _ := cur.Values[FeedsKey].(map[string]any)
	var ops []DataOp
	for _, name := range sortedKeys(feeds) {
		if !keep[name] {
			ops = append(ops, DataOp{Op: DataRemove, Path: pointerOf([]string{FeedsKey, name})})
		}
	}
	if len(ops) == 0 {
		return cur, false, nil
	}
	if len(ops) == len(feeds) {
		ops = []DataOp{{Op: DataRemove, Path: "/" + FeedsKey}}
	}
	opt.Core, opt.BaseRev = true, nil
	next, err := ApplyDataOps(cur, ops, opt)
	return next, err == nil, err
}

// MarkFeedsStale writes stale_since at into each feed's status (RFC IH
// D30): a status the model does not hold yet is written with the feed's
// pointers, so the page can still tell which values went stale. It reports
// whether it changed anything.
func MarkFeedsStale(cur Data, feeds StoredFeeds, at time.Time, opt DataOptions) (Data, bool, error) {
	var ops []DataOp
	for _, name := range feeds.Names() {
		st, ok := lastStatus(cur, name)
		if !ok {
			f := feeds.Feeds[name].Feed
			st = FeedStatus{At: FeedTime(at), Into: f.Pointers(), StaleAfterS: f.staleAfter()}
		}
		st.StaleSince = FeedTime(at)
		b, err := json.Marshal(st)
		if err != nil {
			return cur, false, err
		}
		ops = append(ops, DataOp{Op: DataSet, Path: pointerOf([]string{FeedsKey, name}), Value: b})
	}
	if len(ops) == 0 {
		return cur, false, nil
	}
	opt.Core, opt.BaseRev = true, nil
	next, err := ApplyDataOps(cur, ops, opt)
	return next, err == nil, err
}

// ClearFeedsStale removes stale_since from every feed's status: a run
// adopted the surface and its feeds run again (RFC IH D30). It reports
// whether it changed anything.
func ClearFeedsStale(cur Data, opt DataOptions) (Data, bool, error) {
	feeds, _ := cur.Values[FeedsKey].(map[string]any)
	var ops []DataOp
	for _, name := range sortedKeys(feeds) {
		st, ok := lastStatus(cur, name)
		if !ok || st.StaleSince == "" {
			continue
		}
		st.StaleSince = ""
		b, err := json.Marshal(st)
		if err != nil {
			return cur, false, err
		}
		ops = append(ops, DataOp{Op: DataSet, Path: pointerOf([]string{FeedsKey, name}), Value: b})
	}
	if len(ops) == 0 {
		return cur, false, nil
	}
	opt.Core, opt.BaseRev = true, nil
	next, err := ApplyDataOps(cur, ops, opt)
	return next, err == nil, err
}

// lastStatus reads the feed's status as the model holds it.
func lastStatus(cur Data, name string) (FeedStatus, bool) {
	feeds, _ := cur.Values[FeedsKey].(map[string]any)
	raw, ok := feeds[name]
	if !ok {
		return FeedStatus{}, false
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return FeedStatus{}, false
	}
	var s FeedStatus
	return s, json.Unmarshal(b, &s) == nil
}

func writeWithStatus(cur Data, ops []DataOp, name string, status FeedStatus, opt DataOptions) (Data, error) {
	b, err := json.Marshal(status)
	if err != nil {
		return Data{}, err
	}
	ops = append(ops, DataOp{Op: DataSet, Path: "/" + FeedsKey + "/" + name, Value: b})
	opt.Core, opt.BaseRev = true, nil
	return ApplyDataOps(cur, ops, opt)
}

// feedOps are the data ops one message makes: the pick set at into, the
// append's value added with its arrival time.
func feedOps(f Feed, payload []byte, now time.Time) ([]DataOp, error) {
	v, err := decodeValue(payload)
	if err != nil {
		return nil, dataErrorf(DataCodeInvalidOp, "the message is not JSON")
	}
	var ops []DataOp
	if !isNull(f.Pick) {
		picks, err := parsePick(f.Pick)
		if err != nil {
			return nil, err
		}
		var picked any
		if p, one := picks[""]; one {
			if picked, err = pickAt(v, p); err != nil {
				return nil, err
			}
		} else {
			obj := make(map[string]any, len(picks))
			for _, k := range sortedKeys(picks) {
				if obj[k], err = pickAt(v, picks[k]); err != nil {
					return nil, err
				}
			}
			picked = obj
		}
		b, err := boundedJSON(picked)
		if err != nil {
			return nil, err
		}
		ops = append(ops, DataOp{Op: DataSet, Path: f.Into, Value: b})
	}
	if a := f.Append; a != nil {
		at, err := pickAt(v, a.From)
		if err != nil {
			return nil, err
		}
		b, err := boundedJSON(map[string]any{"t": FeedTime(now), "v": at})
		if err != nil {
			return nil, err
		}
		op := DataOp{Op: DataAppend, Path: a.Into, Value: b}
		if a.Max > 0 {
			m := a.Max
			op.Max = &m
		}
		ops = append(ops, op)
	}
	return ops, nil
}

// pickAt reads the value p names in v; a pointer that names nothing is an
// error, so the feed's status says which pick is missing.
func pickAt(v any, p string) (any, error) {
	tokens, err := ParsePointer(p)
	if err != nil {
		return nil, err
	}
	cur := v
	for i, tok := range tokens {
		next, found, err := child(cur, tok)
		if err != nil || !found {
			return nil, dataErrorf(DataCodeNoPath, "the message has nothing at %s", pointerOf(tokens[:i+1]))
		}
		cur = next
	}
	return cur, nil
}

func boundedJSON(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, dataErrorf(DataCodeInvalidOp, "a picked value does not encode: %v", err)
	}
	if len(b) > MaxPickBytes {
		return nil, dataErrorf(DataCodeTooLarge, "a picked value is %d bytes, over %d", len(b), MaxPickBytes)
	}
	return b, nil
}
