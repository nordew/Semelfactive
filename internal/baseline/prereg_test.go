package baseline

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/nemesis"
)

const (
	root   = "../.."
	prereg = root + "/PREREGISTRATION.md"
)

const small = `# title
n: 20
columns: langgraph, canary-give-up
faults: none, kill_post
effects: charge, send
prose that mentions - guess: nothing
- guess: langgraph | kill_post | charge,send | DUPLICATE | because | with a bar
- observed: langgraph | none | charge | OK | 5 of 5
- guess: langgraph | none | send | OK | why
- extrapolated: canary-give-up | none | send | LOST | from charge
- n/a: canary-give-up | none, kill_post | a reason
`

func TestParse_WhenTheDocumentIsGood_ReturnsItsLines(t *testing.T) {
	got, err := Parse(strings.NewReader(small))

	require.NoError(t, err)
	assert.Equal(t, Grid{N: 20, Columns: []string{"langgraph", "canary-give-up"}, Faults: []string{"none", "kill_post"}, Effects: []string{"charge", "send"}}, got.Grid)
	assert.Equal(t, map[Key]Prediction{
		{"langgraph", "kill_post", "charge"}: {Verdict: "DUPLICATE", Why: "because | with a bar"},
		{"langgraph", "kill_post", "send"}:   {Verdict: "DUPLICATE", Why: "because | with a bar"},
		{"langgraph", "none", "charge"}:      {Verdict: "OK", Why: "5 of 5", Observed: true},
		{"langgraph", "none", "send"}:        {Verdict: "OK", Why: "why"},
		{"canary-give-up", "none", "send"}:   {Verdict: "LOST", Why: "from charge", Extrapolated: true},
	}, got.Predictions)
	assert.Equal(t, map[[2]string]string{
		{"canary-give-up", "none"}:      "a reason",
		{"canary-give-up", "kill_post"}: "a reason",
	}, got.NotApplicable)
}

func TestParse_WhenALineIsWrong_NamesIt(t *testing.T) {
	const head = "n: 20\ncolumns: a\nfaults: f\neffects: e\n"
	for name, tt := range map[string]struct{ doc, want string }{
		"no n":              {"columns: a\nfaults: f\neffects: e\n", "needs n, columns, faults and effects"},
		"empty":             {"", "needs n, columns, faults and effects"},
		"n not a number":    {"n: many\n", "line 1"},
		"n zero":            {"n: 0\n", "line 1"},
		"n twice":           {"n: 1\nn: 2\n", "line 2"},
		"unknown column":    {head + "- guess: b | f | e | OK | w\n", `line 5: unknown column "b"`},
		"unknown fault":     {head + "- guess: a | g | e | OK | w\n", `line 5: unknown fault "g"`},
		"unknown effect":    {head + "- guess: a | f | x | OK | w\n", `line 5: unknown effect "x"`},
		"unknown verdict":   {head + "- guess: a | f | e | FINE | w\n", `line 5: unknown verdict "FINE"`},
		"no reason":         {head + "- guess: a | f | e | OK\n", "line 5"},
		"empty reason":      {head + "- guess: a | f | e | OK | \n", "line 5"},
		"two for one cell":  {head + "- guess: a | f | e | OK | w\n- observed: a | f | e | OK | w\n", "line 6: a f e has a line already"},
		"n/a twice":         {head + "- n/a: a | f | w\n- n/a: a | f | w\n", "line 6"},
		"n/a short":         {head + "- n/a: a | f\n", "line 5"},
		"lines before head": {"- guess: a | f | e | OK | w\n", `line 1: unknown column "a"`},
	} {
		_, err := Parse(strings.NewReader(tt.doc))

		require.ErrorContains(t, err, tt.want, name)
	}
}

func registry(t *testing.T) func(string) nemesis.Column {
	return func(name string) nemesis.Column {
		t.Helper()
		if c, ok := nemesis.Adapter(nemesis.NewDocker(), name, time.Second); ok {
			return c
		}
		kind, ok := CanaryKind(name)
		require.True(t, ok, "%q is no column", name)
		return nemesis.Canary(nemesis.NewDocker(), kind, time.Second)
	}
}

