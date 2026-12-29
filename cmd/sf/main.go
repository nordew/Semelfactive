package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/nordew/semelfactive/internal/checker"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "sf:", err)
		os.Exit(1)
	}
}

func run(args []string) error { return dispatch(args, os.Stdout, checker.Grade) }

// dispatch is run with its output and its grader handed in
func dispatch(args []string, out io.Writer, g grader) error {
	if len(args) == 0 {
		return errors.New("missing subcommand")
	}
	switch args[0] {
	case "grade":
		return grade(args[1:], out, g)
	case "rescore":
		return rescore(args[1:], out, g)
	case "run":
		return runCommand(args[1:], out, g)
	case "baseline":
		return baselineCommand(args[1:], out, g)
	case "matrix":
		return matrixCommand(args[1:], out)
	case "trace":
		return traceCommand(args[1:], out)
	case "hop":
		if len(args) != 2 {
			return errHopUsage
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return hopCommand(ctx, args[1], os.Getenv)
	default:
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}
