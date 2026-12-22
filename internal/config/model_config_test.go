package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// An unset list allows everything, so a slip that leaves it unset is refused.
func TestModelTenantPolicy_RefusesWhatWouldAllowMoreThanWritten(t *testing.T) {
	for doc, says := range map[string]string{
		"tenant_policy: {models: }":        "models is empty",
		"tenant_policy: {providers: null}": "providers is empty",
		"tenant_policy: {operator_key: ~}": "operator_key is empty",
		"tenant_policy: {modles: []}":      `unknown field "modles"`,
		"tenant_policy: [models]":          "must be a mapping",
	} {
		var c ModelConfigConfig
		if err := yaml.Unmarshal([]byte(doc), &c); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v, want %q", doc, err, says)
		}
	}
	var c ModelConfigConfig
	if err := yaml.Unmarshal([]byte("tenant_policy: {models: [], providers: [openai], self_service: false, own_providers: true, operator_key: deny}"), &c); err != nil {
		t.Fatal(err)
	}
	p := c.TenantPolicy
	if p.Models == nil || len(*p.Models) != 0 || p.Providers == nil || len(*p.Providers) != 1 || p.SelfService == nil || *p.SelfService || p.OwnProviders == nil || !*p.OwnProviders || p.OperatorKey != "deny" {
		t.Errorf("policy = %+v", p)
	}
}
