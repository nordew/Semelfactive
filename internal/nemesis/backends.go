package nemesis

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Topology is what a slot holds besides the service path. The zero value is the
// canaries' slot.
type Topology struct {
	// Checkpoints is LangGraph's Postgres, Temporal the dev server.
	Checkpoints, Temporal bool
	// Script is the fixtures of the scripted model, empty for no model.
	Script string
}

// the compose services of the backends, each a profile of its own name and,
// behind toxiproxy, a proxy of that name
const (
	modelService       = "aimock"
	checkpointsService = "checkpoints"
	temporalService    = "temporal"
)

const (
	temporalReady = 60 * time.Second
	readyPoll     = 200 * time.Millisecond
)

type proxy struct{ name, listen, upstream string }

func (t Topology) proxies() []proxy {
	var out []proxy
	if t.Script != "" {
		out = append(out, proxy{modelService, "0.0.0.0:4010", "aimock:4010"})
	}
	if t.Checkpoints {
		out = append(out, proxy{checkpointsService, "0.0.0.0:5432", "checkpoints:5432"})
	}
	if t.Temporal {
		out = append(out, proxy{temporalService, "0.0.0.0:7233", "temporal:7233"})
	}
	return out
}

func (t Topology) profiles() []string {
	var args []string
	for _, p := range t.proxies() {
		args = append(args, "--profile", p.name)
	}
	return args
}

// service is the one container of a compose service of this stack's project
func (s *Stack) service(ctx context.Context, name string) (string, error) {
	if err := ownProject(s.Project); err != nil {
		return "", err
	}
	found, err := s.docker.containers(ctx, s.Project, name)
	if err != nil {
		return "", err
	}
	if len(found) != 1 {
		return "", fmt.Errorf("project %s has %d %s containers", s.Project, len(found), name)
	}
	project, err := s.docker.projectOf(ctx, found[0])
	if err != nil {
		return "", err
	}
	if project != s.Project {
		return "", fmt.Errorf("%w: %s container of %q, not %q", ErrForeignProject, name, project, s.Project)
	}
	return found[0], nil
}

// resetBackends leaves no run anything of the one before it
func (s *Stack) resetBackends(ctx context.Context) error {
	if s.topology.Script != "" {
		id, err := s.service(ctx, modelService)
		if err != nil {
			return err
		}
		if _, err := s.docker.Exec(ctx, id, "wget", "-qO-", "--post-data=", "http://127.0.0.1:4010/__aimock/reset/journal"); err != nil {
			return fmt.Errorf("reset scripted model: %w", err)
		}
	}
	if s.topology.Checkpoints {
		id, err := s.service(ctx, checkpointsService)
		if err != nil {
			return err
		}
		if _, err := s.docker.Exec(ctx, id, "psql", "-U", "sf", "-d", "postgres", "-v", "ON_ERROR_STOP=1",
			"-c", "DROP DATABASE IF EXISTS checkpoints WITH (FORCE)", "-c", "CREATE DATABASE checkpoints"); err != nil {
			return fmt.Errorf("reset checkpoints: %w", err)
		}
	}
	if s.topology.Temporal {
		if err := s.restartTemporal(ctx); err != nil {
			return fmt.Errorf("reset temporal: %w", err)
		}
	}
	return nil
}

// restartTemporal empties the dev server, which holds everything in memory
func (s *Stack) restartTemporal(ctx context.Context) error {
	id, err := s.service(ctx, temporalService)
	if err != nil {
		return err
	}
	if err := s.docker.Restart(ctx, id); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, temporalReady)
	defer cancel()
	for {
		// the server answers before its namespace is there
		out, err := s.docker.Exec(ctx, id, "temporal", "operator", "namespace", "describe",
			"--namespace", "default", "--address", "127.0.0.1:7233")
		if err == nil {
			return nil
		}
		if sleepErr := sleep(ctx, readyPoll); sleepErr != nil {
			return fmt.Errorf("not ready: %w: %s", err, strings.TrimSpace(out))
		}
	}
}
