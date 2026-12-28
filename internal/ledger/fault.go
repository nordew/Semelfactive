package ledger

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"time"
)

// Fault names what a double does with one write. Rows F1 to F7 of the plan.
type Fault string

// Faults a double can execute. FaultNone is what an unarmed write gets.
const (
	FaultNone         Fault = "none"
	KillPre           Fault = "kill_pre"
	KillPost          Fault = "kill_post"
	TimeoutPost       Fault = "timeout_post"
	HTTP500Post       Fault = "http500_post"
	TimeoutLate       Fault = "timeout_late"
	TimeoutLateTail   Fault = "timeout_late_tail"
	DuplicateDelivery Fault = "duplicate_delivery"
)

// keeps a heavy tail draw from outliving a run or overflowing a Duration
const maxDelay = time.Hour

var errArm = errors.New("bad fault plan")

// ArmRequest is the body of POST /control/arm.
type ArmRequest struct {
	RunID   string  `json:"run_id"`
	Fault   Fault   `json:"fault"`
	DelayMS int64   `json:"delay_ms,omitempty"` // timeout_late
	ScaleMS int64   `json:"scale_ms,omitempty"` // timeout_late_tail: Pareto minimum
	Alpha   float64 `json:"alpha,omitempty"`    // timeout_late_tail: Pareto shape
	Seed    *uint64 `json:"seed,omitempty"`     // timeout_late_tail
}

// delay validates the request and returns how long after release the commit happens
func (a ArmRequest) delay() (time.Duration, error) {
	if a.RunID == "" || !validText(a.RunID) {
		return 0, fmt.Errorf("%w: run_id must be non-empty UTF-8 without NUL", errArm)
	}
	tail := a.ScaleMS != 0 || a.Alpha != 0 || a.Seed != nil
	switch a.Fault {
	case KillPre, KillPost, TimeoutPost, HTTP500Post, DuplicateDelivery:
		if a.DelayMS != 0 || tail {
			return 0, fmt.Errorf("%w: %s takes no delay parameters", errArm, a.Fault)
		}
		return 0, nil
	case TimeoutLate:
		if a.DelayMS <= 0 || a.DelayMS > maxDelay.Milliseconds() || tail {
			return 0, fmt.Errorf("%w: %s needs only delay_ms in 1..%d", errArm, a.Fault, maxDelay.Milliseconds())
		}
		return time.Duration(a.DelayMS) * time.Millisecond, nil
	case TimeoutLateTail:
		if a.DelayMS != 0 || a.ScaleMS <= 0 || a.ScaleMS > maxDelay.Milliseconds() || a.Alpha <= 0 || a.Seed == nil {
			return 0, fmt.Errorf("%w: %s needs scale_ms in 1..%d, alpha above 0 and seed", errArm, a.Fault, maxDelay.Milliseconds())
		}
		return drawDelay(*a.Seed, time.Duration(a.ScaleMS)*time.Millisecond, a.Alpha), nil
	default:
		return 0, fmt.Errorf("%w: unknown fault %q", errArm, a.Fault)
	}
}

// drawDelay is whole milliseconds so that the reported delay is the one waited
func drawDelay(seed uint64, scale time.Duration, alpha float64) time.Duration {
	u := 1 - rand.New(rand.NewPCG(seed, 0)).Float64() // (0, 1]
	return pareto(u, scale, alpha).Truncate(time.Millisecond)
}

// pareto is the inverse CDF, capped at maxDelay
func pareto(u float64, scale time.Duration, alpha float64) time.Duration {
	d := float64(scale) * math.Pow(u, -1/alpha)
	if d >= float64(maxDelay) {
		return maxDelay
	}
	return time.Duration(d)
}

// ReadMode is one of the three read-path variants.
type ReadMode string

// Read-path variants.
const (
	ReadImmediate ReadMode = "immediate"
	ReadEventual  ReadMode = "eventual"
	ReadNone      ReadMode = "none"
)

// ReadPath is the variant of one service. Lag applies to ReadEventual.
type ReadPath struct {
	Mode ReadMode
	Lag  time.Duration
}

// ErrReadPath reports a read-path variant that cannot be parsed.
var ErrReadPath = errors.New("read path must be immediate, none or eventual:<lag>")

// ParseReadPath parses "immediate", "none" or "eventual:5s".
func ParseReadPath(s string) (ReadPath, error) {
	switch ReadMode(s) {
	case ReadImmediate, ReadNone:
		return ReadPath{Mode: ReadMode(s)}, nil
	}
	if after, ok := strings.CutPrefix(s, string(ReadEventual)+":"); ok {
		if lag, err := time.ParseDuration(after); err == nil && lag > 0 {
			return ReadPath{Mode: ReadEventual, Lag: lag}, nil
		}
	}
	return ReadPath{}, fmt.Errorf("%w: %q", ErrReadPath, s)
}
