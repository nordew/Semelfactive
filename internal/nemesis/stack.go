package nemesis

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nordew/semelfactive/internal/ledger"
)

//go:embed compose.yaml
var composeFile string

const (
	// where the built images are listed, one tag per id
	doubleRepository = "sfrun-sfdouble"
	toolsRepository  = "sfrun-tools"

	// the direct arm's stage behind the hop: toxiproxy "b", in front of the doubles
	nextStage  = "http://toxiproxy:8667"
	serviceURL = "http://toxiproxy:8666"
	doubleURL  = "http://sfdouble:8081"

	downTimeout  = 2 * time.Minute
	proxyTimeout = 30 * time.Second
)

var errProjectExists = errors.New("compose project already has containers")

// Images are the ids of the images one harness built.
type Images struct {
	Double string `json:"sfdouble"`
	Tools  string `json:"tools"`
	// Runtime is the adapter's image, empty for a canary.
	Runtime string `json:"runtime,omitempty"`
	// Stack pins the images the stack file names itself, id by reference. Empty
	// leaves them as they are named.
	Stack map[string]string `json:"-"`
}

func stackFile(next string, images Images) string { return scriptedStackFile(next, images, "") }

func scriptedStackFile(next string, images Images, script string) string {
	// compose would read "$" as a variable; a JSON string is a YAML string
	content, _ := json.Marshal(strings.ReplaceAll(script, "$", "$$")) // a string always marshals
	file := composeFile
	if len(images.Stack) > 0 {
		file = stackImage.ReplaceAllStringFunc(file, func(line string) string {
			m := stackImage.FindStringSubmatch(line)
			id, ok := images.Stack[m[2]]
			if !ok {
				return line
			}
			return m[1] + `image: "` + id + `"` + "\n" + m[1] + "pull_policy: never"
		})
	}
	return strings.NewReplacer("@NEXT_STAGE@", next, "@DOUBLE_IMAGE@", images.Double, "@TOOLS_IMAGE@", images.Tools,
		"@SCRIPT@", string(content)).Replace(file)
}

// BuildImages builds what a stack runs from the repository at root.
func (d *Docker) BuildImages(ctx context.Context, root string) (Images, error) {
	double, err := d.Build(ctx, root, "Dockerfile.sfdouble", doubleRepository)
	if err != nil {
		return Images{}, err
	}
	tools, err := d.Build(ctx, root, "Dockerfile.sfrun", toolsRepository)
	if err != nil {
		return Images{}, err
	}
	return Images{Double: double, Tools: tools}, nil
}

// Stack is one compose project of the harness: ledger, doubles, toxiproxy and
// hop. It runs one run at a time.
type Stack struct {
	Project  string
	docker   *Docker
	images   Images
	topology Topology
	pool     *pgxpool.Pool
	store    *ledger.Store
	// published ports of the control APIs
	control *http.Client
	double  string
	hop     hopClient
	toxi    Toxiproxy
}

func newProjectName() string { return ProjectPrefix + strings.ToLower(rand.Text()[:8]) }

// Up creates the stack of a new project and waits until it is healthy. A
// failure leaves nothing behind.
func Up(ctx context.Context, d *Docker, project string, images Images) (*Stack, error) {
	return UpWith(ctx, d, project, images, Topology{})
}

// UpWith is Up for a slot that holds the backends of a topology too.
func UpWith(ctx context.Context, d *Docker, project string, images Images, topology Topology) (_ *Stack, err error) {
	if err := ownProject(project); err != nil {
		return nil, err
	}
	// the harness only ever resets and removes what it created itself
	existing, err := d.containers(ctx, project, "")
	if err != nil {
		return nil, err
	}
	if len(existing) > 0 {
		return nil, fmt.Errorf("%w: %s", errProjectExists, project)
	}
	s := &Stack{Project: project, docker: d, images: images, topology: topology}
	defer func() {
		if err != nil {
			err = errors.Join(err, s.Down(ctx))
		}
	}()
	if err := d.upWith(ctx, project, images, topology); err != nil {
		return nil, err
	}
	var dbAddr, doubleAddr, hopAddr, toxiAddr string
	for _, p := range []struct {
		service, port string
		into          *string
	}{
		{"postgres-ledger", "5432", &dbAddr},
		{"sfdouble", "8081", &doubleAddr},
		{"hop", "8091", &hopAddr},
		{"toxiproxy", "8474", &toxiAddr},
	} {
		out, err := d.compose(ctx, project, stackFile(nextStage, images), "port", p.service, p.port)
		if err != nil {
			return nil, err
		}
		*p.into = strings.TrimSpace(out)
	}
	s.control = newControlClient()
	s.double, s.hop = "http://"+doubleAddr, hopClient{client: s.control, base: "http://" + hopAddr}
	s.toxi = Toxiproxy{Base: "http://" + toxiAddr, Client: s.control}
	if s.pool, err = pgxpool.New(ctx, "postgres://ledger:ledger-local-only@"+dbAddr+"/ledger"); err != nil {
		return nil, fmt.Errorf("open ledger: %w", err)
	}
	s.store = ledger.NewStore(s.pool)
	if err := s.createProxies(ctx, proxyTimeout); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Stack) createProxies(ctx context.Context, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := s.toxi.Create(ctx, "a", "0.0.0.0:8666", "hop:8090"); err != nil {
		return err
	}
	for _, p := range s.topology.proxies() {
		if err := s.toxi.Create(ctx, p.name, p.listen, p.upstream); err != nil {
			return err
		}
	}
	// only on the control network, or a runtime could go around the faults
	return s.toxi.Create(ctx, "b", "toxiproxy-control:8667", "sfdouble:8080")
}

