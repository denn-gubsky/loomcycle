package config

import (
	"fmt"
	"reflect"

	"gopkg.in/yaml.v3"
)

// CryptoConfig is `crypto`: operator policy for the keys the Crypto tool uses
// (RFC JD).
type CryptoConfig struct {
	// PostQuantum says what to do about the elliptic-curve and RSA key types,
	// which a quantum computer would break: allow (nothing), warn (the
	// default: a new key of such a type is made with a warning naming the
	// replacement) or require (no new key of such a type, and no encrypt or
	// sign with an existing one; decrypt and verify go on).
	PostQuantum string `yaml:"post_quantum,omitempty"`
}

// The crypto.post_quantum values.
const (
	PostQuantumAllow   = "allow"
	PostQuantumWarn    = "warn"
	PostQuantumRequire = "require"
)

// ResolvedPostQuantum is crypto.post_quantum with its default.
func (c CryptoConfig) ResolvedPostQuantum() string {
	if c.PostQuantum == "" {
		return PostQuantumWarn
	}
	return c.PostQuantum
}

func (c *CryptoConfig) UnmarshalYAML(n *yaml.Node) error {
	if err := strictKeys(n, "crypto", nil, reflect.TypeOf(*c)); err != nil {
		return err
	}
	type plain CryptoConfig
	return n.Decode((*plain)(c))
}

func validateCrypto(c *Config) error {
	switch c.Crypto.PostQuantum {
	case "", PostQuantumAllow, PostQuantumWarn, PostQuantumRequire:
		return nil
	}
	return fmt.Errorf("crypto.post_quantum: %q is not allow, warn or require", c.Crypto.PostQuantum)
}
