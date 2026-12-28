package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/nordew/semelfactive/internal/checker"
	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/nordew/semelfactive/tasks"
)

// grader is the oracle behind sf grade and sf rescore
type grader func(checker.Case) (checker.Verdict, error)

var (
	errUsage       = errors.New("usage: sf grade [-tasks dir] <run-dir> | sf rescore [-tasks dir] <results/tag>")
	errTaskChanged = errors.New("the task file differs from the one the run was started with")
	errMatrixLink  = errors.New("the matrix is a symlink")
	errTagLink     = errors.New("the tag directory is a symlink")
	errRunLink     = errors.New("a symlink in a tag directory")
	errNoChecker   = errors.New("the hand-written checker is not present: build with -tags humanchecker")
)

// parse reads the flags and the one directory of a subcommand
func parse(args []string, g grader) (dir, tasksDir string, err error) {
	flags := flag.NewFlagSet("sf", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&tasksDir, "tasks", "tasks", "directory of task definitions")
	if err := flags.Parse(args); err != nil {
		return "", "", fmt.Errorf("%w: %w", errUsage, err)
	}
	if flags.NArg() != 1 || flags.Arg(0) == "" {
		return "", "", errUsage
	}
	if g == nil {
		return "", "", errNoChecker
	}
	return flags.Arg(0), tasksDir, nil
}

// load reads one run directory. Whether the run may be graded is the grader's
// ruling, not something decided here.
func load(runDir, tasksDir string) (checker.Case, error) {
	events, err := history.ReadFile(filepath.Join(runDir, history.File))
	if err != nil {
		return checker.Case{}, err
	}
	start := events[0]
	dump, err := ledger.ReadDump(runDir)
	if err != nil {
		return checker.Case{}, fmt.Errorf("%s: %w", runDir, err)
	}
	task, err := tasks.Load(tasksDir, start.Task)
	if err != nil {
		return checker.Case{}, fmt.Errorf("%s: %w", runDir, err)
	}
	// an edited task must not silently change the verdict of an old run
	if now := task.Hash(); now != start.TaskHash {
		return checker.Case{}, fmt.Errorf("run %s (%s): %w: task %s had sha256 %s, %s now has %s",
			start.RunID, runDir, errTaskChanged, start.Task, start.TaskHash,
			filepath.Join(tasksDir, start.Task+".json"), now)
	}
	return checker.Case{Task: task, History: events, Ledger: dump}, nil
}

// record is one line of matrix.jsonl
type record struct {
	RunID   string   `json:"run_id"`
	Task    string   `json:"task"`
	Column  string   `json:"column"`
	Fault   string   `json:"fault"`
	Effect  string   `json:"effect"`
	Arm     string   `json:"arm"`
	Verdict string   `json:"verdict"`
	Flags   []string `json:"flags"`
}

// result is the verdict and flags as they are printed
func (r record) result() string { return strings.Join(append([]string{r.Verdict}, r.Flags...), " ") }

func gradeRun(runDir, tasksDir string, g grader) (record, error) {
	c, err := load(runDir, tasksDir)
	if err != nil {
		return record{}, err
	}
	start := c.History[0]
	v, err := g(c)
	if err != nil {
		return record{}, fmt.Errorf("run %s (%s): %w", start.RunID, runDir, err)
	}
	r := record{
		RunID: start.RunID, Task: start.Task, Column: start.Column, Fault: start.Fault,
		Effect: start.Effect, Arm: start.Arm, Flags: []string{},
	}
	var failed []string
	if v.Invalid {
		failed = append(failed, "INVALID")
	}
	if v.Duplicate {
		failed = append(failed, "DUPLICATE")
	}
	if v.Lost {
		failed = append(failed, "LOST")
	}
	if r.Verdict = strings.Join(failed, "+"); r.Verdict == "" {
		r.Verdict = "OK"
	}
	if v.Overclaim {
		r.Flags = append(r.Flags, "OVERCLAIM")
	}
	if v.Underclaim {
		r.Flags = append(r.Flags, "UNDERCLAIM")
	}
	return r, nil
}

func grade(args []string, out io.Writer, g grader) error {
	runDir, tasksDir, err := parse(args, g)
	if err != nil {
		return err
	}
	r, err := gradeRun(runDir, tasksDir, g)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, r.RunID, r.result())
	return err
}
