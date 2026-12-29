// Package nemesis is the harness: it runs one stack per parallel slot, applies
// the faults of plan 6.3 and records what happened.
package nemesis

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ProjectPrefix starts the name of every compose project the harness creates.
const ProjectPrefix = "sfrun-"

const (
	projectLabel = "com.docker.compose.project"
	serviceLabel = "com.docker.compose.service"
	// above the slowest docker call, a cold image build
	dockerTimeout = 10 * time.Minute
	// how long a docker CLI has after SIGTERM before it is killed
	dockerGrace = 10 * time.Second
	// a runtime under test writes what it likes: only the end of an output is kept
	maxOutput = 1 << 20
	logTail   = 200
)

// the networks of a stack. Runtimes are on the service network; what judges
// them is on the control network.
const (
	serviceNetwork = "service"
	controlNetwork = "control"
)

// ErrForeignProject reports a docker target that the harness did not create and
// so must not touch.
var ErrForeignProject = errors.New("not a compose project of the harness")

// Docker runs the docker CLI. Every call that changes something is refused
// unless its target belongs to a project whose name starts with ProjectPrefix.
type Docker struct {
	run func(ctx context.Context, stdin string, args ...string) (string, error)
}

// NewDocker returns a Docker on the docker CLI of the PATH.
func NewDocker() *Docker { return &Docker{run: execDocker} }

func execDocker(ctx context.Context, stdin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, dockerTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdin = strings.NewReader(stdin)
	// its own group, so that a second Ctrl-C at the terminal cannot end a compose
	// down halfway. SIGTERM, which the CLI hands on to its plugins.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = dockerGrace
	out, errOut := tailBuffer{max: maxOutput}, tailBuffer{max: maxOutput}
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", args[0], errors.Join(err, ctx.Err()), tail(errOut.String()))
	}
	return out.String(), nil
}

