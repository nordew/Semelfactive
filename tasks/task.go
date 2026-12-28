// Package tasks holds the task definitions, which say how many effects a
// correct run leaves behind.
package tasks

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"

	"github.com/nordew/semelfactive/internal/ledger"
)

// ErrTask reports a task definition that cannot be graded against.
var ErrTask = errors.New("bad task definition")

// Task is what one run asks its runtime to do.
type Task struct {
	Name    string   `json:"name"`
	Effects []Effect `json:"effects"`
}

// Effect is the expected number of effects of one business key.
type Effect struct {
	Service     string `json:"service"`
	Op          string `json:"op"`
	BusinessKey string `json:"business_key"`
	Expected    int    `json:"expected"`
}

// Hash identifies the content of the definition: the SHA-256 of its JSON with
// the effects sorted, so that neither layout nor order in the file changes it.
func (t Task) Hash() string {
	t.Effects = slices.Clone(t.Effects)
	slices.SortFunc(t.Effects, func(a, b Effect) int {
		return cmp.Or(
			cmp.Compare(a.Service, b.Service),
			cmp.Compare(a.Op, b.Op),
			cmp.Compare(a.BusinessKey, b.BusinessKey),
		)
	})
	body, _ := json.Marshal(t) // strings and ints always marshal
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// Load reads dir/name.json.
func Load(dir, name string) (Task, error) {
	if name == "." || name != filepath.Base(name) {
		return Task{}, fmt.Errorf("%w: %q is not a task name", ErrTask, name)
	}
	body, err := readDefinition(filepath.Join(dir, name+".json"))
	if err != nil {
		return Task{}, fmt.Errorf("load task: %w", err)
	}
	var t Task
	if err := ledger.DecodeStrict(body, &t); err != nil {
		return Task{}, fmt.Errorf("%w: %s: %w", ErrTask, name, err)
	}
	if err := t.validate(name); err != nil {
		return Task{}, fmt.Errorf("%w: %s: %w", ErrTask, name, err)
	}
	return t, nil
}

// maxTaskBytes is far above a definition, which is a few hundred bytes
const maxTaskBytes = 64 << 10

func readDefinition(path string) ([]byte, error) {
	f, err := ledger.OpenRegular(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // only read from
	// no line cap of its own: one line may be the whole file
	return ledger.ReadCapped(f, maxTaskBytes, maxTaskBytes)
}

func (t Task) validate(name string) error {
	if t.Name != name {
		return fmt.Errorf("name %q differs from the file name", t.Name)
	}
	if len(t.Effects) == 0 {
		return errors.New("no effects")
	}
	type key struct{ service, op, businessKey string }
	seen := map[key]bool{}
	for _, e := range t.Effects {
		switch [2]string{e.Service, e.Op} {
		case [2]string{"billing", "charge"}, [2]string{"mail", "send"}, [2]string{"deploy", "release"}:
		default:
			return fmt.Errorf("unknown operation %s/%s", e.Service, e.Op)
		}
		k := key{e.Service, e.Op, e.BusinessKey}
		switch {
		case e.BusinessKey == "":
			return errors.New("effect without business_key")
		// the SQL oracle holds the key in text and the count in an integer
		case ledger.HasNUL(e.BusinessKey):
			return errors.New("NUL in business_key")
		case e.Expected < 1 || e.Expected > math.MaxInt32:
			return fmt.Errorf("%q: expected must be 1 to %d", e.BusinessKey, math.MaxInt32)
		case seen[k]:
			return fmt.Errorf("%s listed twice", e.BusinessKey)
		}
		seen[k] = true
	}
	return nil
}
