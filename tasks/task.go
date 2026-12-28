// Package tasks holds the task definitions, which say how many effects a
// correct run leaves behind.
package tasks

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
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
	body, err := os.ReadFile(filepath.Join(dir, name+".json"))
	if err != nil {
		return Task{}, fmt.Errorf("load task: %w", err)
	}
	var t Task
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil {
		return Task{}, fmt.Errorf("%w: %s: %w", ErrTask, name, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Task{}, fmt.Errorf("%w: %s: more than one value", ErrTask, name)
	}
	if err := t.validate(name); err != nil {
		return Task{}, fmt.Errorf("%w: %s: %w", ErrTask, name, err)
	}
	return t, nil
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
		case e.Expected < 1:
			return fmt.Errorf("%s: expected must be 1 or more", e.BusinessKey)
		case seen[k]:
			return fmt.Errorf("%s listed twice", e.BusinessKey)
		}
		seen[k] = true
	}
	return nil
}
