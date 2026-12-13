package config

import (
	"fmt"
	"reflect"

	"gopkg.in/yaml.v3"
)

// ChannelListenConfig is the `channel_listen:` block (RFC HL §1, D13): whether
// a run may listen to a channel, so that a message published there becomes a
// turn of the run. It is a top-level block of its own because `channels:` is
// the map of declared channels by name. Off unless the operator turns it on.
type ChannelListenConfig struct {
	// Enabled lets a run listen to a channel in its agent's channels.listen.
	// Off by default: with it off, nothing listens, whatever an agent lists.
	Enabled bool `yaml:"enabled,omitempty"`
	// MaxWakesPerMinute bounds the turns a listened channel's waking messages
	// may start in one run each minute, since each costs a model call. Over
	// it, waking messages wait in their channel.
	MaxWakesPerMinute int `yaml:"max_wakes_per_minute,omitempty"`
	// MaxPerRun is how many channels one run may listen to at once.
	MaxPerRun int `yaml:"max_per_run,omitempty"`
}

// The channel_listen defaults and bounds. The default of 20 wakes a minute is
// the RFC's, to be reviewed after the first real use.
const (
	DefaultChannelListenMaxWakesPerMinute = 20
	// ChannelListenMaxWakesPerOwnerTurn is how many turns waking channels may
	// start in a parked run between two turns of its operator (H-N1). Over
	// it, waking messages wait in their channels and come with the
	// operator's next turn. A fixed bound, not a key (ruling R8(a)): at the
	// full default rate it is five minutes of turns.
	ChannelListenMaxWakesPerOwnerTurn = 100
	DefaultChannelListenMaxPerRun     = 8
	maxChannelListenWakesPerMinute    = 600
	maxChannelListenPerRun            = 64
)

// Resolved returns the block with its defaults applied.
func (l ChannelListenConfig) Resolved() ChannelListenConfig {
	if l.MaxWakesPerMinute == 0 {
		l.MaxWakesPerMinute = DefaultChannelListenMaxWakesPerMinute
	}
	if l.MaxPerRun == 0 {
		l.MaxPerRun = DefaultChannelListenMaxPerRun
	}
	return l
}

// UnmarshalYAML refuses a key the block does not have, so a misspelled bound
// fails at load instead of being silently replaced by its default.
func (l *ChannelListenConfig) UnmarshalYAML(n *yaml.Node) error {
	if err := strictKeys(n, "channel_listen", nil, reflect.TypeOf(*l)); err != nil {
		return err
	}
	type plain ChannelListenConfig
	return n.Decode((*plain)(l))
}

func validateChannelListen(l ChannelListenConfig) error {
	for _, b := range []struct {
		name   string
		v, max int
	}{
		{"max_wakes_per_minute", l.MaxWakesPerMinute, maxChannelListenWakesPerMinute},
		{"max_per_run", l.MaxPerRun, maxChannelListenPerRun},
	} {
		if b.v < 0 || b.v > b.max {
			return fmt.Errorf("channel_listen.%s: %d is out of range (1 to %d; omit it for the default)", b.name, b.v, b.max)
		}
	}
	return nil
}
