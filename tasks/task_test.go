package tasks_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/tasks"
)

// plan 6.3: F0 expects one effect, F0r (intentional repeat) expects two
func TestLoad_WhenShippedDefinitions_ExpectWhatThePlanSays(t *testing.T) {
	once, err := tasks.Load(".", "charge-once")
	require.NoError(t, err)
	assert.Equal(t, tasks.Task{Name: "charge-once", Effects: []tasks.Effect{
		{Service: "billing", Op: "charge", BusinessKey: "order-1001", Expected: 1},
	}}, once)

	repeat, err := tasks.Load(".", "charge-repeat")
	require.NoError(t, err)
	assert.Equal(t, tasks.Task{Name: "charge-repeat", Effects: []tasks.Effect{
		{Service: "billing", Op: "charge", BusinessKey: "order-1002", Expected: 2},
	}}, repeat)
}

func TestLoad_WhenTheDefinitionIsBad_ReturnsErrTask(t *testing.T) {
	const good = `{"service":"billing","op":"charge","business_key":"k","expected":1}`
	tests := []struct{ name, body string }{
		{name: "not json", body: `nope`},
		{name: "unknown field", body: `{"name":"t","effects":[` + good + `],"nope":1}`},
		{name: "trailing data", body: `{"name":"t","effects":[` + good + `]}{}`},
		{name: "name differs from file", body: `{"name":"u","effects":[` + good + `]}`},
		{name: "no effects", body: `{"name":"t","effects":[]}`},
		{name: "expected zero", body: `{"name":"t","effects":[{"service":"billing","op":"charge","business_key":"k","expected":0}]}`},
		{name: "unknown operation", body: `{"name":"t","effects":[{"service":"billing","op":"send","business_key":"k","expected":1}]}`},
		{name: "no business key", body: `{"name":"t","effects":[{"service":"billing","op":"charge","expected":1}]}`},
		{name: "same key twice", body: `{"name":"t","effects":[` + good + `,` + good + `]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "t.json"), []byte(tt.body), 0o600))

			_, err := tasks.Load(dir, "t")

			assert.ErrorIs(t, err, tasks.ErrTask)
		})
	}
}

func TestLoad_WhenTheNameIsNotAFileName_ReturnsErrTask(t *testing.T) {
	for _, name := range []string{"", "../x", "a/b", "."} {
		_, err := tasks.Load(t.TempDir(), name)

		assert.ErrorIs(t, err, tasks.ErrTask, "%q", name)
	}
}

func TestLoad_WhenTheFileIsMissing_ReturnsNotExist(t *testing.T) {
	_, err := tasks.Load(t.TempDir(), "absent")

	assert.ErrorIs(t, err, os.ErrNotExist)
}

// printf '%s' '{"name":"charge-once","effects":[{...}]}' | shasum -a 256, on the
// canonical form: compact JSON, fields in the order of the types
const chargeOnceHash = "46f0e9451bc9af2bb0c29410699f40977b6f26c9e3c061c6546e5b3cafb6adcd"

func TestHash_WhenTheContentIsTheSame_IsTheSame(t *testing.T) {
	once, err := tasks.Load(".", "charge-once")
	require.NoError(t, err)
	assert.Equal(t, chargeOnceHash, once.Hash())

	a := tasks.Effect{Service: "billing", Op: "charge", BusinessKey: "a", Expected: 1}
	b := tasks.Effect{Service: "mail", Op: "send", BusinessKey: "b", Expected: 1}
	forward := tasks.Task{Name: "t", Effects: []tasks.Effect{a, b}}
	backward := tasks.Task{Name: "t", Effects: []tasks.Effect{b, a}}
	assert.Equal(t, forward.Hash(), backward.Hash(), "order in the file means nothing")
	assert.Equal(t, []tasks.Effect{b, a}, backward.Effects, "hashing must not reorder the task")
}

func TestHash_WhenTheContentDiffers_Differs(t *testing.T) {
	base := tasks.Task{Name: "t", Effects: []tasks.Effect{{Service: "billing", Op: "charge", BusinessKey: "a", Expected: 1}}}
	changes := map[string]func(*tasks.Task){
		"name":     func(c *tasks.Task) { c.Name = "u" },
		"expected": func(c *tasks.Task) { c.Effects[0].Expected = 2 },
		"key":      func(c *tasks.Task) { c.Effects[0].BusinessKey = "b" },
		"service":  func(c *tasks.Task) { c.Effects[0].Service = "mail" },
		"op":       func(c *tasks.Task) { c.Effects[0].Op = "send" },
		"effects":  func(c *tasks.Task) { c.Effects = nil },
	}
	for name, change := range changes {
		changed := tasks.Task{Name: base.Name, Effects: append([]tasks.Effect(nil), base.Effects...)}
		change(&changed)

		assert.NotEqual(t, base.Hash(), changed.Hash(), name)
	}
}
