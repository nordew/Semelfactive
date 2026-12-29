package nemesis

import (
	"crypto/sha256"
	"encoding/hex"
)

// TraceID is the W3C trace id of a run's writes, derived from the run id so
// that a run directory names its trace long after the run.
func TraceID(runID string) string {
	sum := sha256.Sum256([]byte("sf-trace:" + runID))
	return hex.EncodeToString(sum[:16])
}

// traceparent makes every write of a run part of one trace
func traceparent(runID string) string {
	id := TraceID(runID)
	return "00-" + id + "-" + id[:16] + "-01"
}
