package config

import (
	"reflect"
	"testing"
)

const binaryResultsYAMLHead = `
defaults: { provider: anthropic, model: claude-sonnet-4-6 }
agents:
  default: { model: claude-sonnet-4-6 }
mcp_servers:
  ms365:
    transport: stdio
    command: npx
`

// Each result, timeout and discovery key of a server reaches its config as
// written, and absent reads as the zero value: passthrough, the default minimum
// and timeout, the tenant's discovery.
func TestLoad_MCPServerKeysReachTheServer(t *testing.T) {
	for _, c := range []struct {
		yaml string
		want MCPServer
	}{
		{"", MCPServer{}},
		{"    binary_results: passthrough\n", MCPServer{BinaryResults: "passthrough"}},
		{"    binary_results: capture\n", MCPServer{BinaryResults: "capture"}},
		{"    binary_results: capture\n    binary_results_min_bytes: 128\n", MCPServer{BinaryResults: "capture", BinaryResultsMinBytes: 128}}, // the floor itself
		{"    image_results: inbox\n", MCPServer{ImageResults: "inbox"}},
		{"    image_results: model\n", MCPServer{ImageResults: "model"}},
		{"    call_timeout_seconds: 3600\n", MCPServer{CallTimeoutSeconds: 3600}},
		{"    discovery: tenant\n", MCPServer{Discovery: MCPDiscoveryTenant}},
		{"    discovery: anonymous\n", MCPServer{Discovery: MCPDiscoveryAnonymous}},
	} {
		c.want.Transport, c.want.Command = "stdio", "npx"
		if got := mustLoadYAML(t, binaryResultsYAMLHead+c.yaml).MCPServers["ms365"]; !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: server = %+v, want %+v", c.yaml, got, c.want)
		}
	}
}

// A value the runtime does not know refuses the load, naming the server and the
// key. Read as the default, an unknown binary_results would silently leave
// base64 in the model's context, and an unknown discovery would send a
// credential the operator meant to hold back.
func TestLoad_MCPServerKeysRefuseWhatTheyCannotMean(t *testing.T) {
	refuseTexts(t, binaryResultsYAMLHead, [][2]string{
		{"    binary_results: decode\n", `mcp_servers.ms365: binary_results "decode" is not one of`},
		{"    image_results: both\n", `mcp_servers.ms365: image_results "both" is not one of`},
		{"    discovery: nobody\n", `mcp_servers.ms365: discovery "nobody" is not one of`},
		{"    call_timeout_seconds: -1\n", "mcp_servers.ms365: call_timeout_seconds -1 is not between 1 and 3600"},
		{"    call_timeout_seconds: 3601\n", "mcp_servers.ms365: call_timeout_seconds 3601 is not between"},
		// Under the floor an ordinary id would be a candidate; without capture the
		// minimum does nothing.
		{"    binary_results: capture\n    binary_results_min_bytes: 127\n", "binary_results_min_bytes 127 is under the floor of 128 bytes"},
		{"    binary_results: capture\n    binary_results_min_bytes: -1\n", "binary_results_min_bytes -1 is under the floor"},
		{"    binary_results_min_bytes: 256\n", "binary_results_min_bytes is set but binary_results is not"},
		{"    binary_results: passthrough\n    binary_results_min_bytes: 256\n", "binary_results_min_bytes is set but binary_results is not"},
	})
}
