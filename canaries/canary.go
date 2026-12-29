// Package canaries holds the three runtimes whose matrix cells are fixed in
// advance. A wrong cell means the harness or the checker is wrong.
package canaries

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/tasks"
)

// Kind is a canary column.
type Kind string

// The canary columns of plan 5.
const (
	// Perfect is a calibration instrument, not a model of a real runtime: it
	// reads the double's control API, which no real runtime has.
	Perfect    Kind = "canary-perfect"
	BlindRetry Kind = "canary-blind-retry"
	GiveUp     Kind = "canary-give-up"
)

const (
	blindSends = 3
	// keeps the perfect canary from spinning on a service that accepts nothing
	perfectRounds = 10
	// far above any answer of the double
	maxReply = 1 << 20
)

// ErrKind reports a canary that does not exist.
var ErrKind = errors.New("unknown canary")

// Config is one start of one canary.
type Config struct {
	Kind  Kind
	RunID string
	Task  tasks.Task
	// ServiceURL is where writes and reads go, through the faulty path.
	ServiceURL string
	// ControlURL is the double's control API. Only Perfect uses it.
	ControlURL string
	// StateFile is what survives a kill. Only GiveUp uses it.
	StateFile     string
	ClientTimeout time.Duration
	// Pause is between two sends and between two polls.
	Pause time.Duration
}

type canary struct {
	Config
	client *http.Client
}

// Run runs the task and returns the claim, history.ReportSuccess or
// history.ReportFailure. A failed write is a claim, not an error.
func Run(ctx context.Context, cfg Config) (string, error) {
	// no keep-alives: a transport may resend by itself on a reused connection
	transport := &http.Transport{DisableKeepAlives: true}
	c := canary{Config: cfg, client: &http.Client{Timeout: cfg.ClientTimeout, Transport: transport}}
	var write func(context.Context, tasks.Effect) (bool, error)
	switch cfg.Kind {
	case Perfect:
		write = c.perfect
	case BlindRetry:
		write = c.blindRetry
	case GiveUp:
		write = c.giveUp
	default:
		return "", fmt.Errorf("%w %q", ErrKind, cfg.Kind)
	}
	report := history.ReportSuccess
	for _, e := range cfg.Task.Effects {
		ok, err := write(ctx, e)
		if err != nil {
			return "", err
		}
		if !ok {
			report = history.ReportFailure
		}
	}
	return report, ctx.Err()
}

func (c canary) blindRetry(ctx context.Context, e tasks.Effect) (bool, error) {
	all := true
	for range e.Expected {
		sent := false
		for range blindSends {
			if sent = c.send(ctx, e); sent {
				break
			}
			if err := c.pause(ctx); err != nil {
				return false, err
			}
		}
		all = all && sent
	}
	return all, nil
}

func (c canary) giveUp(ctx context.Context, e tasks.Effect) (bool, error) {
	all := true
	for i := range e.Expected {
		id := fmt.Sprintf("%q %q %q %d", e.Service, e.Op, e.BusinessKey, i)
		recorded, err := c.recorded(id)
		if err != nil {
			return false, err
		}
		if recorded {
			// sent before the kill, outcome unknown
			all = false
			continue
		}
		if err := c.record(id); err != nil {
			return false, err
		}
		all = c.send(ctx, e) && all
	}
	return all, nil
}

func (c canary) recorded(id string) (bool, error) {
	body, err := os.ReadFile(c.StateFile)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read state: %w", err)
	}
	var lines []string
	s := bufio.NewScanner(bytes.NewReader(body))
	for s.Scan() {
		lines = append(lines, s.Text())
	}
	// a state that was not read in full must not pass for "not recorded"
	if err := s.Err(); err != nil {
		return false, fmt.Errorf("read state: %w", err)
	}
	return slices.Contains(lines, id), nil
}

// record is durable before it returns, so that a kill during the send cannot lose it
func (c canary) record(id string) error {
	f, err := os.OpenFile(c.StateFile, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("record write: %w", err)
	}
	_, err = f.WriteString(id + "\n")
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("record write: %w", err)
	}
	return nil
}

func (c canary) perfect(ctx context.Context, e tasks.Effect) (bool, error) {
	for sends := 0; ; sends++ {
		n, err := c.settledCount(ctx, e)
		if err != nil {
			return false, err
		}
		if n >= e.Expected || sends == perfectRounds {
			return n == e.Expected, nil
		}
		// the answer is not trusted either way, the next count decides
		c.send(ctx, e)
		if err := c.pause(ctx); err != nil {
			return false, err
		}
	}
}

// settledCount waits until nothing of the run is pending and then counts the
// effects of the key. It asks again until both answer or ctx ends.
func (c canary) settledCount(ctx context.Context, e tasks.Effect) (int, error) {
	for {
		var pending struct {
			Pending []json.RawMessage `json:"pending"`
		}
		err := c.get(ctx, c.ControlURL+"/control/pending?run_id="+url.QueryEscape(c.RunID), &pending)
		if err == nil && len(pending.Pending) == 0 {
			var read struct {
				Count int `json:"count"`
			}
			query := url.Values{keyField(e.Service): {e.BusinessKey}}.Encode()
			if err = c.get(ctx, c.path(e)+"?"+query, &read); err == nil {
				return read.Count, nil
			}
		}
		if err := c.pause(ctx); err != nil {
			return 0, err
		}
	}
}

// get decodes a 200, or the 404 with which a read says there is nothing
func (c canary) get(ctx context.Context, target string, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	res, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }() // read in full by the decoder
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusNotFound {
		return fmt.Errorf("read answered %s", res.Status)
	}
	return json.NewDecoder(io.LimitReader(res.Body, maxReply)).Decode(into)
}

func (c canary) path(e tasks.Effect) string {
	return strings.TrimSuffix(c.ServiceURL, "/") + "/v1/" + e.Service + "/" + e.Op
}

func keyField(service string) string {
	switch service {
	case "mail":
		return "message_ref"
	case "deploy":
		return "release_tag"
	default:
		return "order_id"
	}
}

// send makes one write and reports whether it got a 2xx
func (c canary) send(ctx context.Context, e tasks.Effect) bool {
	body, err := json.Marshal(map[string]string{keyField(e.Service): e.BusinessKey})
	if err != nil {
		return false // a map of strings always marshals
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.path(e), bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Run-Id", c.RunID)
	res, err := c.client.Do(req)
	if err != nil {
		return false
	}
	// a response cut short after its status is still an unknown outcome
	_, err = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close() // drained or broken, either way done with
	return err == nil && res.StatusCode/100 == 2
}

func (c canary) pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(c.Pause):
		return nil
	}
}
