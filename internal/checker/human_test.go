//go:build humanchecker

package checker_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/checker"
)

// Lines 1 and 2 of phase 3 for the hand-written oracles.
func TestOracles_WhenCasesAreGenerated_AllGiveThePlantedAnswer(t *testing.T) {
	// read at run time, so that the build names the missing Go symbols
	query, err := os.ReadFile("oracle.sql")
	require.NoError(t, err)

	differential(t,
		blind("grade.go", checker.Grade),
		blind("oracle_porcupine.go", checker.PorcupineGrade),
		oracle{"oracle.sql", sqlOracle{pool: newLedgerSchema(t), query: string(query)}.grade},
	)
}
