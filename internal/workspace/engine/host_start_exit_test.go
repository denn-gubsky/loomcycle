package engine

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A started program's exit status is its own once it is reaped: the code it
// exited with, 128 plus the signal's number when a signal ended it (as the
// container engine's CLI reports it), and -1 while it still runs (RFC HL
// §4: a server's exited notice carries it).
func TestHostStart_ExitCodeIsTheProgramsStatusOnceReaped(t *testing.T) {
	h := &Host{}
	dir := t.TempDir()
	for _, c := range []struct {
		command string
		kill    bool
		want    int
	}{
		{command: "exit 0", want: 0},
		{command: "exit 3", want: 3},
		{command: "sleep 60", kill: true, want: 128 + 9},
		// A signal the program sends itself: no Kill from the engine.
		{command: "kill -9 $$", want: 128 + 9},
		{command: "kill -TERM $$", want: 128 + 15},
	} {
		p, err := h.Start(context.Background(), StartRequest{Workspace: "ws1", Root: dir, Dir: dir, Command: c.command})
		if err != nil {
			t.Fatal(err)
		}
		if c.kill {
			if got := p.ExitCode(); got != -1 {
				t.Errorf("%q while running: ExitCode %d, want -1", c.command, got)
			}
			if err := p.Kill(); err != nil {
				t.Fatal(err)
			}
		}
		_, _ = io.Copy(io.Discard, p.Stdout())
		select {
		case <-p.Done():
		case <-time.After(10 * time.Second):
			t.Fatalf("%q was not reaped", c.command)
		}
		if got := p.ExitCode(); got != c.want {
			t.Errorf("%q: ExitCode %d, want %d", c.command, got, c.want)
		}
	}
}

// On the container engine the status is the CLI's, which `exec` makes the
// program's own: 137 for a program SIGKILL ended in the session.
func TestContainerStart_ExitCodeIsTheCLIsStatus(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"case \"$1 $2\" in\n" +
		"  'inspect '*) echo true ;;\n" +
		"  'exec -i') exit 137 ;;\n" +
		"esac\n" +
		"exit 0\n"
	cli := filepath.Join(dir, "docker")
	if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	c := testContainer(t, func(o *ContainerOptions) { o.CLI = cli })
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(root, "ws1")
	if err := os.Mkdir(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	p, err := c.Start(context.Background(), StartRequest{Workspace: "ws1", Root: ws, Dir: ws, Command: "sleep 60"})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, p.Stdout())
	select {
	case <-p.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the client was not reaped")
	}
	if got := p.ExitCode(); got != 137 {
		t.Errorf("ExitCode %d, want the CLI's 137", got)
	}
}
