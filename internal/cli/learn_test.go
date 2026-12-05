package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	learnsvc "github.com/eshaffer321/itemize/internal/application/learn"
	"github.com/eshaffer321/itemize/internal/domain/learn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeLearnService struct {
	plan       *learnsvc.Plan
	planErr    error
	applyErr   error
	applyRes   learnsvc.ApplyResult
	gotOpts    learnsvc.Options
	planCalls  int
	applyCalls int
	applied    []learn.Proposal
}

func (f *fakeLearnService) Plan(_ context.Context, o learnsvc.Options) (*learnsvc.Plan, error) {
	f.planCalls++
	f.gotOpts = o
	return f.plan, f.planErr
}

func (f *fakeLearnService) Apply(_ context.Context, p []learn.Proposal) (learnsvc.ApplyResult, error) {
	f.applyCalls++
	f.applied = p
	return f.applyRes, f.applyErr
}

func samplePlan() *learnsvc.Plan {
	return &learnsvc.Plan{
		RecordsScanned: 5,
		Proposals:      []learn.Proposal{{ItemName: "Dog Food", Provider: "walmart", OldCategoryName: "Groceries", NewCategoryName: "Pets", OrderID: "o1"}},
		Skips:          []learn.Skip{{Reason: learn.SkipPending}, {Reason: learn.SkipPending}, {Reason: learn.SkipUnchanged}},
	}
}

func run(t *testing.T, svc *fakeLearnService, isTTY bool, stdin string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := RunLearnCommand(context.Background(), LearnDeps{Service: svc, IsTerminal: func(io.Reader) bool { return isTTY }}, args, strings.NewReader(stdin), &out)
	return out.String(), err
}

func TestLearn_DryRunWritesNothing(t *testing.T) {
	svc := &fakeLearnService{plan: samplePlan()}
	// dry-run works on non-TTY without -yes
	out, err := run(t, svc, false, "", "-dry-run", "-days", "7", "-provider", "walmart", "-include-multi-item")
	require.NoError(t, err)
	assert.Zero(t, svc.applyCalls)
	assert.Equal(t, learnsvc.Options{Days: 7, Provider: "walmart", IncludeMultiItem: true}, svc.gotOpts)
	assert.Contains(t, out, "ITEM")
	assert.Contains(t, out, "OLD CATEGORY → NEW CATEGORY")
	assert.Contains(t, out, "Dog Food")
	assert.Contains(t, out, "Groceries → Pets")
	assert.Contains(t, out, "pending")
	assert.Regexp(t, `pending\s+2`, out)
	assert.Contains(t, out, "Dry run")
}

func TestLearn_ConfirmYes(t *testing.T) {
	svc := &fakeLearnService{plan: samplePlan(), applyRes: learnsvc.ApplyResult{Written: 1, Preserved: 2}}
	out, err := run(t, svc, true, "y\n")
	require.NoError(t, err)
	assert.Equal(t, 1, svc.applyCalls)
	assert.Len(t, svc.applied, 1)
	assert.Contains(t, out, "[y/N]")
	assert.Contains(t, out, "Learned 1")
	assert.Contains(t, out, "2 kept")
	assert.Equal(t, 30, svc.gotOpts.Days)
}

func TestLearn_ConfirmNoOrEOF(t *testing.T) {
	for _, in := range []string{"n\n", "\n", "", "maybe\n"} {
		svc := &fakeLearnService{plan: samplePlan()}
		out, err := run(t, svc, true, in)
		require.NoError(t, err)
		assert.Zero(t, svc.applyCalls, "input %q", in)
		assert.Contains(t, out, "Aborted")
	}
}

func TestLearn_YesFlagSkipsPrompt(t *testing.T) {
	svc := &fakeLearnService{plan: samplePlan(), applyRes: learnsvc.ApplyResult{Written: 1}}
	out, err := run(t, svc, false, "", "-yes")
	require.NoError(t, err)
	assert.Equal(t, 1, svc.applyCalls)
	assert.NotContains(t, out, "[y/N]")
}

func TestLearn_NonTTYWithoutYesErrorsBeforeScanning(t *testing.T) {
	svc := &fakeLearnService{plan: samplePlan()}
	_, err := run(t, svc, false, "y\n")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "-yes")
	assert.Zero(t, svc.planCalls)
	assert.Zero(t, svc.applyCalls)
}

func TestLearn_NothingToLearn(t *testing.T) {
	svc := &fakeLearnService{plan: &learnsvc.Plan{RecordsScanned: 3}}
	out, err := run(t, svc, true, "")
	require.NoError(t, err)
	assert.Contains(t, out, "No manual category corrections")
	assert.Zero(t, svc.applyCalls)
}

