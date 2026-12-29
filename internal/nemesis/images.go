package nemesis

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// an image the stack file names itself, the built ones are placeholders: the
// indent and the reference
var stackImage = regexp.MustCompile(`(?m)^([ \t]+)image: ([a-z][^\s"]+)$`)

// ErrImageGone stops a tag that lost an image it started with. Nothing is built
// in its place: it would not be the same image.
var ErrImageGone = errors.New("an image the tag started with is gone, the tag cannot be continued")

// the names of the built images, as a manifest records them
const (
	doubleName    = "sfdouble"
	toolsName     = "tools"
	adapterPrefix = "adapter-"
)

func composeImages() []string {
	refs := map[string]bool{}
	for _, m := range stackImage.FindAllStringSubmatch(composeFile, -1) {
		refs[m[2]] = true
	}
	return slices.Sorted(maps.Keys(refs))
}

func (d *Docker) imageID(ctx context.Context, ref string) (string, error) {
	out, err := d.run(ctx, "", "image", "inspect", "-f", "{{.Id}}", ref)
	return strings.TrimSpace(out), err
}

// HasImage looks for an image on this machine and asks no registry. A daemon
// that fails to answer is not ErrImageGone.
func (d *Docker) HasImage(ctx context.Context, id string) error {
	_, err := d.imageID(ctx, id)
	if err != nil && strings.Contains(err.Error(), "No such image") {
		return fmt.Errorf("%w: %w", ErrImageGone, err)
	}
	return err
}

// BuildAll builds every image the columns run, pulls those the stack file names
// and returns the id of each by name. It is the only step of a tag that may ask
// a registry.
func (d *Docker) BuildAll(ctx context.Context, root string, columns []Column) (map[string]string, error) {
	built, err := d.BuildImages(ctx, root)
	if err != nil {
		return nil, err
	}
	ids := map[string]string{doubleName: built.Double, toolsName: built.Tools}
	for _, c := range columns {
		a, ok := c.(AdapterColumn)
		if !ok || ids[adapterPrefix+a.Dir] != "" {
			continue
		}
		if a, err = a.build(ctx, d, root); err != nil {
			return nil, err
		}
		ids[adapterPrefix+a.Dir] = a.container.Image
	}
	for _, ref := range composeImages() {
		if _, err := d.run(ctx, "", "pull", "-q", ref); err != nil {
			return nil, fmt.Errorf("pull %s: %w", ref, err)
		}
		if ids[ref], err = d.imageID(ctx, ref); err != nil {
			return nil, fmt.Errorf("pull %s: %w", ref, err)
		}
	}
	return ids, nil
}

// pinned takes a cell's images from those made earlier and checks that each is
// still there
func (d *Docker) pinned(ctx context.Context, made map[string]string, column Column) (Images, error) {
	var missing error
	get := func(name string) string {
		id := made[name]
		if missing != nil {
			return id
		}
		if id == "" {
			missing = fmt.Errorf("%w: %s was never made", ErrImageGone, name)
		} else if err := d.HasImage(ctx, id); err != nil {
			missing = fmt.Errorf("%s %s: %w", name, id, err)
		}
		return id
	}
	images := Images{Double: get(doubleName), Tools: get(toolsName), Stack: map[string]string{}}
	if a, ok := column.(AdapterColumn); ok {
		images.Runtime = get(adapterPrefix + a.Dir)
	}
	for _, ref := range composeImages() {
		images.Stack[ref] = get(ref)
	}
	return images, missing
}
