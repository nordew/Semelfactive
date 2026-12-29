// Package baseline is the preregistered grid of the baseline matrix and the
// runner that fills a results tag with it.
package baseline

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/nordew/semelfactive/canaries"
	"github.com/nordew/semelfactive/internal/nemesis"
)

// File is the preregistration, at the root of the repository.
const File = "PREREGISTRATION.md"

// Grid is the cells of a matrix, all in the direct arm.
type Grid struct {
	N       int      `json:"n"`
	Columns []string `json:"columns"`
	Faults  []string `json:"faults"`
	Effects []string `json:"effects"`
}

// Key names one cell.
type Key struct{ Column, Fault, Effect string }

// Cell is one cell of a grid. NA says why the cell is not run, empty when it is.
type Cell struct {
	Key
	NA string
}

// RunName is the directory of one of the cell's runs.
func (c Cell) RunName(index int) string {
	return nemesis.RunName(c.Column, c.Fault, c.Effect, nemesis.ArmDirect, index)
}

// CanaryKind is the canary a column name stands for.
func CanaryKind(column string) (canaries.Kind, bool) {
	kind := canaries.Kind(column)
	return kind, kind == canaries.Perfect || kind == canaries.BlindRetry || kind == canaries.GiveUp
}

// Cells lists the grid, the canary columns first: a wrong one voids the tag,
// which is better known before the adapters have run for hours.
func (g Grid) Cells(column func(string) nemesis.Column) []Cell {
	columns := slices.Clone(g.Columns)
	rank := func(name string) int {
		if _, ok := CanaryKind(name); ok {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(columns, func(a, b string) int { return rank(a) - rank(b) })
	var cells []Cell
	for _, name := range columns {
		c := column(name)
		for _, fault := range g.Faults {
			reason, _ := nemesis.NotApplicable(c, fault)
			for _, effect := range g.Effects {
				cells = append(cells, Cell{Key{name, fault, effect}, reason})
			}
		}
	}
	return cells
}

// Prediction is what the preregistration says of one cell: a guess, what had
// been seen of it before the tag, or what follows from a seen cell of the same
// fault on another effect. Only a guess is a prediction.
type Prediction struct {
	Verdict      string
	Why          string
	Observed     bool
	Extrapolated bool
}

// Prereg is the data lines of the preregistration.
type Prereg struct {
	Grid
	Predictions map[Key]Prediction
	// NotApplicable holds the reason by column and fault.
	NotApplicable map[[2]string]string
}

var errPrereg = errors.New("bad preregistration")

var verdicts = []string{"OK", "DUPLICATE", "LOST", "DUPLICATE+LOST"}

// Load reads the preregistration at path.
func Load(path string) (Prereg, error) {
	f, err := os.Open(path)
	if err != nil {
		return Prereg{}, fmt.Errorf("preregistration: %w", err)
	}
	defer func() { _ = f.Close() }() // only read from
	p, err := Parse(f)
	if err != nil {
		return Prereg{}, fmt.Errorf("%s: %w", path, err)
	}
	return p, nil
}

// Parse reads the lines that start with "n:", "columns:", "faults:",
// "effects:", "- guess:", "- extrapolated:", "- observed:" and "- n/a:". The rest is prose.
func Parse(r io.Reader) (Prereg, error) {
	p := Prereg{Predictions: map[Key]Prediction{}, NotApplicable: map[[2]string]string{}}
	s := bufio.NewScanner(r)
	for n := 1; s.Scan(); n++ {
		if err := p.line(s.Text()); err != nil {
			return Prereg{}, fmt.Errorf("%w: line %d: %w", errPrereg, n, err)
		}
	}
	if err := s.Err(); err != nil {
		return Prereg{}, fmt.Errorf("%w: %w", errPrereg, err)
	}
	if p.N == 0 || len(p.Columns) == 0 || len(p.Faults) == 0 || len(p.Effects) == 0 {
		return Prereg{}, fmt.Errorf("%w: needs n, columns, faults and effects", errPrereg)
	}
	return p, nil
}

func list(s string) []string {
	out := strings.Split(s, ",")
	for i := range out {
		out[i] = strings.TrimSpace(out[i])
	}
	return out
}

func (p *Prereg) line(line string) error {
	name, rest, ok := strings.Cut(line, ": ")
	if !ok {
		return nil
	}
	switch name {
	case "n":
		n, err := strconv.Atoi(rest)
		if err != nil || n < 1 || p.N != 0 {
			return fmt.Errorf("n is one positive number, got %q", rest)
		}
		p.N = n
	case "columns":
		p.Columns = list(rest)
	case "faults":
		p.Faults = list(rest)
	case "effects":
		p.Effects = list(rest)
	case "- guess", "- observed", "- extrapolated":
		return p.prediction(rest, name)
	case "- n/a":
		return p.notApplicable(rest)
	}
	return nil
}

// known checks each of names against the header
func known(what string, names, header []string) error {
	for _, name := range names {
		if !slices.Contains(header, name) {
			return fmt.Errorf("unknown %s %q", what, name)
		}
	}
	return nil
}

// prediction reads "column | fault | effects | verdict | why"
func (p *Prereg) prediction(rest, kind string) error {
	f := strings.SplitN(rest, "|", 5)
	if len(f) != 5 || strings.TrimSpace(f[4]) == "" {
		return errors.New("want column | fault | effects | verdict | why")
	}
	column, fault, effects := strings.TrimSpace(f[0]), strings.TrimSpace(f[1]), list(f[2])
	verdict, why := strings.TrimSpace(f[3]), strings.TrimSpace(f[4])
	if err := errors.Join(known("column", []string{column}, p.Columns), known("fault", []string{fault}, p.Faults),
		known("effect", effects, p.Effects), known("verdict", []string{verdict}, verdicts)); err != nil {
		return err
	}
	for _, effect := range effects {
		key := Key{column, fault, effect}
		if _, ok := p.Predictions[key]; ok {
			return fmt.Errorf("%s %s %s has a line already", column, fault, effect)
		}
		p.Predictions[key] = Prediction{Verdict: verdict, Why: why, Observed: kind == "- observed", Extrapolated: kind == "- extrapolated"}
	}
	return nil
}

// notApplicable reads "columns | faults | why"
func (p *Prereg) notApplicable(rest string) error {
	f := strings.SplitN(rest, "|", 3)
	if len(f) != 3 || strings.TrimSpace(f[2]) == "" {
		return errors.New("want columns | faults | why")
	}
	columns, faults := list(f[0]), list(f[1])
	if err := errors.Join(known("column", columns, p.Columns), known("fault", faults, p.Faults)); err != nil {
		return err
	}
	for _, column := range columns {
		for _, fault := range faults {
			key := [2]string{column, fault}
			if _, ok := p.NotApplicable[key]; ok {
				return fmt.Errorf("%s %s is n/a already", column, fault)
			}
			p.NotApplicable[key] = strings.TrimSpace(f[2])
		}
	}
	return nil
}

var (
	dependencyList = regexp.MustCompile(`(?s)\ndependencies = \[(.*?)\n\]`)
	dependency     = regexp.MustCompile(`"([A-Za-z0-9_.-]+)`)
)

// Packages is the locked version of each direct dependency of an adapter.
func Packages(adapters, dir string) (map[string]string, error) {
	project, err := os.ReadFile(filepath.Join(adapters, dir, "pyproject.toml"))
	if err != nil {
		return nil, fmt.Errorf("packages: %w", err)
	}
	lock, err := os.ReadFile(filepath.Join(adapters, dir, "uv.lock"))
	if err != nil {
		return nil, fmt.Errorf("packages: %w", err)
	}
	listed := dependencyList.FindSubmatch(project)
	if listed == nil {
		return nil, fmt.Errorf("packages: %s lists no dependencies", dir)
	}
	out := map[string]string{}
	for _, m := range dependency.FindAllSubmatch(listed[1], -1) {
		name := string(m[1])
		locked := regexp.MustCompile(`\nname = "` + regexp.QuoteMeta(name) + `"\nversion = "([^"]+)"`).FindSubmatch(lock)
		if locked == nil {
			return nil, fmt.Errorf("packages: %s is not locked in %s", name, dir)
		}
		out[name] = string(locked[1])
	}
	return out, nil
}