// Down removes the project. It runs even when ctx has ended, so that an
// interrupted harness leaves nothing behind.
func (s *Stack) Down(ctx context.Context) error {
	if s.pool != nil {
		s.pool.Close()
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), downTimeout)
	defer cancel()
	// compose down leaves the containers it did not start, such as a runtime that
	// Close could not remove, and those keep the network
	left, errs := s.docker.containers(ctx, s.Project, "")
	for _, c := range left {
		errs = errors.Join(errs, s.docker.Remove(ctx, c))
	}
	if err := errors.Join(errs, s.docker.down(ctx, s.Project)); err != nil {
		return fmt.Errorf("remove stack %s: %w", s.Project, err)
	}
	return nil
}

// Reset empties the stores and clears every fault, for the next run.
func (s *Stack) Reset(ctx context.Context) error {
	if err := s.truncate(ctx); err != nil {
		return fmt.Errorf("reset stores: %w", err)
	}
	if err := s.toxi.Reset(ctx); err != nil {
		return err
	}
	if err := s.resetBackends(ctx); err != nil {
		return err
	}
	return s.hop.reset(ctx)
}

// truncate deletes the ledger's rows. It goes through the project's own
// container and takes no DSN, so no other database can be reached.
func (s *Stack) truncate(ctx context.Context) error {
	id, err := s.service(ctx, "postgres-ledger")
	if err != nil {
		return err
	}
	_, err = s.docker.Exec(ctx, id, "psql", "-U", "ledger", "-d", "ledger", "-v", "ON_ERROR_STOP=1",
		"-c", "TRUNCATE effect, request_log RESTART IDENTITY")
	return err
}

// Slot is what a column needs to start a runtime in a stack.
type Slot struct {
	Project string
	// ToolsImage is the id of the harness's image of sf and the canaries.
	ToolsImage string
	// ServiceURL is where the runtime writes, through every fault.
	ServiceURL string
	// ControlURL is the double's control API, for the canary that reads it.
	ControlURL string
}

func (s *Stack) slot() Slot {
	return Slot{Project: s.Project, ToolsImage: s.images.Tools, ServiceURL: serviceURL, ControlURL: doubleURL}
}

// Toxiproxy is the control API of one toxiproxy server.
type Toxiproxy struct {
	Base   string
	Client *http.Client
}

// Create adds a proxy.
func (t Toxiproxy) Create(ctx context.Context, name, listen, upstream string) error {
	return call(ctx, t.Client, http.MethodPost, t.Base+"/proxies",
		map[string]any{"name": name, "listen": listen, "upstream": upstream, "enabled": true}, nil)
}

// Cut closes a proxy and every connection through it, the partition of F8.
func (t Toxiproxy) Cut(ctx context.Context, name string) error { return t.enable(ctx, name, false) }

// Restore opens a cut proxy again.
func (t Toxiproxy) Restore(ctx context.Context, name string) error { return t.enable(ctx, name, true) }

func (t Toxiproxy) enable(ctx context.Context, name string, on bool) error {
	return call(ctx, t.Client, http.MethodPost, t.Base+"/proxies/"+name, map[string]bool{"enabled": on}, nil)
}

// Reset restores every proxy and removes every toxic.
func (t Toxiproxy) Reset(ctx context.Context) error {
	return call(ctx, t.Client, http.MethodPost, t.Base+"/reset", nil, nil)
}
