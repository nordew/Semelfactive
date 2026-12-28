package main

import (
	"errors"
	"fmt"
	"io"
	"os"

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
	default:
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}
