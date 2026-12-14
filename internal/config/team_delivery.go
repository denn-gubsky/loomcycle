package config

import (
	"fmt"
	"sort"

	"github.com/denn-gubsky/loomcycle/internal/jsonpath"
	"github.com/denn-gubsky/loomcycle/internal/teamspec"
)

// A schedule or a webhook with `delivery: team` starts a walk of the named
// team instead of an agent run or a channel publish. The two checks below are
// what a definition can be held to when it is WRITTEN — the yaml load and the
// ScheduleDef / WebhookDef tools both call them, so a static entry and a
// runtime one cannot disagree about what a team delivery looks like.
//
// What they cannot check is whether the team exists or declares these names:
// teams are runtime definitions and may be created after the trigger. That is
// checked when the trigger fires, by the walk's own start.

// CheckScheduleTeamDelivery checks a schedule's team target: the team name,
// each variable name, and each value — a LITERAL, held to the same rule as a
// value a caller passes when starting a walk by hand.
func CheckScheduleTeamDelivery(team string, vars map[string]string) error {
	if err := checkTeamTarget(team, vars); err != nil {
		return err
	}
	for _, name := range sortedVarNames(vars) {
		if err := teamspec.CheckVarValue(vars[name]); err != nil {
			return fmt.Errorf("vars %q: %w", name, err)
		}
	}
	return nil
}

// CheckWebhookTeamDelivery checks a webhook's team target: the team name, each
// variable name, and each value — a strict-subset JSONPath into the delivery's
// body, the same dialect payload_mapping uses. The projected value is checked
// when a delivery arrives; only the path can be checked here.
func CheckWebhookTeamDelivery(team string, vars map[string]string) error {
	if err := checkTeamTarget(team, vars); err != nil {
		return err
	}
	for _, name := range sortedVarNames(vars) {
		if _, err := jsonpath.Parse(vars[name]); err != nil {
			return fmt.Errorf("vars %q: %q is not a supported JSONPath ($, .key and [N] only): %w", name, vars[name], err)
		}
	}
	return nil
}

func checkTeamTarget(team string, vars map[string]string) error {
	if team == "" {
		return fmt.Errorf("delivery=team requires team")
	}
	if err := teamspec.ValidateName(team); err != nil {
		return fmt.Errorf("team: %w", err)
	}
	if len(vars) > teamspec.MaxVars {
		return fmt.Errorf("vars sets %d variables, more than the maximum %d", len(vars), teamspec.MaxVars)
	}
	for _, name := range sortedVarNames(vars) {
		if err := teamspec.ValidateVarName(name); err != nil {
			return fmt.Errorf("vars: %w", err)
		}
	}
	return nil
}

// sortedVarNames orders the names so the first refusal is the same one twice.
func sortedVarNames(vars map[string]string) []string {
	names := make([]string, 0, len(vars))
	for name := range vars {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// MaxScheduleCatchUp is the most a schedule's catch_up_max may be (RFC DZ).
const MaxScheduleCatchUp = 1000

// Schedule concurrency policies (RFC DZ). "" means ScheduleConcurrencyForbid.
const (
	ScheduleConcurrencyForbid  = "forbid"
	ScheduleConcurrencyAllow   = "allow"
	ScheduleConcurrencyReplace = "replace"
)

// CheckScheduleConcurrencyPolicy validates a schedule's concurrency_policy
// against its delivery. A channel tick starts nothing that could overlap, so
// the field is refused there rather than ignored: a setting the author
// believes they made must do something. Shared by the yaml validator and the
// ScheduleDef tool, as CheckScheduleTeamDelivery is.
func CheckScheduleConcurrencyPolicy(policy, delivery string) error {
	switch policy {
	case "", ScheduleConcurrencyForbid, ScheduleConcurrencyAllow, ScheduleConcurrencyReplace:
	default:
		return fmt.Errorf("unknown concurrency_policy %q (want forbid, allow or replace)", policy)
	}
	if policy != "" && (delivery == "channel" || delivery == "sync") {
		return fmt.Errorf("delivery=%s forbids concurrency_policy (the tick starts no run that could overlap)", delivery)
	}
	return nil
}
