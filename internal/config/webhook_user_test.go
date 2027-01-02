package config

import "testing"

// wantRefusal wants an error that says want, and none when want is "".
func wantRefusal(t *testing.T, err error, want string) {
	t.Helper()
	if want != "" {
		wantError(t, err, want)
	} else if err != nil {
		t.Errorf("refused: %v", err)
	}
}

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
		t.Run(tc.name, func(t *testing.T) { wantRefusal(t, CheckWebhookActAsUser(tc.w), tc.want) })
	}
}

func TestCheckWebhookKnownUser_NeedsAMappedUserOnADeliveryThatRunsAsOne(t *testing.T) {
	mapped := map[string]string{"user_id": "$.user"}
	for _, tc := range []struct {
		name string
		w    Webhook
		want string // "" accepts
	}{
		{"off", Webhook{Delivery: "channel"}, ""},
		{"default delivery", Webhook{RequireKnownUser: true, PayloadMapping: mapped}, ""},
		{"team", Webhook{RequireKnownUser: true, Delivery: "team", PayloadMapping: mapped}, ""},
		{"no user is mapped", Webhook{RequireKnownUser: true, Delivery: "spawn"}, "needs payload_mapping.user_id"},
		{"channel", Webhook{RequireKnownUser: true, Delivery: "channel", PayloadMapping: mapped}, "runs as no user"},
	} {
		t.Run(tc.name, func(t *testing.T) { wantRefusal(t, CheckWebhookKnownUser(tc.w), tc.want) })
	}
}
