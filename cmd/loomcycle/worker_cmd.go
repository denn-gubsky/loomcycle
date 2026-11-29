package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/denn-gubsky/loomcycle/internal/conversion/worker"
	"github.com/denn-gubsky/loomcycle/internal/convert"
	"github.com/denn-gubsky/loomcycle/internal/transcribe/vision"
	"github.com/denn-gubsky/loomcycle/internal/workerlink"
	wsworker "github.com/denn-gubsky/loomcycle/internal/workspace/worker"
)

// runWorker is `loomcycle worker` (RFC GO): by default a conversion worker that dials
// the dispatcher and runs the conversions it is handed. It loads no config,
// opens no store and holds no provider key; the core it serves keeps every
// file's path and grant to itself and sends only bytes. Its helper commands
// come from its own environment, never from the dispatcher: a job names what
// to do, not what to run.
func runWorker(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("worker", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dispatcher := fs.String("dispatcher", os.Getenv("LOOMCYCLE_WORKER_DISPATCHER"),
		"the dispatchers to attach to, comma-separated: unix:///path/to/socket, host:port, or dns:///name:port for every address of a name (default $LOOMCYCLE_WORKER_DISPATCHER)")
	id := fs.String("id", "", "this worker's name to the dispatcher (default host-pid-random)")
	parentPID := fs.Int("parent-pid", 0, "exit when this process is no longer the parent (set by the core for its children)")
	oomAdj := fs.Int("oom-score-adj", 0, "on Linux, raise this process's OOM score to this value (the core sets 1000 for its children)")
	role := fs.String("role", "conversion", "what this worker does: conversion (convert files), workspace (hold workspaces and run their ops, RFC GW) or docker-filter (hold the Docker socket for a workspace worker on the container engine, RFC HJ)")
	personal := fs.Bool("personal", false, "with --role workspace: a personal worker, on a user's own machine, offering its --root folders (RFC GW P13)")
	var roots []wsworker.Root
	fs.Func("root", "with --personal: a folder offered as a workspace, as name=path (repeatable); the path never leaves this machine", func(v string) error {
		r, err := parseWorkerRoot(v)
		if err == nil {
			roots = append(roots, r)
		}
		return err
	})
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if (*personal || len(roots) > 0) && *role != "workspace" {
		fmt.Fprintln(stderr, "loomcycle worker: --personal and --root need --role workspace")
		return 2
	}
	if *oomAdj != 0 && runtime.GOOS == "linux" {
		// Raising one's own score needs no privilege; a failure only means
		// the kernel weighs this worker like any other process.
		if err := os.WriteFile("/proc/self/oom_score_adj", []byte(strconv.Itoa(*oomAdj)), 0o600); err != nil {
			slog.Warn("worker could not raise its OOM score", "err", err)
		}
	}
	switch *role {
	case "conversion":
	case "workspace":
		return runWorkspaceWorker(*dispatcher, *id, *parentPID, *personal, roots, stderr)
	case "docker-filter":
		return runDockerFilter(*id, stderr)
	default:
		fmt.Fprintf(stderr, "loomcycle worker: --role %q: want conversion, workspace or docker-filter\n", *role)
		return 2
	}
	slots := 1
	if v := strings.TrimSpace(os.Getenv("LOOMCYCLE_WORKER_SLOTS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 64 {
			fmt.Fprintf(stderr, "loomcycle worker: LOOMCYCLE_WORKER_SLOTS: %q is not a whole number from 1 to 64\n", v)
			return 2
		}
		slots = n
	}
	tlsCfg, err := workerTLS()
	if err != nil {
		fmt.Fprintf(stderr, "loomcycle worker: %v\n", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	opt := workerHelpers()
	opt.Target = *dispatcher
	// Trimmed as the runtime trims it: a secret file's trailing newline
	// must not make two equal tokens differ.
	opt.Token = strings.TrimSpace(os.Getenv("LOOMCYCLE_WORKER_TOKEN"))
	opt.Slots, opt.Scratch, opt.ID = slots, os.Getenv("LOOMCYCLE_WORKER_SCRATCH"), *id
	opt.BuildVersion, opt.ParentPID = buildVersion, *parentPID
	opt.TLS, opt.Insecure = tlsCfg, os.Getenv("LOOMCYCLE_WORKER_INSECURE") == "1"
	err = worker.Run(ctx, opt)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, worker.ErrRefused):
		fmt.Fprintf(stderr, "loomcycle worker: %v\n", err)
		return 2
	}
	fmt.Fprintf(stderr, "loomcycle worker: %v\n", err)
	return 1
}

// workerHelpers are a conversion worker's helpers and image re-encoder,
// from this process's environment. A workspace worker reads the same ones
// to report the labels of the conversion child it starts (RFC GW D34): the
// child is this binary, started with this environment.
func workerHelpers() worker.Options {
	wrapper := strings.TrimSpace(os.Getenv("LOOMCYCLE_HELPER_WRAPPER"))
	helperFrom := func(env, key string) *convert.Helper {
		if cmd := strings.TrimSpace(os.Getenv(env)); cmd != "" {
			return &convert.Helper{Key: key, Command: cmd, Wrapper: wrapper}
		}
		return nil
	}
	return worker.Options{
		Rasterize:   helperFrom("LOOMCYCLE_WORKER_RASTERIZE_COMMAND", "transcription.ocr.rasterize"),
		Media:       helperFrom("LOOMCYCLE_WORKER_MEDIA_COMMAND", "transcription.stt.media"),
		Encode:      helperFrom("LOOMCYCLE_WORKER_ENCODE_COMMAND", "speech.encode"),
		WritePDF:    pdfHelper(wrapper),
		Draw:        diagramHelper(wrapper),
		DjVuText:    defaultedHelper("LOOMCYCLE_WORKER_DJVU_TEXT_COMMAND", convert.DjVuTextProgram, convert.DefaultDjVuTextCommand, convert.DjVuTextHelperKey, wrapper),
		DjVuInspect: defaultedHelper("LOOMCYCLE_WORKER_DJVU_INSPECT_COMMAND", convert.DjVuInspectProgram, convert.DefaultDjVuInspectCommand, convert.DjVuInspectHelperKey, wrapper),
		DjVuRasterize: defaultedHelper("LOOMCYCLE_WORKER_DJVU_RASTERIZE_COMMAND", convert.DjVuRasterizeProgram, convert.DefaultDjVuRasterizeCommand,
			convert.DjVuRasterizeHelperKey, wrapper),
		Images: vision.NewReencoder(),
	}
}

// pdfHelper is the PDF render helper (RFC GR P2): the operator's
// LOOMCYCLE_WORKER_WRITE_COMMAND, else Typst when it is installed here. With
// neither, the worker takes no PDF renders and says nothing of it: most
// workers that lack Typst were never meant to typeset.
func pdfHelper(wrapper string) *convert.Helper {
	cmd := strings.TrimSpace(os.Getenv("LOOMCYCLE_WORKER_WRITE_COMMAND"))
	if cmd == "" {
		if _, err := exec.LookPath("typst"); err != nil {
			return nil
		}
		cmd = convert.DefaultPDFCommand
	}
	return &convert.Helper{Key: convert.PDFHelperKey, Command: cmd, Wrapper: wrapper}
}

// diagramHelper draws Mermaid diagrams (RFC GR P4d): the operator's
// LOOMCYCLE_WORKER_MERMAID_COMMAND, else the default renderer when it is
// installed here. With neither, the worker takes no diagrams; a render's
// diagrams then stay code.
func diagramHelper(wrapper string) *convert.Helper {
	cmd := strings.TrimSpace(os.Getenv("LOOMCYCLE_WORKER_MERMAID_COMMAND"))
	if cmd == "" {
		if _, err := exec.LookPath(convert.DiagramProgram); err != nil {
			return nil
		}
		cmd = convert.DefaultDiagramCommand
	}
	return &convert.Helper{Key: convert.DiagramHelperKey, Command: cmd, Wrapper: wrapper}
}

// defaultedHelper is a DjVu helper (RFC GV P3, P4): the operator's command
// from env, else def when prog is installed here. With neither, the worker
// reads no DjVu (the text helper), reads it without an outline and metadata
// (inspect), or renders no page for OCR (rasterize).
func defaultedHelper(env, prog, def, key, wrapper string) *convert.Helper {
	cmd := strings.TrimSpace(os.Getenv(env))
	if cmd == "" {
		if _, err := exec.LookPath(prog); err != nil {
			return nil
		}
		cmd = def
	}
	return &convert.Helper{Key: key, Command: cmd, Wrapper: wrapper}
}

// workerTLS is the TLS a worker dials network dispatchers with, from its
// environment: LOOMCYCLE_WORKER_TLS_CA turns it on (a CA file, or "system"
// for the system roots), LOOMCYCLE_WORKER_TLS_CERT and _KEY are a client
// certificate for an endpoint that requires one, and _SERVER_NAME overrides
// the name the dispatcher's certificate is checked against. nil when unset.
func workerTLS() (*tls.Config, error) {
	ca := strings.TrimSpace(os.Getenv("LOOMCYCLE_WORKER_TLS_CA"))
	cert := strings.TrimSpace(os.Getenv("LOOMCYCLE_WORKER_TLS_CERT"))
	key := strings.TrimSpace(os.Getenv("LOOMCYCLE_WORKER_TLS_KEY"))
	name := strings.TrimSpace(os.Getenv("LOOMCYCLE_WORKER_TLS_SERVER_NAME"))
	if ca == "" {
		if cert != "" || key != "" || name != "" {
			return nil, fmt.Errorf("LOOMCYCLE_WORKER_TLS_CA turns TLS on; set it (a CA file, or \"system\") with the other LOOMCYCLE_WORKER_TLS_* settings")
		}
		return nil, nil
	}
	if ca == "system" {
		ca = ""
	}
	return workerlink.ClientTLS(ca, cert, key, name)
}
