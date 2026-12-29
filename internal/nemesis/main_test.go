package nemesis

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

const root = "../.."

// shared is one real stack for the tests that need docker, made on first use
var shared struct {
	once   sync.Once
	stack  *Stack
	images Images
	err    error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if shared.stack != nil {
		if err := shared.stack.Down(context.Background()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}
	if code == 0 {
		if err := goleak.Find(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}
	os.Exit(code)
}

// testStack needs a docker daemon. Without one the tests fail, they do not skip.
func testStack(t *testing.T) *Stack {
	t.Helper()
	shared.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
		defer cancel()
		d := NewDocker()
		if shared.images, shared.err = d.BuildImages(ctx, root); shared.err != nil {
			return
		}
		shared.stack, shared.err = Up(ctx, d, newProjectName(), shared.images)
	})
	require.NoError(t, shared.err, "needs docker")
	return shared.stack
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	return ctx
}
