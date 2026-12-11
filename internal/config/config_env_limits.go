package config

// The env blocks LoadLayers reads, in its order; see LoadLayers.

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
)

// applyEnvToolLimits reads the payload caps of the tools, the sub-agent depth
// limit and the run ingest, refusing a cap that does not parse where a default
// would widen it.
func applyEnvToolLimits(cfg *Config) error {
	// Run-ingest body cap (RFC AT). Default 16 MiB so a request can carry an
	// inline base64 image; a positive override tunes it, a non-positive value
	// is ignored (keep the default — the cap is a security floor).
	cfg.Env.MaxRequestBytes = 16 << 20
	if v := os.Getenv("LOOMCYCLE_MAX_REQUEST_BYTES"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			cfg.Env.MaxRequestBytes = n
		}
	}
	// The audio routes' engine queues. A non-positive value is ignored: zero
	// slots would park every request for good.
	cfg.Env.AudioMaxInflight = AudioMaxInflightDefault
	if n, err := strconv.Atoi(os.Getenv("LOOMCYCLE_AUDIO_MAX_INFLIGHT")); err == nil && n > 0 {
		cfg.Env.AudioMaxInflight = n
	}
	// Inbox and MCP frame caps (RFC FF). Refused rather than defaulted when
	// they do not parse: a cap meant to be lowered and read as the default
	// would keep more than the operator allowed.
	for _, c := range []struct {
		env string
		dst *int64
		def int64
	}{
		{"LOOMCYCLE_FILE_MAX_BYTES", &cfg.Env.FileMaxBytes, FileMaxBytesDefault},
		{"LOOMCYCLE_FILE_INBOX_MAX_BYTES", &cfg.Env.FileInboxMaxBytes, FileInboxMaxBytesDefault},
		{"LOOMCYCLE_MCP_MAX_FRAME_BYTES", &cfg.Env.MCPMaxFrameBytes, MCPMaxFrameBytesDefault},
		{"LOOMCYCLE_FILE_CLIENT_PUT_MAX_BYTES", &cfg.Env.FileClientPutMaxBytes, FileClientPutMaxBytesDefault},
		{"LOOMCYCLE_HTTP_MAX_RESPONSE_BYTES", &cfg.Env.HTTPMaxResponseBytes, HTTPMaxResponseBytesDefault},
	} {
		*c.dst = c.def
		if v := strings.TrimSpace(os.Getenv(c.env)); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n <= 0 {
				return fmt.Errorf("%s: %q is not a positive number of bytes", c.env, v)
			}
			*c.dst = n
		}
	}
	// The HTTP tools' ceiling has a hard bound, so a typo cannot let one call
	// read a body the size of the disk into memory (RFC HO D1).
	if cfg.Env.HTTPMaxResponseBytes > HTTPMaxResponseBytesBound {
		return fmt.Errorf("LOOMCYCLE_HTTP_MAX_RESPONSE_BYTES: %d is above the %d-byte (64 MiB) bound", cfg.Env.HTTPMaxResponseBytes, int64(HTTPMaxResponseBytesBound))
	}
	// A client put is a kept file, so the per-file cap bounds it too.
	cfg.Env.FileClientPutMaxBytes = min(cfg.Env.FileClientPutMaxBytes, cfg.Env.FileMaxBytes)
	// How long a chat's inbox outlives its last run (RFC HE F2). Refused when
	// it does not parse, or is zero: "0" read as "keep nothing" would delete a
	// chat's files while the person is still reading the answer.
	cfg.Env.FileSessionInboxTTL = FileSessionInboxTTLDefault
	if v := strings.TrimSpace(os.Getenv("LOOMCYCLE_FILE_SESSION_INBOX_TTL")); v != "" {
		d, err := ParseHumanDuration(v)
		if err != nil {
			return fmt.Errorf("LOOMCYCLE_FILE_SESSION_INBOX_TTL: %v", err)
		}
		if d <= 0 {
			return fmt.Errorf("LOOMCYCLE_FILE_SESSION_INBOX_TTL: %q must be longer than zero, such as 7d or 12h", v)
		}
		cfg.Env.FileSessionInboxTTL = d
	}
	// Extraction concurrency (RFC FZ Part B). Unset or non-positive takes
	// GOMAXPROCS; a value that does not parse is refused rather than
	// defaulted, so a bound the operator meant to lower is never read as a
	// higher one.
	cfg.Env.ExtractConcurrency = runtime.GOMAXPROCS(0)
	if v := strings.TrimSpace(os.Getenv("LOOMCYCLE_EXTRACT_CONCURRENCY")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("LOOMCYCLE_EXTRACT_CONCURRENCY: %q is not a whole number", v)
		}
		if n > 0 {
			cfg.Env.ExtractConcurrency = n
		}
	}
	// The sub-agent depth limit. Refused rather than defaulted when it does
	// not parse or is out of range: a limit the operator meant to lower, read
	// as the default, would let chains run deeper than allowed.
	cfg.Env.MaxAgentDepth = MaxAgentDepthDefault
	if v := strings.TrimSpace(os.Getenv("LOOMCYCLE_MAX_AGENT_DEPTH")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > MaxAgentDepthBound {
			return fmt.Errorf("LOOMCYCLE_MAX_AGENT_DEPTH: %q is not a whole number from 1 to %d", v, MaxAgentDepthBound)
		}
		cfg.Env.MaxAgentDepth = n
	}
	cfg.Env.KMSVaultAllowHTTP = os.Getenv("LOOMCYCLE_KMS_VAULT_ALLOW_HTTP") == "1"
	return nil
}

// applyEnvChannels reads the channel long-poll cap.
func applyEnvChannels(cfg *Config) {
	cfg.Env.ChannelsLongPollCapMS = 30000
	if v := os.Getenv("LOOMCYCLE_CHANNELS_LONGPOLL_CAP_MS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			if n <= 0 {
				cfg.Env.ChannelsLongPollCapMS = 0
			} else {
				cfg.Env.ChannelsLongPollCapMS = n
			}
		}
	}
}
