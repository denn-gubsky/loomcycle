package postgres

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// outageWait is how long a run's event waits for a database that is away.
	// A restart or a failover ends well within it. The run stands still
	// meanwhile, which its viewer sees as a pause.
	outageWait     = time.Minute
	outageMaxDelay = time.Second
)

// waitOutOutage runs write until it succeeds, fails for a reason of its own,
// or the database was away for the whole of wait. ctx ends it too.
//
// A connection that broke may have carried the write to its commit. landed
// says whether it did, and is asked before the write is made again.
func waitOutOutage(ctx context.Context, wait time.Duration, write func() error, landed func() (bool, error)) error {
	giveUp := time.Now().Add(wait)
	delay := 50 * time.Millisecond
	unsure := false
	for waited := false; ; waited = true {
		err := error(nil)
		done := false
		if unsure {
			done, err = landed()
		}
		if err == nil && !done {
			if err = write(); err != nil {
				unsure = unsure || !neverRan(err)
			}
		}
		if err == nil {
			if waited {
				slog.InfoContext(ctx, "store: an event was written after the database came back")
			}
			return nil
		}
		if ctx.Err() != nil || !databaseAway(err) || time.Now().Add(delay).After(giveUp) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(delay):
		}
		delay = min(delay*2, outageMaxDelay)
	}
}

// databaseAway reports an error of the connection or of a server that is
// stopping, starting or out of connections, not one of the statement.
func databaseAway(err error) bool {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pgErr.Code {
		case "57P01", "57P02", "57P03", // stopping, crashed, starting
			"53300": // too many connections
			return true
		}
		return strings.HasPrefix(pgErr.Code, "08") // a connection exception, also a pooler's
	}
	if neverRan(err) {
		return true
	}
	_, network := errors.AsType[net.Error](err)
	return network || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

// neverRan reports a failure from before the statement reached the server.
func neverRan(err error) bool {
	_, connecting := errors.AsType[*pgconn.ConnectError](err)
	return connecting || pgconn.SafeToRetry(err)
}
