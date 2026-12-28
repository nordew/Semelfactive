// Command sfdouble serves the billing, mail and deploy doubles and their control API.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "sfdouble:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("missing subcommand")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch args[0] {
	case "serve":
		return listenAndServe(ctx, os.Getenv)
	case "health":
		return health(ctx, os.Getenv)
	default:
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}
