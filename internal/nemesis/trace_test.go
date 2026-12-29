package nemesis

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// the first 16 bytes of sha256("sf-trace:r1"), from shasum on the command line
const traceOfR1 = "03487502a295b180ffef28f2f5c1c3bf"

func TestTraceID_WhenGivenARunID_IsStableAndItsOwn(t *testing.T) {
	assert.Equal(t, traceOfR1, TraceID("r1"))
	assert.NotEqual(t, TraceID("r1"), TraceID("r2"))
}

// the double records the trace id of a traceparent, which no runtime here sends
func TestHop_WhenAWriteHasNoTraceparent_AddsTheRunsTrace(t *testing.T) {
	var got []string
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Traceparent"))
	}))
	defer upstream.Close()
	u, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	hop := NewHop(u)
	defer hop.Close()

	send := func(method, run, parent string) {
		req := httptest.NewRequest(method, "/v1/billing/charge", strings.NewReader("{}"))
		if run != "" {
			req.Header.Set("X-Run-Id", run)
		}
		if parent != "" {
			req.Header.Set("Traceparent", parent)
		}
		hop.Handler().ServeHTTP(httptest.NewRecorder(), req)
	}
	send(http.MethodPost, "r1", "")
	send(http.MethodPost, "r1", "mine")
	send(http.MethodGet, "r1", "")
	send(http.MethodPost, "", "")

	// W3C: version, trace id, parent id, sampled
	assert.Equal(t, []string{"00-" + traceOfR1 + "-" + traceOfR1[:16] + "-01", "mine", "", ""}, got)
}
