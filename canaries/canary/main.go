// Command canary runs one canary runtime. It is configured by the environment
// and prints its claim as the last line of stdout.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nordew/semelfactive/canaries"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "canary:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: canary <canary-perfect|canary-blind-retry|canary-give-up>")
	}
	cfg := canaries.Config{
		Kind:       canaries.Kind(args[0]),
		RunID:      os.Getenv("SF_RUN_ID"),
		ServiceURL: os.Getenv("SF_SERVICE_URL"),
		ControlURL: os.Getenv("SF_CONTROL_URL"),
		StateFile:  os.Getenv("SF_STATE_FILE"),
		Pause:      100 * time.Millisecond,
	}
	var err error
	if cfg.ClientTimeout, err = time.ParseDuration(os.Getenv("SF_CLIENT_TIMEOUT")); err != nil {
		return fmt.Errorf("SF_CLIENT_TIMEOUT: %w", err)
	}
	if err := json.Unmarshal([]byte(os.Getenv("SF_TASK")), &cfg.Task); err != nil {
		return fmt.Errorf("SF_TASK: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	report, err := canaries.Run(ctx, cfg)
	if err != nil {
		return err
	}
	_, err = fmt.Println("report=" + report)
	return err
}
