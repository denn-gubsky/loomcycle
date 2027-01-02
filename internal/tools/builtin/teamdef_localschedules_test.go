package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
)

// scheduledTeam runs one agent state and ticks into its own `ticks` channel
// every minute.
const scheduledTeam = `{"entry":"review",
  "local":{"channels":{"ticks":{"scope":"tenant"}},
    "schedules":{"minute":{"schedule":"@every 1m","channel":"./ticks"}}},
  "states":[{"state":"review","handler":{"kind":"agent","agent":"reviewer"}},
    {"state":"done","handler":{"kind":"terminal"}}],
  "transitions":[{"from":"review","to":"done","on":"success"}]}`

// lifecycleLog records, in order, what a walk's lifecycle hooks saw.
type lifecycleLog struct {
	mu     sync.Mutex
	events []string
}

func (l *lifecycleLog) add(e string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, e)
}

func (l *lifecycleLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.events, ",")
}

// wire installs a WalkRun and an ArmWalkTriggers that log to l, the arm
// failing with armErr when it is set.
func (l *lifecycleLog) wire(tool *TeamDef, armErr error) {
	tool.WalkRun = func(c context.Context, _ WalkRunSpec) (context.Context, string, func(WalkEnd), error) {
		l.add("open")
		return c, "r_walk1", func(end WalkEnd) {
			if end.Err != nil {
				l.add("finish:failed")
				return
			}
			l.add("finish")
		}, nil
	}
	tool.ArmWalkTriggers = func(c context.Context, def teamgraph.Definition) (func(), error) {
		if armErr != nil {
			l.add("arm:refused")
			return nil, armErr
		}
		l.add("arm:" + strings.Join(def.LocalScheduleNames(), "+"))
		return func() { l.add("disarm") }, nil
	}
}

// A walk's own schedules are armed once the walk is about to start and
// disarmed BEFORE its run is recorded as over, on success and failure alike.
func TestTeamDefRun_DisarmsTheTeamsSchedulesBeforeTheWalkEnds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		spawn error
		want  string
	}{
		{"completed", nil, "open,arm:minute,disarm,finish"},
		{"failed", errors.New("member broke"), "open,arm:minute,disarm,finish:failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool, ctx, done := teamDefFixture(t)
			defer done()
			createTeam(t, tool, ctx, "clocked", scheduledTeam)
			tool.Spawn = textSpawn(func(context.Context, string, teamrun.Prompt, string) (string, error) { return "ok", tc.spawn })
			log := &lifecycleLog{}
			log.wire(tool, nil)
			_, _ = tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"clocked","input":"x"}`))
			if got := log.String(); got != tc.want {
				t.Errorf("lifecycle = %s, want %s", got, tc.want)
			}
		})
	}
}

// A walk refused before it could start never arms anything; one whose triggers
// cannot be armed is refused, and its run is closed.
func TestTeamDefRun_ArmsOnlyAWalkThatStarts(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	createTeam(t, tool, ctx, "clocked", scheduledTeam)
	tool.Spawn = textSpawn(func(context.Context, string, teamrun.Prompt, string) (string, error) { return "ok", nil })

	log := &lifecycleLog{}
	log.wire(tool, nil)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"clocked","input":"x","breakpoints":["nowhere"]}`))
	if !res.IsError {
		t.Fatalf("a bad breakpoint must refuse the walk: %s", res.Text)
	}
	if got := log.String(); got != "open,finish:failed" {
		t.Errorf("a refused walk's lifecycle = %s, want it never armed", got)
	}

	log = &lifecycleLog{}
	log.wire(tool, errors.New("the clock is broken"))
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"clocked","input":"x"}`))
	if !res.IsError || !strings.Contains(res.Text, "the clock is broken") {
		t.Fatalf("an arm failure must refuse the walk with its reason, got %s", res.Text)
	}
	if got := log.String(); got != "open,arm:refused,finish:failed" {
		t.Errorf("an unarmable walk's lifecycle = %s, want its run closed", got)
	}
}

// A team with no schedules of its own needs no arming to run.
func TestTeamDefRun_ATeamWithoutSchedulesNeedsNoArming(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	createTeam(t, tool, ctx, "plain", strings.Replace(scheduledTeam,
		`"schedules":{"minute":{"schedule":"@every 1m","channel":"./ticks"}}`, `"schedules":{}`, 1))
	tool.Spawn = textSpawn(func(context.Context, string, teamrun.Prompt, string) (string, error) { return "ok", nil })
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"plain","input":"x"}`))
	if res.IsError {
		t.Fatalf("run: %s", res.Text)
	}
}

func TestTeamDefCreate_RefusesALocalScheduleOnAnUndeclaredChannel(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	for body, want := range map[string]string{
		`{"schedule":"@every 1m","channel":"./ghost"}`:               `"./ghost" names a channel the team does not declare`,
		`{"schedule":"@every 1m","channel":"ticks"}`:                 "must name one of the team's own channels",
		`{"schedule":"@every 5s","channel":"./ticks"}`:               "at most every 10s",
		`{"schedule":"@every 1m","channel":"./ticks","max_fires":3}`: `"max_fires"`,
	} {
		overlay := strings.Replace(scheduledTeam, `{"schedule":"@every 1m","channel":"./ticks"}`, body, 1)
		wantRefused(t, teamOp(t, tool, ctx, "create", "clocked", overlay), body, `local.schedules["minute"]`, want)
	}
}

func TestValidateTeamDefBody_RefusesALocalScheduleThatCouldNotRun(t *testing.T) {
	if err := ValidateTeamDefBody(json.RawMessage(scheduledTeam)); err != nil {
		t.Fatalf("a good body must restore: %v", err)
	}
	for _, body := range []string{
		`{"schedule":"@every 1s","channel":"./ticks"}`,
		`{"schedule":"@every 1m","channel":"./ghost"}`,
		`{"schedule":"not a cadence","channel":"./ticks"}`,
	} {
		err := ValidateTeamDefBody(json.RawMessage(strings.Replace(scheduledTeam, `{"schedule":"@every 1m","channel":"./ticks"}`, body, 1)))
		if err == nil || !strings.Contains(err.Error(), `local.schedules["minute"]`) {
			t.Errorf("%s: a restored body must be refused, got %v", body, err)
		}
	}
}