func TestLearn_Errors(t *testing.T) {
	svc := &fakeLearnService{plan: samplePlan()}
	_, err := run(t, svc, true, "", "-bogus")
	assert.Error(t, err)
	_, err = run(t, svc, true, "", "extra")
	assert.ErrorContains(t, err, "unexpected arguments")
	_, err = run(t, svc, true, "", "-days", "0")
	assert.ErrorContains(t, err, "-days")

	svc = &fakeLearnService{planErr: errors.New("monarch down")}
	_, err = run(t, svc, true, "", "-yes")
	assert.ErrorContains(t, err, "monarch down")

	svc = &fakeLearnService{plan: samplePlan(), applyErr: errors.New("disk full")}
	_, err = run(t, svc, true, "", "-yes")
	assert.ErrorContains(t, err, "disk full")
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read fail") }

func TestLearn_ConfirmReadError(t *testing.T) {
	var out bytes.Buffer
	svc := &fakeLearnService{plan: samplePlan()}
	err := RunLearnCommand(context.Background(), LearnDeps{Service: svc, IsTerminal: func(io.Reader) bool { return true }}, nil, errReader{}, &out)
	assert.ErrorContains(t, err, "read confirmation")
	assert.Zero(t, svc.applyCalls)
}

func TestLearnStdinIsTerminal(t *testing.T) {
	assert.False(t, learnStdinIsTerminal(strings.NewReader("x")))
	f, err := os.CreateTemp(t.TempDir(), "x")
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	assert.False(t, learnStdinIsTerminal(f))
	assert.Equal(t, "n", displayOr("", "n"))
}

func TestLearn_DefaultTerminalCheckRejectsPipe(t *testing.T) {
	svc := &fakeLearnService{plan: samplePlan()}
	var out bytes.Buffer
	err := RunLearnCommand(context.Background(), LearnDeps{Service: svc}, nil, strings.NewReader("y\n"), &out)
	assert.Error(t, err)
}

func TestLearn_JSONOutput(t *testing.T) {
	t.Run("dry-run emits JSON without calling Apply", func(t *testing.T) {
		svc := &fakeLearnService{plan: samplePlan()}
		raw, err := run(t, svc, false, "", "-dry-run", "-json", "-days", "7", "-provider", "walmart")
		require.NoError(t, err)
		assert.Zero(t, svc.applyCalls)

		var payload LearnJSONOutput
		require.NoError(t, json.Unmarshal([]byte(raw), &payload))
		assert.True(t, payload.OK)
		assert.Equal(t, "learn", payload.Command)
		assert.True(t, payload.DryRun)
		assert.Equal(t, 7, payload.Days)
		assert.Equal(t, "walmart", payload.Provider)
		assert.Equal(t, 5, payload.Summary.RecordsScanned)
		assert.Equal(t, 1, payload.Summary.Proposals)
		assert.Equal(t, 3, payload.Summary.Skipped)
		assert.Equal(t, 0, payload.Summary.Applied)
		assert.Equal(t, 2, payload.Summary.SkipCounts[string(learn.SkipPending)])
		require.Len(t, payload.Proposals, 1)
		assert.Equal(t, "Dog Food", payload.Proposals[0].ItemName)
		require.Len(t, payload.Skips, 3)
	})

	t.Run("yes applies and emits JSON summary", func(t *testing.T) {
		svc := &fakeLearnService{plan: samplePlan(), applyRes: learnsvc.ApplyResult{Written: 1, Preserved: 2}}
		raw, err := run(t, svc, false, "", "-yes", "-json")
		require.NoError(t, err)
		assert.Equal(t, 1, svc.applyCalls)

		var payload LearnJSONOutput
		require.NoError(t, json.Unmarshal([]byte(raw), &payload))
		assert.True(t, payload.OK)
		assert.False(t, payload.DryRun)
		assert.Equal(t, 1, payload.Summary.Applied)
		assert.Equal(t, 2, payload.Summary.Preserved)
	})

	t.Run("zero proposals with -yes emits valid empty JSON", func(t *testing.T) {
		svc := &fakeLearnService{plan: &learnsvc.Plan{RecordsScanned: 4}}
		raw, err := run(t, svc, false, "", "-yes", "-json")
		require.NoError(t, err)
		assert.Zero(t, svc.applyCalls)

		var payload LearnJSONOutput
		require.NoError(t, json.Unmarshal([]byte(raw), &payload))
		assert.True(t, payload.OK)
		assert.Equal(t, 4, payload.Summary.RecordsScanned)
		assert.Empty(t, payload.Proposals)
		assert.Empty(t, payload.Skips)
	})

	t.Run("rejects -json without -yes or -dry-run even on TTY", func(t *testing.T) {
		svc := &fakeLearnService{plan: samplePlan()}
		_, err := run(t, svc, true, "", "-json")
		require.Error(t, err)
		assert.True(t, isUsageError(err))
		assert.Contains(t, err.Error(), "cannot prompt interactively")
		assert.Zero(t, svc.planCalls)
	})

	t.Run("partial apply failure preserves written and preserved counts in error payload", func(t *testing.T) {
		svc := &fakeLearnService{
			plan:     samplePlan(),
			applyRes: learnsvc.ApplyResult{Written: 2, Preserved: 1},
			applyErr: errors.New("sqlite busy"),
		}
		raw, err := run(t, svc, false, "", "-yes", "-json")
		require.Error(t, err)
		assert.Empty(t, raw)

		payload := buildLearnErrorJSONOutput(LearnFlags{Yes: true, JSON: true, Days: 30}, err, fixedTestTime())
		assert.False(t, payload.OK)
		assert.Equal(t, 2, payload.Summary.Applied)
		assert.Equal(t, 1, payload.Summary.Preserved)
		assert.Equal(t, 1, payload.Summary.Proposals)
		require.NotNil(t, payload.Error)
		assert.Contains(t, payload.Error.Message, "sqlite busy")
	})
}