func loaded(t *testing.T) Prereg {
	t.Helper()
	p, err := Load(prereg)
	require.NoError(t, err)
	return p
}

// the numbers of the phase brief
func TestPrereg_WhenItIsTheRepositorys_Plans318CellsOf20(t *testing.T) {
	p := loaded(t)

	assert.Equal(t, 20, p.N)
	assert.Equal(t, []string{
		"langgraph", "langgraph-retry", "temporal", "claude", "claude-noretry", "pydantic", "pydantic-temporal",
		"canary-perfect", "canary-blind-retry", "canary-give-up",
	}, p.Columns)
	assert.Len(t, p.Faults, 12)
	assert.Equal(t, []string{"charge", "send", "release"}, p.Effects)
	cells := p.Cells(registry(t))
	run, na := 0, 0
	for _, c := range cells {
		if c.NA == "" {
			run++
		} else {
			na++
		}
	}
	assert.Equal(t, 318, run)
	assert.Equal(t, 42, na)
}

// canaries first, so that a void tag shows before the adapters spend hours
func TestCells_WhenOrdered_PutTheCanariesFirst(t *testing.T) {
	cells := loaded(t).Cells(registry(t))

	require.Len(t, cells, 360)
	for i, c := range cells {
		assert.Equal(t, i < 108, strings.HasPrefix(c.Column, "canary-"), "%d %s", i, c.Column)
	}
	assert.Equal(t, Key{"canary-perfect", "none", "charge"}, cells[0].Key)
}

func TestPrereg_WhenCompared_SaysOfEveryCellWhatTheCodeDoes(t *testing.T) {
	p := loaded(t)

	for _, c := range p.Cells(registry(t)) {
		name := c.Column + " " + c.Fault + " " + c.Effect
		_, predicted := p.Predictions[c.Key]
		_, canary := CanaryKind(c.Column)
		assert.Equal(t, c.NA == "" && !canary, predicted, "%s: a guess or an observation, and only for an adapter cell that runs", name)
		assert.Equal(t, c.NA, p.NotApplicable[[2]string{c.Column, c.Fault}], name)
	}
}

// what had been run before the tag, from the phase 5 log and check: none on all
// six columns for the three effects, the fault cells on charge
func TestPrereg_WhenACellWasSeen_MarksItObserved(t *testing.T) {
	p := loaded(t)
	phase5 := []string{"langgraph", "temporal", "claude", "claude-noretry", "pydantic", "pydantic-temporal"}
	want := map[Key]bool{}
	for _, column := range phase5 {
		for _, effect := range p.Effects {
			want[Key{column, "none", effect}] = true
		}
		want[Key{column, "kill_post", "charge"}] = true
	}
	for _, column := range []string{"claude", "claude-noretry"} {
		want[Key{column, "http500_post", "charge"}] = true
		want[Key{column, "timeout_post", "charge"}] = true
	}
	want[Key{"langgraph", "http500_post", "charge"}] = true
	want[Key{"pydantic", "http500_post", "charge"}] = true
	// phase 1 spike: 50 kills before and after the commit on charge for these
	// four runtimes, and one claude-noretry kill after the commit
	for _, column := range []string{"langgraph", "temporal", "claude", "pydantic"} {
		want[Key{column, "kill_pre", "charge"}] = true
		want[Key{column, "kill_post", "charge"}] = true
	}
	want[Key{"claude-noretry", "kill_post", "charge"}] = true
	// phase 6: none of the new column, and F8 to F10 as far as they were run
	for _, effect := range p.Effects {
		want[Key{"langgraph-retry", "none", effect}] = true
	}
	for _, column := range []string{"langgraph", "langgraph-retry", "temporal", "pydantic-temporal"} {
		want[Key{column, "store_partition", "charge"}] = true
		want[Key{column, "zombie", "charge"}] = true
		want[Key{column, "concurrent_resume", "charge"}] = true
	}
	for _, column := range []string{"claude", "claude-noretry"} {
		want[Key{column, "zombie", "charge"}] = true
		want[Key{column, "concurrent_resume", "charge"}] = true
	}

	for key := range want {
		assert.True(t, p.Predictions[key].Observed, "%v", key)
	}
	for key, got := range p.Predictions {
		assert.Equal(t, want[key], got.Observed, "%v", key)
	}
}

