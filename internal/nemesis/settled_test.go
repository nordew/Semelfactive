package nemesis

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Decision 3 and ruling S1: nothing may be held anywhere before quiescence. The
// real hop holds whatever the double does, so each half is checked alone here.
func TestSettled_WhenSomethingIsStillHeld_WaitsForIt(t *testing.T) {
	const idle, nothing = `{"outstanding":0}`, `{"pending":[],"errors":[]}`
	tests := []struct {
		name, hop, double string // the first three answers
	}{
		{name: "pending in the double", hop: idle, double: `{"pending":[{"request_id":"r"}],"errors":[]}`},
		{name: "in flight in the hop", hop: `{"outstanding":1}`, double: nothing},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var polls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hop, double := tt.hop, tt.double
				if r.URL.Path == "/hop/status" {
					if polls.Add(1) > 3 {
						hop = idle
					}
					_, _ = io.WriteString(w, hop)
					return
				}
				if polls.Load() > 3 {
					double = nothing
				}
				_, _ = io.WriteString(w, double)
			}))
			defer srv.Close()
			s := &Stack{control: newControlClient(), double: srv.URL, hop: hopClient{client: newControlClient(), base: srv.URL}}

			require.NoError(t, s.settled(context.Background(), "r1"))

			assert.EqualValues(t, 4, polls.Load())
		})
	}
}

// a retry can arrive while the bound passes, after the first look found nothing
func TestQuiesce_WhenARequestArrivesDuringTheBound_WaitsForItToo(t *testing.T) {
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hop/status" {
			// idle, then held for two looks, then idle
			if n := polls.Add(1); n == 2 || n == 3 {
				_, _ = io.WriteString(w, `{"outstanding":1}`)
				return
			}
			_, _ = io.WriteString(w, `{"outstanding":0}`)
			return
		}
		_, _ = io.WriteString(w, `{"pending":[],"errors":[]}`)
	}))
	defer srv.Close()
	s := &Stack{
		store: testStack(t).store, control: newControlClient(),
		double: srv.URL, hop: hopClient{client: newControlClient(), base: srv.URL},
	}

	_, err := s.quiesce(testContext(t), "r1", 0)

	require.NoError(t, err)
	assert.EqualValues(t, 4, polls.Load())
}
