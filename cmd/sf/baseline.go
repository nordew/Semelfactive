package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/nordew/semelfactive/internal/baseline"
	"github.com/nordew/semelfactive/internal/checker"
	"github.com/nordew/semelfactive/internal/nemesis"
)

// the default tag. Every baseline-* tag is run whole and as preregistered or not
// at all.
const baselineTag = "baseline-v1"

const gitTimeout = time.Minute

var (
	errBaselineUsage = errors.New("usage: sf baseline [--dry-run] [--tag baseline-v1] [--results dir] [--root repo] [-j 4]; " +
		"for another tag also [--n N] [--columns a,b] [--faults a,b] [--effects a,b] [--unsafe-test]")
	errRestricted = errors.New("not offered for a baseline tag, which is baseline-vK and run as preregistered")
	errRunning    = errors.New("another runner holds the tag")
	errBinary     = errors.New("sf is not a clean build of HEAD, build it in the tagged tree with go build -buildvcs=true")
)

type baselineOptions struct {
	root, results, tag       string
	slots, n                 int
	columns, faults, effects string
	dryRun, unsafe           bool
}

func parseBaseline(args []string) (baselineOptions, error) {
	o := baselineOptions{}
	flags := flag.NewFlagSet("sf baseline", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&o.root, "root", ".", "repository root")
	flags.StringVar(&o.results, "results", "", "directory of run tags, by default results in the root")
	flags.StringVar(&o.tag, "tag", baselineTag, "run tag")
	flags.IntVar(&o.slots, "j", 4, "runs at once")
	flags.IntVar(&o.n, "n", 0, "runs per cell")
	flags.StringVar(&o.columns, "columns", "", "only these columns")
	flags.StringVar(&o.faults, "faults", "", "only these faults")
	flags.StringVar(&o.effects, "effects", "", "only these effects")
	flags.BoolVar(&o.dryRun, "dry-run", false, "print the cells and stop, without docker")
	flags.BoolVar(&o.unsafe, "unsafe-test", false, "for tests of the runner: run a dirty or untagged tree")
	if err := flags.Parse(args); err != nil {
		return o, fmt.Errorf("%w: %w", errBaselineUsage, err)
	}
	if flags.NArg() != 0 || o.slots < 1 || o.tag == "." || o.tag == ".." || o.tag == "" ||
		strings.ContainsRune(o.tag, '/') || strings.HasSuffix(o.tag, baseline.AbortedDir("")) {
		return o, errBaselineUsage
	}
	given := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if baseline.IsBaselineTag(o.tag) {
		for _, name := range []string{"unsafe-test", "n", "columns", "faults", "effects"} {
			if given[name] {
				return o, fmt.Errorf("--%s is %w", name, errRestricted)
			}
		}
		if !baseline.Numbered(o.tag) {
			return o, fmt.Errorf("the tag %q is %w", o.tag, errRestricted)
		}
	}
	if given["n"] && o.n < 1 {
		return o, errBaselineUsage
	}
	if o.results == "" {
		o.results = filepath.Join(o.root, "results")
	}
	return o, nil
}

// narrow keeps the named entries of a header, all of them for no name
func narrow(header []string, names string) ([]string, error) {
	if names == "" {
		return header, nil
	}
	var out []string
	for _, name := range strings.Split(names, ",") {
		if !slices.Contains(header, name) {
			return nil, fmt.Errorf("%w: %q is not in the preregistration", errBaselineUsage, name)
		}
		out = append(out, name)
	}
	return out, nil
}

func (o baselineOptions) grid(p baseline.Prereg) (g baseline.Grid, err error) {
	g = p.Grid
	if o.n > 0 {
		g.N = o.n
	}
	var errColumns, errFaults, errEffects error
	g.Columns, errColumns = narrow(g.Columns, o.columns)
	g.Faults, errFaults = narrow(g.Faults, o.faults)
	g.Effects, errEffects = narrow(g.Effects, o.effects)
	return g, errors.Join(errColumns, errFaults, errEffects)
}

// gitIn runs git in the repository at root
func gitIn(root string) baseline.Git {
	return func(ctx context.Context, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, gitTimeout)
		defer cancel()
		var errOut strings.Builder
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", root}, args...)...)
		cmd.Stderr = &errOut
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(errOut.String()))
		}
		return string(out), nil
	}
}

// inTree lists, relative to root, the paths that lie inside it
func inTree(root string, paths ...string) ([]string, error) {
	base, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, path := range paths {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(base, abs)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			out = append(out, filepath.ToSlash(rel))
		}
	}
	return out, nil
}

// checkBinary refuses a binary that was not built, with VCS stamping, from the
// clean tree at head
func checkBinary(info *debug.BuildInfo, ok bool, head string) error {
	if !ok || info == nil {
		return fmt.Errorf("%w: it carries no build information", errBinary)
	}
	settings := map[string]string{}
	for _, s := range info.Settings {
		settings[s.Key] = s.Value
	}
	switch {
	case settings["vcs.modified"] != "false":
		return fmt.Errorf("%w: vcs.modified is %q", errBinary, settings["vcs.modified"])
	case settings["vcs.revision"] != head:
		return fmt.Errorf("%w: vcs.revision is %q, HEAD is %s", errBinary, settings["vcs.revision"], head)
	}
	return nil
}

// lockTag keeps a second runner off the tag, which would take this one's running
// runs for runs that were cut short
func lockTag(tag string) (unlock func(), err error) {
	if err := os.MkdirAll(tag, 0o755); err != nil {
		return nil, err
	}
	f, err := os.Open(tag)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(fmt.Errorf("%w: %s: %w", errRunning, tag, err), f.Close())
	}
	return func() { _ = f.Close() }, nil // closing drops the lock
}