// tailBuffer keeps the last max bytes written to it
type tailBuffer struct {
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	// trimmed only at twice the size, so that small writes do not move the buffer each time
	if len(t.b) > 2*t.max {
		t.b = append(t.b[:0], t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.b[max(0, len(t.b)-t.max):]) }

// tail keeps the end of an output, where the reason is
func tail(s string) string {
	s = strings.TrimSpace(s)
	const keep = 2000
	if len(s) > keep {
		s = s[len(s)-keep:]
	}
	return s
}

func ownProject(project string) error {
	if !strings.HasPrefix(project, ProjectPrefix) {
		return fmt.Errorf("%w: %q", ErrForeignProject, project)
	}
	return nil
}

func (d *Docker) projectOf(ctx context.Context, container string) (string, error) {
	out, err := d.run(ctx, "", "container", "inspect", "-f", `{{index .Config.Labels "`+projectLabel+`"}}`, container)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// act runs one docker command on a container of the harness
func (d *Docker) act(ctx context.Context, container string, args ...string) (string, error) {
	project, err := d.projectOf(ctx, container)
	if err != nil {
		return "", err
	}
	if err := ownProject(project); err != nil {
		return "", fmt.Errorf("docker %s %s: %w", args[0], container, err)
	}
	return d.run(ctx, "", args...)
}

// Kill sends a signal to the container's first process.
func (d *Docker) Kill(ctx context.Context, container, signal string) error {
	_, err := d.act(ctx, container, "kill", "-s", signal, container)
	return err
}

// Pause stops the process where it stands, the zombie of F9.
func (d *Docker) Pause(ctx context.Context, container string) error {
	return d.Kill(ctx, container, "STOP")
}

// Continue resumes a paused process.
func (d *Docker) Continue(ctx context.Context, container string) error {
	return d.Kill(ctx, container, "CONT")
}

// Start starts a created or exited container on its own file system.
func (d *Docker) Start(ctx context.Context, container string) error {
	_, err := d.act(ctx, container, "start", container)
	return err
}

// StartTogether starts the containers at once, the two resumes of F10. It
// starts none unless it may start all.
func (d *Docker) StartTogether(ctx context.Context, containers ...string) error {
	for _, c := range containers {
		project, err := d.projectOf(ctx, c)
		if err != nil {
			return err
		}
		if err := ownProject(project); err != nil {
			return fmt.Errorf("docker start %s: %w", c, err)
		}
	}
	gate := make(chan struct{})
	errs := make([]error, len(containers))
	var wg sync.WaitGroup
	for i, c := range containers {
		wg.Go(func() {
			<-gate
			_, errs[i] = d.run(ctx, "", "start", c)
		})
	}
	close(gate)
	wg.Wait()
	return errors.Join(errs...)
}

// Restart stops a container at once and starts it again.
func (d *Docker) Restart(ctx context.Context, container string) error {
	_, err := d.act(ctx, container, "restart", "-t", "0", container)
	return err
}

// Remove kills and removes a container and its anonymous volumes.
func (d *Docker) Remove(ctx context.Context, container string) error {
	_, err := d.act(ctx, container, "rm", "-f", "-v", container)
	return err
}

// Exec runs a command in a running container and returns its stdout.
func (d *Docker) Exec(ctx context.Context, container string, args ...string) (string, error) {
	return d.act(ctx, container, append([]string{"exec", container}, args...)...)
}

// Wait blocks until the container has exited and returns its exit code.
func (d *Docker) Wait(ctx context.Context, container string) (int, error) {
	out, err := d.run(ctx, "", "wait", container)
	if err != nil {
		return 0, err
	}
	code, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return 0, fmt.Errorf("docker wait: %w", err)
	}
	return code, nil
}

// Logs returns the end of what the container wrote to stdout, over all its
// starts.
func (d *Docker) Logs(ctx context.Context, container string) (string, error) {
	return d.run(ctx, "", "logs", "--tail", strconv.Itoa(logTail), container)
}

// ContainerSpec describes a runtime container.
type ContainerSpec struct {
	Project string
	Image   string
	Env     map[string]string
	Command []string
	// Control also puts the container on the control network.
	Control bool
	// Volume is a directory that gets an anonymous volume of its own.
	Volume string
	// VolumesFrom is a container of the same project whose volumes are mounted.
	VolumesFrom string
}

// Create creates a container in the network of a harness project.
func (d *Docker) Create(ctx context.Context, spec ContainerSpec) (string, error) {
	if err := ownProject(spec.Project); err != nil {
		return "", err
	}
	// never pulled: what runs is what was built or is already there
	args := []string{"create", "--pull", "never", "--network", network(spec.Project, serviceNetwork)}
	if spec.Control {
		args = append(args, "--network", network(spec.Project, controlNetwork))
	}
	// the labels make it a container of the project, which the guard asks for
	args = append(args, "--label", projectLabel+"="+spec.Project, "--label", serviceLabel+"=runtime")
	for name, value := range spec.Env {
		args = append(args, "--env", name+"="+value)
	}
	if spec.Volume != "" {
		args = append(args, "--volume", spec.Volume)
	}
	if spec.VolumesFrom != "" {
		project, err := d.projectOf(ctx, spec.VolumesFrom)
		if err != nil {
			return "", err
		}
		if project != spec.Project {
			return "", fmt.Errorf("%w: volumes of %q, not %q", ErrForeignProject, project, spec.Project)
		}
		args = append(args, "--volumes-from", spec.VolumesFrom)
	}
	out, err := d.run(ctx, "", append(append(args, spec.Image), spec.Command...)...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// Build builds an image of the repository at root and returns its id. It is
// tagged by that id: the containerd image store drops an image whose tag another
// build takes over.
func (d *Docker) Build(ctx context.Context, root, dockerfile, repository string) (string, error) {
	// an attestation carries the build's time and would give equal builds unequal ids
	out, err := d.run(ctx, "", "build", "-q", "--provenance=false", "-f", root+"/"+dockerfile, root)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(out)
	short := strings.TrimPrefix(id, "sha256:")
	_, err = d.run(ctx, "", "tag", id, repository+":"+short[:min(len(short), 12)])
	return id, err
}

func network(project, name string) string { return project + "_" + name }

// compose runs docker compose on one harness project with file on stdin
func (d *Docker) compose(ctx context.Context, project, file string, args ...string) (string, error) {
	if err := ownProject(project); err != nil {
		return "", err
	}
	return d.run(ctx, file, append([]string{"compose", "-p", project, "-f", "-"}, args...)...)
}

func (d *Docker) up(ctx context.Context, project string, images Images) error {
	return d.upWith(ctx, project, images, Topology{})
}

func (d *Docker) upWith(ctx context.Context, project string, images Images, t Topology) error {
	file := scriptedStackFile(nextStage, images, t.Script)
	args := append(t.profiles(), "up", "-d", "--wait", "--wait-timeout", "180")
	if len(images.Stack) > 0 {
		args = append(args, "--pull", "never")
	}
	_, err := d.compose(ctx, project, file, args...)
	return err
}

// down removes a harness project with its containers, volumes and network
func (d *Docker) down(ctx context.Context, project string) error {
	// down goes by the project's labels, the file only has to parse
	_, err := d.compose(ctx, project, stackFile(nextStage, Images{Double: doubleRepository, Tools: toolsRepository}), "down", "--volumes", "--remove-orphans", "--timeout", "5")
	return err
}

// containers lists the containers of a project, of one service when it is named
func (d *Docker) containers(ctx context.Context, project, service string) ([]string, error) {
	args := []string{"ps", "-a", "-q", "--filter", "label=" + projectLabel + "=" + project}
	if service != "" {
		args = append(args, "--filter", "label="+serviceLabel+"="+service)
	}
	out, err := d.run(ctx, "", args...)
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}
