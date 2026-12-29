package baseline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
)

// ManifestFile records, next to the runs of a tag, what they were made from.
const ManifestFile = "manifest.json"

var resultsTag = regexp.MustCompile(`^baseline-v([1-9][0-9]*)$`)

// IsBaselineTag says that a results tag claims to be a baseline matrix, in any
// spelling: a disk that ignores case has one directory for all of them.
func IsBaselineTag(tag string) bool { return strings.HasPrefix(strings.ToLower(tag), "baseline-") }

// Numbered says that a baseline tag is one a preregistration can name.
func Numbered(tag string) bool { return resultsTag.MatchString(tag) }

// PreregTagFor is the git tag the preregistration of a results tag must be
// under: prereg-vK for baseline-vK, prereg-v1 for a tag of no baseline.
func PreregTagFor(tag string) string {
	if m := resultsTag.FindStringSubmatch(tag); m != nil {
		return "prereg-v" + m[1]
	}
	return "prereg-v1"
}

// Errors a runner refuses to start with.
var (
	ErrDirty       = errors.New("the tree is dirty")
	ErrNoPrereg    = errors.New("the preregistration's tag is missing")
	ErrNotAncestor = errors.New("the preregistration's tag is not an ancestor of HEAD")
	ErrNotPrereg   = errors.New("the tree is not the preregistered one outside results")
	ErrUnaccounted = errors.New("the tag holds runs its manifest does not account for")
	ErrRunGone     = errors.New("a run the tag made is neither there nor set aside")
	ErrBadManifest = errors.New("the manifest cannot be read, it is empty or cut short")
	ErrCodeChanged = errors.New("the code changed since the tag's first run")
	ErrOtherGrid   = errors.New("the results tag was made for another grid")
)

// Git runs git in the repository and returns its output.
type Git func(ctx context.Context, args ...string) (string, error)

// Status is git status of the tree without the excluded paths, empty when clean.
func Status(ctx context.Context, git Git, exclude []string) (string, error) {
	args := []string{"status", "--porcelain", "--untracked-files=all", "--", "."}
	for _, path := range exclude {
		args = append(args, ":(exclude)"+path)
	}
	out, err := git(ctx, args...)
	if err != nil {
		return "", fmt.Errorf("git status: %w", err)
	}
	return strings.TrimRight(out, "\n"), nil
}