func baselineCommand(args []string, out io.Writer, g grader) error {
	o, err := parseBaseline(args)
	if err != nil {
		return err
	}
	if g == nil {
		g = checker.Grade
	}
	prereg, err := baseline.Load(filepath.Join(o.root, baseline.File))
	if err != nil {
		return err
	}
	grid, err := o.grid(prereg)
	if err != nil {
		return err
	}
	options := nemesis.DefaultOptions()
	docker := nemesis.NewDocker()
	columns := map[string]nemesis.Column{}
	for _, name := range grid.Columns {
		if columns[name], err = columnByName(docker, name, options.ClientTimeout); err != nil {
			return err
		}
	}
	tag := filepath.Join(o.results, o.tag)
	// the ids of the images the tag started with, once it has
	var made map[string]string
	tasksDir := filepath.Join(o.root, "tasks")
	var runner *baseline.Runner
	runner = &baseline.Runner{
		Tag: tag, N: grid.N, Cells: grid.Cells(func(name string) nemesis.Column { return columns[name] }), Log: out,
		Verdict: func(dir string) (string, error) {
			r, err := gradeRun(dir, tasksDir, g)
			return r.Verdict, err
		},
		Run: func(ctx context.Context, c baseline.Cell, indices []int) error {
			h := &nemesis.Harness{Docker: docker, Root: o.root, Results: o.results, Tag: o.tag, Options: options, Log: out, Images: made, OnRun: runner.Made}
			return h.Run(ctx, nemesis.Spec{
				Column: columns[c.Column], Fault: c.Fault, Effect: c.Effect, Arm: nemesis.ArmDirect,
				Runs: len(indices), Only: indices, Slots: o.slots,
			})
		},
	}
	if o.dryRun {
		return printPlan(out, o.tag, runner)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	return o.run(ctx, runner, grid, columns, docker, &made, tasksDir, g)
}

func printPlan(out io.Writer, tag string, r *baseline.Runner) error {
	var lines strings.Builder
	var cells, runs, na, left int
	for _, c := range r.Cells {
		name := fmt.Sprintf("%s %s %s %s", c.Column, c.Fault, c.Effect, nemesis.ArmDirect)
		if c.NA != "" {
			na++
			fmt.Fprintf(&lines, "n/a %s: %s\n", name, c.NA)
			continue
		}
		done, err := r.Finished(c)
		if err != nil {
			return err
		}
		cells, runs, left = cells+1, runs+r.N, left+r.N-done
		fmt.Fprintf(&lines, "cell %s: %d of %d runs\n", name, done, r.N)
	}
	fmt.Fprintf(&lines, "tag %s: %d cells, %d runs, %d n/a, %d runs to make\n", tag, cells, runs, na, left)
	_, err := io.WriteString(out, lines.String())
	return err
}

// run checks the tree, records what the tag is made from, fills it and writes
// its matrix
func (o baselineOptions) run(ctx context.Context, r *baseline.Runner, grid baseline.Grid, columns map[string]nemesis.Column,
	docker *nemesis.Docker, made *map[string]string, tasksDir string, g grader,
) error {
	git := gitIn(o.root)
	exclude, err := inTree(o.root, r.Tag, baseline.AbortedDir(r.Tag))
	if err != nil {
		return err
	}
	start := baseline.Start{Time: time.Now().UTC().Truncate(time.Second), Slots: o.slots}
	if o.unsafe {
		if start.Commit, err = baseline.Head(ctx, git); err != nil {
			return err
		}
	} else if start.Commit, err = baseline.CheckTree(ctx, git, baseline.PreregTagFor(o.tag), exclude); err != nil {
		return err
	}
	if start.Status, err = baseline.Status(ctx, git, exclude); err != nil {
		return err
	}
	start.Clean = start.Status == ""
	// the tree being the tagged one says nothing of the binary that runs
	if !o.unsafe && baseline.IsBaselineTag(o.tag) {
		info, ok := debug.ReadBuildInfo()
		if err := checkBinary(info, ok, start.Commit); err != nil {
			return err
		}
	}
	manifest, ok, err := baseline.ReadManifest(r.Tag)
	if err != nil {
		return err
	}
	if ok && !o.unsafe && len(manifest.Starts) > 0 {
		if err := baseline.SameCode(ctx, git, manifest.Starts[0].Commit); err != nil {
			return err
		}
	}
	unlock, err := lockTag(r.Tag)
	if err != nil {
		return err
	}
	defer unlock()

	var used []nemesis.Column
	start.Packages = map[string]map[string]string{}
	for _, name := range grid.Columns {
		used = append(used, columns[name])
		if a, ok := columns[name].(nemesis.AdapterColumn); ok {
			if start.Packages[name], err = baseline.Packages(filepath.Join(o.root, "adapters"), a.Dir); err != nil {
				return err
			}
		}
	}
	build := func(ctx context.Context) (map[string]string, error) { return docker.BuildAll(ctx, o.root, used) }
	if start.Images, err = baseline.TagImages(ctx, r.Tag, build, docker.HasImage); err != nil {
		return err
	}
	*made = start.Images
	if err := baseline.RecordStart(r.Tag, grid, start); err != nil {
		return err
	}

	runErr := r.Execute(ctx)
	if ctx.Err() != nil {
		return fmt.Errorf("%w: %w", nemesis.ErrInterrupted, runErr)
	}
	// a cell that failed may have left runs cut short, which cannot be graded
	for _, c := range r.Cells {
		if c.NA == "" {
			if _, err := r.State(c); err != nil {
				runErr = errors.Join(runErr, err)
			}
		}
	}
	_, scoreErr := rescoreTag(r.Tag, tasksDir, io.Discard, g)
	return errors.Join(runErr, scoreErr)
}
