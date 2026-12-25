package config

import (
	"strings"
	"testing"
)

func TestCheckWebhookActAsUser_NeedsASignedBodyThatNamesTheUser(t *testing.T) {
	mapped := map[string]string{"user_id": "$.user"}
	for _, tc := range []struct {
		name string
		w    Webhook
		want string // "" accepts
	}{
		{"off", Webhook{Auth: WebhookAuth{Kind: "bearer"}}, ""},
		{"spawn, hmac by default", Webhook{ActAsUser: true, PayloadMapping: mapped}, ""},
		{"team", Webhook{ActAsUser: true, Delivery: "team", Auth: WebhookAuth{Kind: "hmac"}, PayloadMapping: mapped}, ""},
		{"listed users", Webhook{ActAsUser: true, ActAsUsers: []string{"alice"}, PayloadMapping: mapped}, ""},
		{"a list without it", Webhook{ActAsUsers: []string{"alice"}}, "act_as_users"},
		{"an empty listed user", Webhook{ActAsUser: true, ActAsUsers: []string{""}, PayloadMapping: mapped}, "empty"},
		{"bearer", Webhook{ActAsUser: true, Auth: WebhookAuth{Kind: "bearer"}, PayloadMapping: mapped}, "hmac"},
		{"none", Webhook{ActAsUser: true, Auth: WebhookAuth{Kind: "none"}, PayloadMapping: mapped}, "hmac"},
		{"a provider that sends a bearer", Webhook{ActAsUser: true, Provider: "gitlab", PayloadMapping: mapped}, "hmac"},
		{"a stored secret", Webhook{ActAsUser: true, Auth: WebhookAuth{Secret: "$cred:s"}, PayloadMapping: mapped}, "signing_secret_env"},
		{"a stored previous secret", Webhook{ActAsUser: true, Auth: WebhookAuth{Kind: "hmac", PreviousSecret: "$cred:s"}, PayloadMapping: mapped}, "signing_secret_env"},
		{"no mapped user", Webhook{ActAsUser: true}, "user_id"},
		{"channel", Webhook{ActAsUser: true, Delivery: "channel", PayloadMapping: mapped}, "delivery"},
	} {
		err := CheckWebhookActAsUser(tc.w)
		if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}
