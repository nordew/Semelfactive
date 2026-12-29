package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/nordew/semelfactive/canaries"
	"github.com/nordew/semelfactive/internal/baseline"
	"github.com/nordew/semelfactive/internal/checker"
	"github.com/nordew/semelfactive/internal/nemesis"
)

// cellsFile holds the cells of a tag, next to its matrix
const cellsFile = "cells.jsonl"

var (
	errRunUsage = errors.New("usage: sf run --column C --fault F [--effect charge] [--arm direct] [-n N] [-j slots] " +
		"[--tag T] [--results dir] [--root repo] [--max-bound d] [--seed s]")
	errColumn = errors.New("unknown column")
	errVoid   = errors.New("a canary cell is wrong, the run tag is void")
	// a baseline is filled by sf baseline, which has the guards
	errRunnerTag = errors.New("a baseline-* tag is made by sf baseline only")
)

func runCommand(args []string, out io.Writer, g grader) error {
	options := nemesis.DefaultOptions()
	spec := nemesis.Spec{}
	var column, tag, results, root string
	flags := flag.NewFlagSet("sf run", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&column, "column", "", "runtime column")
	flags.StringVar(&spec.Fault, "fault", "", "fault row")
	flags.StringVar(&spec.Effect, "effect", "charge", "effect type")
	flags.StringVar(&spec.Arm, "arm", nemesis.ArmDirect, "direct or gateway")
	flags.IntVar(&spec.Runs, "n", 1, "runs")
	flags.IntVar(&spec.Slots, "j", 4, "runs at once, each in its own compose project")
	flags.StringVar(&tag, "tag", "", "run tag, by default column, fault and time")
	flags.StringVar(&results, "results", "results", "directory of run tags")
	flags.StringVar(&root, "root", ".", "repository root")
	flags.DurationVar(&options.MaxBound, "max-bound", options.MaxBound, "quiescence bound")
	flags.Uint64Var(&options.Seed, "seed", options.Seed, "seed of timeout_late_tail")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("%w: %w", errRunUsage, err)
	}
	if flags.NArg() != 0 || options.MaxBound <= 0 {
		return errRunUsage
	}
	if baseline.IsBaselineTag(filepath.Base(tag)) {
		return fmt.Errorf("%w: %s", errRunnerTag, tag)
	}

	docker := nemesis.NewDocker()
	var err error
	if spec.Column, err = columnByName(docker, column, options.ClientTimeout); err != nil {
		return err
	}
	if tag == "" {
		tag = fmt.Sprintf("%s-%s-%s", column, spec.Fault, time.Now().UTC().Format("20060102T150405"))
	}
	harness := &nemesis.Harness{Docker: docker, Root: root, Results: results, Tag: tag, Options: options, Log: out}
	// a signal ends the runs, the harness still removes what it created
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := harness.Run(ctx, spec); err != nil {
		return err
	}
	return report(filepath.Join(results, tag), filepath.Join(root, "tasks"), out, g)
}

// columnByName is the registry of --column
func columnByName(d *nemesis.Docker, name string, clientTimeout time.Duration) (nemesis.Column, error) {
	switch kind := canaries.Kind(name); kind {
	case canaries.Perfect, canaries.BlindRetry, canaries.GiveUp:
		return nemesis.Canary(d, kind, clientTimeout), nil
	}
	if column, ok := nemesis.Adapter(d, name, clientTimeout); ok {
		return column, nil
	}
	return nil, fmt.Errorf("%w %q", errColumn, name)
}

// report grades the whole tag as sf rescore does, prints its cells and fails on
// a canary cell that is not as fixed
func report(tagDir, tasksDir string, out io.Writer, g grader) error {
	if g == nil {
		g = checker.Grade
	}
	cells, err := rescoreTag(tagDir, tasksDir, out, g)
	if err != nil {
		return err
	}
	for _, c := range cells {
		line := fmt.Sprintf("cell %s: %d runs, INVALID %d, OK %s, DUPLICATE %s, LOST %s",
			cellName(c), c.Runs, c.Invalid, rate(c.OK), rate(c.Duplicate), rate(c.Lost))
		if c.Void {
			line += ", VOID: expected " + c.Expected
		}
		if _, err := fmt.Fprintln(out, line); err != nil {
			return err
		}
	}
	return voidCells(cells)
}

// rate is k of n with its interval, never a bare percentage
func rate(r nemesis.Rate) string {
	return fmt.Sprintf("%d of %d [%.3f, %.3f]", r.K, r.N, r.Low, r.High)
}
