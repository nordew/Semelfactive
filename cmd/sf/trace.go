package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/nordew/semelfactive/internal/nemesis"
)

var errTraceUsage = errors.New("usage: sf trace [--jaeger url] [--ui url] [--no-export] <run-dir>")

const exportTimeout = 30 * time.Second

// OTLP over HTTP in its JSON form, which needs no SDK for a handful of spans
type (
	otlpValue struct {
		StringValue string `json:"stringValue"`
	}
	otlpAttribute struct {
		Key   string    `json:"key"`
		Value otlpValue `json:"value"`
	}
	otlpEvent struct {
		TimeUnixNano string `json:"timeUnixNano"`
		Name         string `json:"name"`
	}
	otlpTraceSpan struct {
		TraceID           string          `json:"traceId"`
		SpanID            string          `json:"spanId"`
		ParentSpanID      string          `json:"parentSpanId,omitempty"`
		Name              string          `json:"name"`
		Kind              int             `json:"kind"`
		StartTimeUnixNano string          `json:"startTimeUnixNano"`
		EndTimeUnixNano   string          `json:"endTimeUnixNano"`
		Attributes        []otlpAttribute `json:"attributes,omitempty"`
		Events            []otlpEvent     `json:"events,omitempty"`
	}
	otlpScope struct {
		Spans []otlpTraceSpan `json:"spans"`
	}
	otlpResource struct {
		Resource struct {
			Attributes []otlpAttribute `json:"attributes"`
		} `json:"resource"`
		ScopeSpans []otlpScope `json:"scopeSpans"`
	}
)

// OTLP span kinds
const (
	spanInternal = 1
	spanServer   = 2
)

func nanos(t time.Time) string { return strconv.FormatInt(t.UnixNano(), 10) }

// last is the latest of the times that are set
func last(times ...time.Time) time.Time {
	var out time.Time
	for _, t := range times {
		if t.After(out) {
			out = t
		}
	}
	return out
}

func attributes(pairs ...string) []otlpAttribute {
	var out []otlpAttribute
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, otlpAttribute{pairs[i], otlpValue{pairs[i+1]}})
	}
	return out
}

func resource(service string, spans []otlpTraceSpan) otlpResource {
	r := otlpResource{ScopeSpans: []otlpScope{{Spans: spans}}}
	r.Resource.Attributes = attributes("service.name", service)
	return r
}

// spans builds the trace of a run: the run with its events, under it each
// request the double received, and under a request the effects it committed.
func spans(events []history.Event, dump ledger.Dump) []otlpResource {
	start := events[0]
	traceID := nemesis.TraceID(start.RunID)
	id := func(name string) string {
		sum := sha256.Sum256([]byte(traceID + "/" + name))
		return hex.EncodeToString(sum[:8])
	}
	run := otlpTraceSpan{
		TraceID: traceID, SpanID: id("run"), Kind: spanInternal,
		Name:              strings.Join([]string{"run", start.Column, start.Fault, start.Effect}, " "),
		StartTimeUnixNano: nanos(start.Time), EndTimeUnixNano: nanos(events[len(events)-1].Time),
		Attributes: attributes("run_id", start.RunID, "column", start.Column, "fault", start.Fault, "effect", start.Effect, "arm", start.Arm),
	}
	for _, e := range events {
		name := string(e.Type)
		if e.Report != "" {
			name += " " + e.Report
		}
		if e.Error != "" {
			name += " " + e.Error
		}
		run.Events = append(run.Events, otlpEvent{nanos(e.Time), name})
	}
	var served []otlpTraceSpan
	requests := map[string]string{}
	for _, r := range dump.Requests {
		if r.RunID != start.RunID {
			continue
		}
		span := otlpTraceSpan{
			TraceID: traceID, SpanID: id(r.RequestID), ParentSpanID: run.SpanID, Kind: spanServer,
			Name:              fmt.Sprintf("request %s %s", r.Fault, r.Outcome),
			StartTimeUnixNano: nanos(r.ReceivedAt), EndTimeUnixNano: nanos(last(r.ReceivedAt, r.BarrierAt, r.ReleasedAt)),
			Attributes: attributes("request_id", r.RequestID, "outcome", r.Outcome),
		}
		if !r.BarrierAt.IsZero() {
			span.Events = append(span.Events, otlpEvent{nanos(r.BarrierAt), "barrier_at"})
		}
		if !r.ReleasedAt.IsZero() {
			span.Events = append(span.Events, otlpEvent{nanos(r.ReleasedAt), "released_at"})
		}
		requests[r.RequestID] = span.SpanID
		served = append(served, span)
	}
	for _, e := range dump.Effects {
		parent, ok := requests[e.RequestID]
		if !ok {
			continue
		}
		seq := strconv.FormatInt(e.Seq, 10)
		served = append(served, otlpTraceSpan{
			TraceID: traceID, SpanID: id("effect " + seq), ParentSpanID: parent, Kind: spanInternal,
			Name:              fmt.Sprintf("effect %s.%s %s", e.Service, e.Op, e.BusinessKey),
			StartTimeUnixNano: nanos(e.CommittedAt), EndTimeUnixNano: nanos(e.CommittedAt),
			Attributes: attributes("seq", seq, "request_id", e.RequestID, "trace_id", e.TraceID),
		})
	}
	// these are not spans the services sent, and a request names the double's
	// plan, which is not the fault row for F8 to F10
	marks := attributes("sf.source", "reconstructed from the run's files after the run", "sf.fault_row", start.Fault)
	run.Attributes = append(run.Attributes, marks...)
	for i := range served {
		served[i].Attributes = append(served[i].Attributes, marks...)
	}
	return []otlpResource{resource("sf-harness", []otlpTraceSpan{run}), resource("sfdouble", served)}
}

func export(ctx context.Context, jaeger string, resources []otlpResource) error {
	body, err := json.Marshal(map[string]any{"resourceSpans": resources})
	if err != nil {
		return fmt.Errorf("export: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, exportTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(jaeger, "/")+"/v1/traces", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("export: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		return fmt.Errorf("export: %w", err)
	}
	defer func() { _ = res.Body.Close() }() // only the status is used
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("export: jaeger answered %s", res.Status)
	}
	return nil
}

// traceCommand names the trace of a run directory and, unless told not to, sends
// its spans to Jaeger first. The dev Jaeger keeps traces in memory, so a run is
// exported when it is to be looked at.
func traceCommand(args []string, out io.Writer) error {
	var jaeger, ui string
	var noExport bool
	flags := flag.NewFlagSet("sf trace", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&jaeger, "jaeger", "http://127.0.0.1:4318", "Jaeger's OTLP/HTTP address")
	flags.StringVar(&ui, "ui", "http://127.0.0.1:16686", "Jaeger's UI")
	flags.BoolVar(&noExport, "no-export", false, "only print the trace id and URL")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("%w: %w", errTraceUsage, err)
	}
	if flags.NArg() != 1 || flags.Arg(0) == "" {
		return errTraceUsage
	}
	runDir := flags.Arg(0)
	events, err := history.ReadFile(filepath.Join(runDir, history.File))
	if err != nil {
		return err
	}
	dump, err := ledger.ReadDump(runDir)
	if err != nil {
		return fmt.Errorf("%s: %w", runDir, err)
	}
	if !noExport {
		if err := export(context.Background(), jaeger, spans(events, dump)); err != nil {
			return err
		}
	}
	id := nemesis.TraceID(events[0].RunID)
	_, err = fmt.Fprintf(out, "trace %s\n%s/trace/%s\n", id, strings.TrimSuffix(ui, "/"), id)
	return err
}
