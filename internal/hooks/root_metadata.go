package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Bounds on root_metadata_keys.
const (
	MaxRootMetadataKeys     = 16
	MaxRootMetadataKeyBytes = 128
)

// rootMetadataTimeout bounds reading the root run's record for one call. A
// code hook's own timeout covers only its script, so nothing else would.
const rootMetadataTimeout = 5 * time.Second

// RootMetadata returns the trusted metadata of the run rootRunID, for a hook
// firing for the run on ctx; nil when that run has none. An error means it
// could not be read, which is not the same answer.
type RootMetadata func(ctx context.Context, rootRunID string) (map[string]json.RawMessage, error)

// SetRootMetadata installs the reader behind root_metadata_keys. Same
// boot-wiring rule as SetCodeRunner.
func (d *Dispatcher) SetRootMetadata(f RootMetadata) { d.rootMeta = f }

// rootStamped is a payload that belongs to a run, and so to a run tree.
type rootStamped interface {
	rootRun() string
	stampRootMetadata(json.RawMessage)
}

func (c *RunContext) rootRun() string                     { return c.RootRunID }
func (c *RunContext) stampRootMetadata(m json.RawMessage) { c.RootMetadata = m }

// stampRoot puts the metadata keys h lists on its payload. A root run without
// a key gives a payload without it. Metadata that could not be read fails the
// call instead, and the hook's fail mode decides: sent as "{}", an outage
// would tell the hook that the run was started for nothing.
func (d *Dispatcher) stampRoot(ctx context.Context, h *Hook, body any) error {
	if len(h.RootMetadataKeys) == 0 {
		return nil
	}
	const category = "the root run's metadata could not be read"
	p, ok := body.(rootStamped)
	if !ok {
		return callError(category, fmt.Errorf("hooks: a %s payload belongs to no run", h.Phase))
	}
	if d.rootMeta == nil {
		return callError(category, errors.New("hooks: no run store is configured"))
	}
	if p.rootRun() == "" {
		return callError(category, errors.New("hooks: the run's root is not known"))
	}
	ctx, cancel := context.WithTimeout(ctx, rootMetadataTimeout)
	defer cancel()
	all, err := d.rootMeta(ctx, p.rootRun())
	if err != nil {
		return callError(category, err)
	}
	picked := make(map[string]json.RawMessage, len(h.RootMetadataKeys))
	for _, k := range h.RootMetadataKeys {
		if v, ok := all[k]; ok {
			picked[k] = v
		}
	}
	raw, err := json.Marshal(picked)
	if err != nil {
		return callError(category, err)
	}
	p.stampRootMetadata(raw)
	return nil
}

func validateRootMetadataKeys(keys []string) error {
	if len(keys) > MaxRootMetadataKeys {
		return fmt.Errorf("root_metadata_keys lists %d keys; the limit is %d", len(keys), MaxRootMetadataKeys)
	}
	seen := make(map[string]bool, len(keys))
	for _, k := range keys {
		switch {
		case k == "":
			return errors.New("root_metadata_keys: a key is empty")
		case len(k) > MaxRootMetadataKeyBytes:
			return fmt.Errorf("root_metadata_keys: a key is %d bytes; the limit is %d", len(k), MaxRootMetadataKeyBytes)
		case seen[k]:
			return fmt.Errorf("root_metadata_keys lists %q twice", k)
		}
		seen[k] = true
	}
	return nil
}

// RefuseRootMetadata refuses additions a caller named with a webhook that asks
// for the root run's metadata. An agent starting a child may add hooks to it,
// and the root's metadata was stated by whoever started the tree: the agent
// could aim it at any address. A definition's hook, or a HookDef named here,
// has its URL fixed by its author.
func (a Additions) RefuseRootMetadata() error {
	check := func(e EventHooks) error {
		for _, phase := range sortedPhases(e) {
			for _, entry := range e[phase] {
				if entry.Inline != nil && len(entry.Inline.RootMetadataKeys) > 0 {
					return fmt.Errorf("%s: webhook %s: root_metadata_keys is not for a run's own webhooks; name a HookDef that lists the keys", phase, entry.Inline.Name)
				}
			}
		}
		return nil
	}
	if err := check(a.Hooks); err != nil {
		return err
	}
	for _, events := range a.ToolHooks {
		if err := check(events); err != nil {
			return err
		}
	}
	return nil
}