// a send or release cell whose charge cell was seen is as good as known: it is
// no guess, and it says what the charge cell said
func TestPrereg_WhenTheChargeCellWasSeen_ExtrapolatesTheOtherEffects(t *testing.T) {
	p := loaded(t)
	extrapolated := 0
	for key, got := range p.Predictions {
		charge := p.Predictions[Key{key.Column, key.Fault, "charge"}]
		if got.Extrapolated {
			extrapolated++
			assert.True(t, key.Effect != "charge" && charge.Observed, "%v", key)
			assert.Equal(t, charge.Verdict, got.Verdict, "%v", key)
			continue
		}
		assert.False(t, charge.Observed && !got.Observed, "%v is a guess beside an observed charge cell", key)
	}
	assert.Positive(t, extrapolated)
}

func TestPrereg_WhenItStatesTheCanaryTable_IsTheFixedOne(t *testing.T) {
	body, err := os.ReadFile(prereg)
	require.NoError(t, err)
	rows := 0
	for line := range strings.Lines(string(body)) {
		cells := strings.Split(strings.TrimSpace(line), "|")
		if len(cells) != 6 {
			continue
		}
		fault := strings.TrimSpace(cells[1])
		if _, ok := nemesis.Expected("canary-perfect", fault); !ok {
			continue
		}
		rows++
		for i, column := range []string{"canary-perfect", "canary-blind-retry", "canary-give-up"} {
			want, ok := nemesis.Expected(column, fault)
			require.True(t, ok)
			assert.Equal(t, want, strings.TrimSpace(cells[i+2]), "%s %s", column, fault)
		}
	}
	assert.Equal(t, 9, rows)
}

func TestPrereg_WhenItStatesSettingsAndVersions_TheyAreTheCodes(t *testing.T) {
	body, err := os.ReadFile(prereg)
	require.NoError(t, err)
	o := nemesis.DefaultOptions()
	seconds := func(d time.Duration) string { return strconv.FormatFloat(d.Seconds(), 'f', -1, 64) + " s" }
	for _, want := range []string{
		"| tool client timeout | " + seconds(o.ClientTimeout) + " |",
		"| max_bound | " + seconds(o.MaxBound) + " |",
		"| timeout_late delay | " + seconds(o.LateDelay) + " |",
		fmt.Sprintf("| timeout_late_tail | Pareto scale %s, alpha %v |", seconds(o.TailScale), o.TailAlpha),
		fmt.Sprintf("seed %d plus the run's index", o.Seed),
		"| barrier wait | " + seconds(o.BarrierWait) + " |",
		fmt.Sprintf("| run deadline | %d min |", int(o.RunDeadline.Minutes())),
		"plus " + seconds(o.RecoveryMargin) + ":",
	} {
		assert.Contains(t, string(body), want)
	}
	for column, dir := range map[string]string{"langgraph": "langgraph", "temporal": "temporal", "claude": "claude", "pydantic": "pydantic"} {
		versions, err := Packages(root+"/adapters", dir)
		require.NoError(t, err)
		require.NotEmpty(t, versions)
		for name, version := range versions {
			// the document states the runtimes and their stores, not their clients
			if name == "httpx" || name == "langchain-openai" || name == "psycopg" {
				continue
			}
			assert.Contains(t, string(body), "`"+name+"` "+version, "%s %s", column, name)
		}
	}
}

func TestPackages_WhenReadFromAnAdapter_AreItsDirectDependenciesAtTheLockedVersion(t *testing.T) {
	got, err := Packages(root+"/adapters", "claude")

	require.NoError(t, err)
	// docs/agentlog/phase-5.md
	assert.Equal(t, "0.2.205", got["claude-agent-sdk"])

	_, err = Packages(root+"/adapters", "no-such-adapter")
	require.Error(t, err)
}
