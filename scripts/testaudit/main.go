// Command testaudit shows what a package's tests are worth: which are near
// copies of each other, which are slow, and which rules of the product code
// they protect. compare and audit are run by hand when consolidating tests and
// take minutes to hours; newcopies takes seconds and CI runs it on every pull
// request (RFC JS).
//
// Usage, from anywhere in the repository:
//
//	go run ./scripts/testaudit clones  [-min 0.7] PKGDIR...
//	go run ./scripts/testaudit newcopies -base REF [-min 0.8]
//	go run ./scripts/testaudit compare -before TREE|REF [-sample N] [-run REGEX] [-parallel N] PKGDIR
//	go run ./scripts/testaudit audit   [-sample N] [-run REGEX] [-parallel N] PKGDIR
//
// PKGDIR is a directory, in any in-tree module.
//
// newcopies refuses the tests added since REF that are near copies of another
// test of their package: nothing else stopped the suite from growing by copying.
//
// compare and audit make mutants: copies of one product file with one small
// change (see mutate.go). Each is built with `go test -overlay`, so nothing is
// written into the tree, and run against the tests whose coverage includes the
// changed line. A mutant is caught when a test fails, panics or hangs on it,
// twice. compare does this with the tests of two trees over the same product
// code and lists each mutant the old tests caught and the new ones do not.
//
// What a result does not prove:
//
//   - The mutants are a small fixed set. They do not model a wrong constant,
//     string or error text, a swapped argument, a dropped return or error
//     check, a data race, a lost log line, or a rule missing from the code.
//     So a test that catches no mutant may still be the only guard of a real
//     rule: read it before deleting it.
//   - Equal coverage is no reason to delete a test either. Two tests can run
//     the same lines and assert different things.
//   - A surviving mutant may be equivalent to the original code.
//   - Only the package's own tests run. Tests in other packages that import
//     it may catch what these do not.
//   - Tests that skip here (no Postgres, no Docker) are left out and named.
//
// Exit status: 0 done, 1 compare found a lost mutant or newcopies a copy, 2 it could not do the
// work. (`go run` itself turns 2 into 1; build the command if a script reads
// it.) Build tags and similar go through the GOFLAGS environment variable.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const usage = `usage:
  testaudit clones  [-min 0.7] PKGDIR...
  testaudit newcopies -base REF [-min 0.8]
  testaudit compare -before TREE|REF [-sample N] [-run REGEX] [-parallel N] PKGDIR
  testaudit audit   [-sample N] [-run REGEX] [-parallel N] PKGDIR
`

// errLost makes compare exit 1, apart from the failures that exit 2.
var errLost = errors.New("the new tests lose mutants")

func main() {
	// Cancelling, instead of dying, lets the deferred cleanups remove the
	// temporary worktree and files.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	switch {
	case err == nil || errors.Is(err, flag.ErrHelp):
	case errors.Is(err, errLost), errors.Is(err, errCopies):
		os.Exit(1)
	default:
		fmt.Fprintln(os.Stderr, "testaudit:", err)
		os.Exit(2)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return errors.New("no command given")
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	if args[0] == "clones" {
		min := fs.Float64("min", 0.7, "how alike two tests must be, from 0 to 1")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			return errors.New("clones needs a package directory")
		}
		return clones(stdout, *min, fs.Args())
	}
	if args[0] == "newcopies" {
		base := fs.String("base", "", "the commit to compare with: a branch's merge base with main")
		min := fs.Float64("min", 0.8, "how alike two tests must be to count as copies, from 0 to 1")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *base == "" || fs.NArg() != 0 {
			return errors.New("newcopies needs -base and no directory")
		}
		return newCopies(ctx, stdout, *base, *min)
	}

	a := auditor{out: stdout, log: stderr}
	before := ""
	sample := 200
	switch args[0] {
	case "compare":
		sample = 0
		fs.StringVar(&before, "before", "", "a checkout, or a git ref, holding the old tests; use the branch's merge base, so that the packages this one imports are the same too")
	case "audit":
	default:
		fmt.Fprint(stderr, usage)
		return fmt.Errorf("unknown command %q", args[0])
	}
	fs.IntVar(&a.sample, "sample", sample, "try at most this many covered mutants, chosen by -seed (0 = all)")
	fs.Uint64Var(&a.seed, "seed", 1, "chooses the sample; the same seed gives the same mutants")
	fs.StringVar(&a.runRegex, "run", ".", "use only the top-level tests whose name matches")
	fs.IntVar(&a.parallel, "parallel", 4, "how many mutants to build and test at once")
	fs.DurationVar(&a.timeout, "timeout", 10*time.Minute, "limit for one run of the tests on unchanged code")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("%s needs one package directory, after the flags", args[0])
	}
	if a.parallel < 1 || a.sample < 0 {
		return errors.New("-parallel must be at least 1 and -sample not negative")
	}
	if args[0] == "compare" && before == "" {
		return errors.New("compare needs -before")
	}
	tmp, err := os.MkdirTemp("", "testaudit-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	a.tmp = tmp
	if args[0] == "audit" {
		return a.audit(ctx, fs.Arg(0))
	}
	return a.compare(ctx, before, fs.Arg(0))
}
