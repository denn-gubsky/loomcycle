package config

import "testing"

func bedrockProviderYAML(id, body string) string {
	return "providers:\n  " + id + ":\n" + body
}

func TestProviderAuth_ParsesAndValidates(t *testing.T) {
	cfg := mustLoadYAML(t, bedrockProviderYAML("bedrock-claude",
		"    driver: anthropic\n"+
			"    base_url: https://bedrock-runtime.eu-central-1.amazonaws.com/anthropic\n"+
			"    auth:\n"+
			"      type: aws_sigv4\n"+
			"      region: eu-central-1\n"+
			"      role_arn: arn:aws:iam::123456789012:role/loomcycle-bedrock\n"+
			"      external_id_env: LOOMCYCLE_BEDROCK_EXTERNAL_ID\n"+
			"      session_name: loomcycle-prod\n"))
	a := cfg.Providers["bedrock-claude"].Auth
	if a == nil || a.Type != ProviderAuthSigV4 || a.Region != "eu-central-1" || a.RoleARN == "" || a.ExternalIDEnv == "" || a.SessionName != "loomcycle-prod" {
		t.Fatalf("auth = %+v", a)
	}
	mustLoadYAML(t, bedrockProviderYAML("bedrock-oss",
		"    driver: openai\n"+
			"    base_url: https://bedrock-mantle.us-east-1.api.aws/v1\n"+
			"    auth: {type: aws_bedrock_token, region: us-east-1}\n"))
	// A service name lets the generic block reach a non-Bedrock AWS endpoint
	// (RFC EM D6: generic in shape, only Bedrock supported).
	mustLoadYAML(t, bedrockProviderYAML("proxy",
		"    driver: openai\n    base_url: https://proxy.us-east-1.example.com/v1\n"+
			"    auth: {type: aws_sigv4, region: us-east-1, service: execute-api}\n"))
}

func TestProviderAuth_RefusesWhatCannotWork(t *testing.T) {
	const runtime = "    base_url: https://bedrock-runtime.eu-central-1.amazonaws.com/anthropic\n"
	refuseEach(t, yamlDefaults+"providers:\n  bedrock:\n", []refusal{
		{"no type", "    driver: anthropic\n" + runtime + "    auth: {region: eu-central-1}\n", says{"auth.type is required"}},
		{"unknown type", "    driver: anthropic\n" + runtime + "    auth: {type: aws_iam, region: eu-central-1}\n", says{`"aws_iam" is not`}},
		{"with a key", "    driver: anthropic\n" + runtime + "    api_key_env: AWS_BEARER_TOKEN_BEDROCK\n    auth: {type: aws_sigv4, region: eu-central-1}\n", says{"auth and api_key_env cannot both be set"}},
		{"other driver", "    driver: gemini\n" + runtime + "    auth: {type: aws_sigv4, region: eu-central-1}\n", says{"anthropic and openai drivers only"}},
		{"no base_url", "    driver: anthropic\n    auth: {type: aws_sigv4, region: eu-central-1}\n", says{"https base_url"}},
		{"plain http", "    driver: anthropic\n    base_url: http://bedrock-runtime.eu-central-1.amazonaws.com\n    auth: {type: aws_sigv4, region: eu-central-1}\n", says{"https base_url"}},
		{"no region", "    driver: anthropic\n" + runtime + "    auth: {type: aws_sigv4}\n", says{"auth.region is required"}},
		{"wrong region", "    driver: anthropic\n" + runtime + "    auth: {type: aws_sigv4, region: us-east-1}\n", says{`does not match base_url host`}},
		{"non-Bedrock", "    driver: openai\n    base_url: https://proxy.us-east-1.example.com/v1\n    auth: {type: aws_sigv4, region: us-east-1}\n", says{"auth.service is required"}},
		{"bad role", "    driver: anthropic\n" + runtime + "    auth: {type: aws_sigv4, region: eu-central-1, role_arn: arn:aws:iam::123:user/x}\n", says{"not an IAM role ARN"}},
		{"external no arn", "    driver: anthropic\n" + runtime + "    auth: {type: aws_sigv4, region: eu-central-1, external_id_env: X}\n", says{"external_id_env needs role_arn"}},
		{"bad session", "    driver: anthropic\n" + runtime + "    auth: {type: aws_sigv4, region: eu-central-1, session_name: 'has space'}\n", says{"session_name"}},
	})
}

// While a provider signs with loomcycle's AWS credentials, no allowlist may
// pass those credentials to a command an agent runs; without one, the same
// allowlist is left alone (it may carry AWS credentials meant to be shared).
func TestProviderAuth_RefusesAllowlistsThatLeakAWSSecrets(t *testing.T) {
	withAuth := bedrockProviderYAML("bedrock",
		"    driver: anthropic\n    base_url: https://bedrock-runtime.eu-central-1.amazonaws.com/anthropic\n"+
			"    auth: {type: aws_sigv4, region: eu-central-1}\n")
	for _, env := range []string{"LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST", "LOOMCYCLE_WEBHOOKS_ENV_ALLOWLIST"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, "HOME, AWS_SESSION_TOKEN")
			refuseYAML(t, withAuth, "AWS_SESSION_TOKEN")
			mustLoadYAML(t, "providers: {}\n")
		})
	}
}
