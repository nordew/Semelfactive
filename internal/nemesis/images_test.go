package nemesis

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/canaries"
)

func TestStart_WhenACanaryStarts_CreatesItFromTheBuiltImageWithoutPulling(t *testing.T) {
	for kind, networks := range map[canaries.Kind]string{
		canaries.Perfect:    "--network sfrun-x_service --network sfrun-x_control ",
		canaries.BlindRetry: "--network sfrun-x_service ",
		canaries.GiveUp:     "--network sfrun-x_service ",
	} {
		r := &fakeCLI{label: "sfrun-x"}

		_, err := Canary(r.docker(), kind, time.Second).Start(context.Background(),
			Slot{Project: "sfrun-x", ToolsImage: "sha256:abc"}, RunSpec{RunID: "r"})

		require.NoError(t, err)
		create := r.acted()[0]
		assert.True(t, strings.HasPrefix(create, "create --pull never "+networks+"--label "), create)
		assert.True(t, strings.HasSuffix(create, " sha256:abc /canary "+string(kind)), create)
	}
}

func TestStackFile_WhenGivenImageIDs_RunsThoseAndNoTag(t *testing.T) {
	file := stackFile(nextStage, Images{Double: "sha256:d0", Tools: "sha256:70"})

	assert.Contains(t, file, `image: "sha256:d0"`)
	assert.Contains(t, file, `image: "sha256:70"`)
	assert.NotContains(t, file, "image: sfrun-")
	// the placeholders, not every "@": a DSN has one
	assert.NotRegexp(t, "@[A-Z_]+@", file)
}

// a tag that another build can take over would lose the image under the first
func TestBuildImages_WhenBuilt_ReturnsTheIDsTheBuildPrintedAndTagsEachByItsOwn(t *testing.T) {
	ids := map[string]string{
		"root/Dockerfile.sfdouble": "sha256:" + strings.Repeat("d", 64),
		"root/Dockerfile.sfrun":    "sha256:" + strings.Repeat("7", 64),
	}
	var tags []string
	d := &Docker{run: func(_ context.Context, _ string, args ...string) (string, error) {
		if args[0] == "tag" {
			tags = append(tags, strings.Join(args, " "))
			return "", nil
		}
		assert.NotContains(t, args, "-t")
		assert.Contains(t, args, "--provenance=false")
		return ids[args[len(args)-2]] + "\n", nil
	}}

	got, err := d.BuildImages(context.Background(), "root")

	require.NoError(t, err)
	assert.Equal(t, Images{Double: ids["root/Dockerfile.sfdouble"], Tools: ids["root/Dockerfile.sfrun"]}, got)
	assert.Equal(t, []string{
		"tag " + ids["root/Dockerfile.sfdouble"] + " sfrun-sfdouble:dddddddddddd",
		"tag " + ids["root/Dockerfile.sfrun"] + " sfrun-tools:777777777777",
	}, tags)
}

func TestRecordImages_WhenCalledForEachCell_AppendsALineEach(t *testing.T) {
	tag := t.TempDir()

	require.NoError(t, recordImages(tag, []string{"a", "b"}, Images{Double: "sha256:d", Tools: "sha256:t"}))
	require.NoError(t, recordImages(tag, []string{"c"}, Images{Double: "sha256:d", Tools: "sha256:u"}))

	body, err := os.ReadFile(filepath.Join(tag, "images.jsonl"))
	require.NoError(t, err)
	assert.Equal(t, `{"runs":["a","b"],"sfdouble":"sha256:d","tools":"sha256:t"}`+"\n"+
		`{"runs":["c"],"sfdouble":"sha256:d","tools":"sha256:u"}`+"\n", string(body))
}

func TestRecordImages_WhenTheFileIsASymlink_RefusesAndLeavesTheTarget(t *testing.T) {
	tag, target := t.TempDir(), filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(target, []byte("kept"), 0o600))
	require.NoError(t, os.Symlink(target, filepath.Join(tag, "images.jsonl")))

	require.Error(t, recordImages(tag, []string{"a"}, Images{}))

	body, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "kept", string(body))
}

// an unanswering toxiproxy must not hang the harness
func TestCreateProxies_WhenToxiproxyNeverAnswers_GivesUp(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s := &Stack{toxi: Toxiproxy{Base: srv.URL, Client: newControlClient()}}
	started := time.Now()

	err := s.createProxies(ctx, 200*time.Millisecond)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(started), 3*time.Second)
}
