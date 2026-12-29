package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/nordew/semelfactive/internal/nemesis"
)

type otlpSpan struct {
	TraceID           string `json:"traceId"`
	SpanID            string `json:"spanId"`
	ParentSpanID      string `json:"parentSpanId"`
	Name              string `json:"name"`
	StartTimeUnixNano string `json:"startTimeUnixNano"`
	EndTimeUnixNano   string `json:"endTimeUnixNano"`
	Attributes        []struct {
		Key   string `json:"key"`
		Value struct {
			StringValue string `json:"stringValue"`
		} `json:"value"`
	} `json:"attributes"`
}

type otlpBody struct {
	ResourceSpans []struct {
		ScopeSpans []struct {
			Spans []otlpSpan `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"resourceSpans"`
}

func traceRun(t *testing.T) string {
	t.Helper()
	dir := writeRun(t, t.TempDir(), "r1", true)
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	const id = "00000000-0000-4000-8000-000000000001"
	require.NoError(t, ledger.WriteDump(dir, ledger.Dump{
		Requests: []ledger.RequestRow{{RequestID: id, RunID: "r1", ReceivedAt: at, Fault: ledger.KillPost, BarrierAt: at.Add(time.Second), ReleasedAt: at.Add(2 * time.Second), Outcome: ledger.OutcomeCommitted}},
		Effects:  []ledger.EffectRow{{Seq: 1, Service: "billing", Op: "charge", BusinessKey: "order-1001", PayloadHash: []byte{1}, RequestID: id, CommittedAt: at.Add(time.Second)}},
	}))
	return dir
}

func TestTrace_WhenExported_PostsOneTraceAndPrintsItsURL(t *testing.T) {
	var path, contentType string
	var got otlpBody
	jaeger := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, contentType = r.URL.Path, r.Header.Get("Content-Type")
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.NoError(t, json.Unmarshal(body, &got))
		_, _ = w.Write([]byte("{}"))
	}))
	defer jaeger.Close()

	dir := traceRun(t)
	events, err := history.ReadFile(filepath.Join(dir, history.File))
	require.NoError(t, err)

	out, err := sf(nil, "trace", "--jaeger", jaeger.URL, "--ui", "http://ui:1", dir)

	require.NoError(t, err)
	id := nemesis.TraceID("r1")
	assert.Equal(t, "trace "+id+"\nhttp://ui:1/trace/"+id+"\n", out)
	assert.Equal(t, "/v1/traces", path)
	assert.Equal(t, "application/json", contentType)
	spans := map[string]otlpSpan{}
	for _, r := range got.ResourceSpans {
		for _, s := range r.ScopeSpans {
			for _, span := range s.Spans {
				assert.Equal(t, id, span.TraceID)
				assert.Len(t, span.SpanID, 16)
				spans[span.Name] = span
			}
		}
	}
	require.Len(t, spans, 3)
	run := spans["run canary-perfect kill_post charge"]
	request := spans["request kill_post committed"]
	effect := spans["effect billing.charge order-1001"]
	assert.Empty(t, run.ParentSpanID)
	assert.Equal(t, run.SpanID, request.ParentSpanID)
	assert.Equal(t, request.SpanID, effect.ParentSpanID)
	// a reader of Jaeger must not take these for spans the services sent, and the
	// request spans name the double's plan, not the fault row
	require.NotEmpty(t, events[0].Fault)
	for name, span := range spans {
		attributes := map[string]string{}
		for _, a := range span.Attributes {
			attributes[a.Key] = a.Value.StringValue
		}
		assert.Equal(t, "reconstructed from the run's files after the run", attributes["sf.source"], name)
		assert.Equal(t, events[0].Fault, attributes["sf.fault_row"], name)
	}
	// 2026-12-28T10:00:00Z is 1798452000 s after the epoch
	assert.Equal(t, "1798452000000000000", request.StartTimeUnixNano)
	assert.Equal(t, "1798452002000000000", request.EndTimeUnixNano)
	assert.Equal(t, "1798452001000000000", effect.StartTimeUnixNano)
}

func TestTrace_WhenNotExported_OnlyNamesTheTrace(t *testing.T) {
	out, err := sf(nil, "trace", "--no-export", "--jaeger", "http://127.0.0.1:1", traceRun(t))

	require.NoError(t, err)
	assert.Contains(t, out, "trace "+nemesis.TraceID("r1")+"\n")
}

func TestTrace_WhenJaegerRefusesOrTheRunIsUnreadable_Fails(t *testing.T) {
	jaeger := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no", http.StatusBadRequest)
	}))
	defer jaeger.Close()

	out, err := sf(nil, "trace", "--jaeger", jaeger.URL, traceRun(t))

	require.ErrorContains(t, err, "400")
	assert.Empty(t, out)

	dir := traceRun(t)
	require.NoError(t, os.Remove(filepath.Join(dir, history.File)))
	_, err = sf(nil, "trace", "--no-export", dir)
	require.Error(t, err)
}