// Head is the commit of the tree.
func Head(ctx context.Context, git Git) (string, error) {
	out, err := git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("git rev-parse: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// CheckTree refuses a tree that is dirty, does not descend from the tagged
// preregistration, or differs from it anywhere but in results, and returns its
// commit. exclude holds the results of the tag itself, which a restart finds in
// the tree.
func CheckTree(ctx context.Context, git Git, preregTag string, exclude []string) (string, error) {
	ref := "refs/tags/" + preregTag
	if _, err := git(ctx, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err != nil {
		return "", fmt.Errorf("%w: %s: %w", ErrNoPrereg, preregTag, err)
	}
	if _, err := git(ctx, "merge-base", "--is-ancestor", ref, "HEAD"); err != nil {
		return "", fmt.Errorf("%w: %s: %w", ErrNotAncestor, preregTag, err)
	}
	if _, err := git(ctx, "diff", "--quiet", ref, "HEAD", "--", ".", ":(exclude)results"); err != nil {
		return "", fmt.Errorf("%w: %s: %w", ErrNotPrereg, preregTag, err)
	}
	status, err := Status(ctx, git, exclude)
	if err != nil {
		return "", err
	}
	if status != "" {
		return "", fmt.Errorf("%w:\n%s", ErrDirty, status)
	}
	return Head(ctx, git)
}

// SameCode refuses a HEAD that differs from the earlier commit anywhere but in
// results, which may be committed between two starts.
func SameCode(ctx context.Context, git Git, earlier string) error {
	if _, err := git(ctx, "diff", "--quiet", earlier, "HEAD", "--", ".", ":(exclude)results"); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrCodeChanged, earlier, err)
	}
	return nil
}

// Start is what one start of the runner was made from.
type Start struct {
	Time   time.Time `json:"time,omitzero"`
	Commit string    `json:"commit"`
	// Clean says that git status, the tag's own results aside, was empty.
	Clean  bool   `json:"clean"`
	Status string `json:"status,omitempty"`
	Slots  int    `json:"slots,omitempty"`
	// Images are the ids of every image a slot runs, by name.
	Images   map[string]string            `json:"images,omitempty"`
	Packages map[string]map[string]string `json:"packages,omitempty"`
}

// Manifest is what a results tag was planned as and started from.
type Manifest struct {
	Grid
	Starts []Start `json:"starts"`
	// Runs are the run directories the runner has set out to make. It records
	// them before it makes them.
	Runs []string `json:"runs,omitempty"`
	// Made are those whose directory was there. One of them that is gone, and
	// not set aside, was deleted by hand.
	Made []string `json:"made,omitempty"`
}

// ReadManifest reads the manifest of a tag. ok is false for a tag without one.
func ReadManifest(tag string) (m Manifest, ok bool, err error) {
	body, err := os.ReadFile(filepath.Join(tag, ManifestFile))
	if errors.Is(err, fs.ErrNotExist) {
		return Manifest{}, false, nil
	}
	if err != nil {
		return Manifest{}, false, fmt.Errorf("manifest: %w", err)
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return Manifest{}, false, fmt.Errorf("%w: %s: %w", ErrBadManifest, filepath.Join(tag, ManifestFile), err)
	}
	return m, true, nil
}

// RecordStart adds a start to the manifest of a tag, which it writes on the
// first one.
func RecordStart(tag string, grid Grid, start Start) error {
	m, ok, err := ReadManifest(tag)
	if err != nil {
		return err
	}
	if ok && !reflect.DeepEqual(m.Grid, grid) {
		return fmt.Errorf("%w: %s", ErrOtherGrid, tag)
	}
	m.Grid, m.Starts = grid, append(m.Starts, start)
	return writeManifest(tag, m)
}

// RecordRuns adds run directories to the manifest of a tag.
func RecordRuns(tag string, names []string) error {
	m, _, err := ReadManifest(tag)
	if err != nil {
		return err
	}
	for _, name := range names {
		if !slices.Contains(m.Runs, name) {
			m.Runs = append(m.Runs, name)
		}
	}
	if err := os.MkdirAll(tag, 0o755); err != nil {
		return err
	}
	return writeManifest(tag, m)
}

// Unaccounted refuses a tag that holds a run directory, or a link to one, that
// the runner did not record: sf run or a hand made it.
func Unaccounted(tag string) error {
	entries, err := os.ReadDir(tag)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	m, _, err := ReadManifest(tag)
	if err != nil {
		return err
	}
	var unknown []string
	for _, e := range entries {
		if (e.IsDir() || e.Type()&fs.ModeSymlink != 0) && !slices.Contains(m.Runs, e.Name()) {
			unknown = append(unknown, e.Name())
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("%w: %s", ErrUnaccounted, strings.Join(unknown, ", "))
	}
	return nil
}

func writeManifest(tag string, m Manifest) error {
	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	// through a synced temporary file and a synced directory, so that neither a
	// stop nor a power cut leaves half a manifest
	tmp := filepath.Join(tag, "."+ManifestFile)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	_, err = f.Write(append(body, '\n'))
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(tag, ManifestFile)); err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	dir, err := os.Open(tag)
	if err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	return nil
}

// RecordMade adds runs whose directory is there.
func RecordMade(tag string, names ...string) error {
	m, _, err := ReadManifest(tag)
	if err != nil {
		return err
	}
	n := len(m.Made)
	for _, name := range names {
		if !slices.Contains(m.Made, name) {
			m.Made = append(m.Made, name)
		}
	}
	if len(m.Made) == n {
		return nil
	}
	if err := os.MkdirAll(tag, 0o755); err != nil {
		return err
	}
	return writeManifest(tag, m)
}

// TagImages are the ids a tag runs: built by build at its first start, and at
// every later one those the first recorded, each looked for by has.
func TagImages(ctx context.Context, tag string, build func(context.Context) (map[string]string, error),
	has func(context.Context, string) error,
) (map[string]string, error) {
	m, _, err := ReadManifest(tag)
	if err != nil {
		return nil, err
	}
	if len(m.Starts) == 0 {
		return build(ctx)
	}
	made := m.Starts[0].Images
	for _, name := range slices.Sorted(maps.Keys(made)) {
		if err := has(ctx, made[name]); err != nil {
			return nil, fmt.Errorf("%s %s: %w", name, made[name], err)
		}
	}
	return made, nil
}
