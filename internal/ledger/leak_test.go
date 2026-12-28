package ledger

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	// only housekeeping: with the database down the tests themselves say so
	if err := sweep(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "sweep test schemas:", err)
	}
	cancel()
	goleak.VerifyTestMain(m)
}
