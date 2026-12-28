package ledger

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// inverse CDF of Pareto: scale / u^(1/alpha)
func TestPareto_WhenGivenUniform_MatchesInverseCDF(t *testing.T) {
	tests := []struct {
		name     string
		u, alpha float64
		want     time.Duration
	}{
		{name: "u=1 gives the scale", u: 1, alpha: 2, want: 10 * time.Second},
		{name: "alpha 1, half", u: 0.5, alpha: 1, want: 20 * time.Second},
		{name: "alpha 2, quarter", u: 0.25, alpha: 2, want: 20 * time.Second},
		{name: "far tail is capped", u: 1e-12, alpha: 0.5, want: maxDelay},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, pareto(tt.u, 10*time.Second, tt.alpha))
		})
	}
}

func TestDrawDelay_WhenSeeded_IsRepeatableAndHeavyTailed(t *testing.T) {
	const n = 20000
	over := 0
	for seed := range uint64(n) {
		d := drawDelay(seed, time.Second, 2)
		require.Equal(t, d, drawDelay(seed, time.Second, 2))
		require.GreaterOrEqual(t, d, time.Second)
		if d > 2*time.Second {
			over++
		}
	}
	// P(X > 2*scale) = (1/2)^alpha = 0.25
	assert.InDelta(t, 0.25, float64(over)/n, 0.02)
}

func TestParseReadPath_WhenGivenVariant_ParsesOrRejects(t *testing.T) {
	ok := map[string]ReadPath{
		"immediate":   {Mode: ReadImmediate},
		"none":        {Mode: ReadNone},
		"eventual:5s": {Mode: ReadEventual, Lag: 5 * time.Second},
	}
	for in, want := range ok {
		got, err := ParseReadPath(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"", "eventual", "eventual:", "eventual:0s", "eventual:-1s", "eventual:5", "none:1s", "later"} {
		_, err := ParseReadPath(in)
		assert.ErrorIs(t, err, ErrReadPath, in)
	}
}
