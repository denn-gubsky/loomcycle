package codejs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers/codeslots"
)

const (
	// CompileLimit is how long whoever saves a body waits for it to compile.
	// The largest one takes about 1.5 s (see CompileBody); one that takes longer
	// than this has most likely sent the parser into something that never ends.
	CompileLimit = 10 * time.Second

	// SlotWait is how long a body that cannot wait longer waits for others to
	// end before it is refused.
	SlotWait = 2 * time.Second
)

// ErrCompileLimit: the parser or the compiler did not end in time.
var ErrCompileLimit = fmt.Errorf("compiling took longer than %s", CompileLimit)

// ValidateSlot is Validate for a body someone saves on a running server. It
// takes a slot of tenant, waits no longer than CompileLimit, and leaves a parse
// that does not end behind in its slot: the parser cannot be interrupted, so the
// tenant's two slots are what bounds the cores such bodies hold.
func ValidateSlot(ctx context.Context, slots *codeslots.Pool, tenant, src string) error {
	slot, err := slots.Acquire(ctx, tenant, SlotWait)
	if err != nil {
		return err
	}
	late := make(chan struct{})
	defer time.AfterFunc(CompileLimit, func() { close(late) }).Stop()
	result := make(chan error, 1) // an abandoned body may still write to it
	if err := slot.Run(ctx, "agent definition", late, func() {
		_, err := Validate(src)
		result <- err
	}); errors.Is(err, codeslots.ErrAbandoned) {
		return ErrCompileLimit
	} else if err != nil {
		return err
	}
	return <-result
}

// Validate parse-compiles an inline code-js body and returns its content
// hash (sha256 hex of the source bytes). It is the authorship-time check
// the AgentDef substrate runs on a `code_body` overlay so a syntax error
// is rejected at create/fork — mirroring the boot-time validateCodeAgents
// pass for filesystem agents — rather than surfacing at first fire.
//
// It compiles through CompileBody, as the compiler does at run time
// (compiler.compile), so a body that Validates here is exactly
// the body that will compile there. Pure: no Provider, no filesystem, no
// store — which keeps the tools/builtin → providers/codejs import edge
// one-directional and cycle-free.
func Validate(src string) (hash string, err error) {
	if _, err := CompileBody("code_body", src); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(src))
	return hex.EncodeToString(sum[:]), nil
}
