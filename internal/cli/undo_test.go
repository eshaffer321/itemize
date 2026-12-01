package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	undosvc "github.com/eshaffer321/itemize/internal/application/undo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeUndoService struct {
	plan    *undosvc.Plan
	planErr error
	res     *undosvc.ApplyResult
	applyEr error

	planCalls  int
	applyCalls int
	lastOpts   undosvc.Options
}

func (f *fakeUndoService) Plan(_ context.Context, opts undosvc.Options) (*undosvc.Plan, error) {
	f.planCalls++
	f.lastOpts = opts
	if f.planErr != nil {
		return nil, f.planErr
	}
	return f.plan, nil
}

func (f *fakeUndoService) Apply(_ context.Context, _ *undosvc.Plan) (*undosvc.ApplyResult, error) {
	f.applyCalls++
	if f.applyEr != nil {
		return nil, f.applyEr
	}
	return f.res, nil
}

func TestParseUndoArgs(t *testing.T) {
	t.Run("accepts order ID before and after flags", func(t *testing.T) {
		p1, err := parseUndoArgs([]string{"ORD-123", "-dry-run"})
		require.NoError(t, err)
		assert.Equal(t, "ORD-123", p1.orderID)
		assert.True(t, p1.dryRun)

		p2, err := parseUndoArgs([]string{"-dry-run", "-yes", "ORD-123"})
		require.NoError(t, err)
		assert.Equal(t, "ORD-123", p2.orderID)
		assert.True(t, p2.dryRun)
		assert.True(t, p2.yes)
	})

	t.Run("accepts -last and -provider forms", func(t *testing.T) {
		p1, err := parseUndoArgs([]string{"-last", "-provider", "walmart", "-dry-run"})
		require.NoError(t, err)
		assert.True(t, p1.last)
		assert.Equal(t, "walmart", p1.provider)
		assert.True(t, p1.dryRun)

		p2, err := parseUndoArgs([]string{"-last", "-provider=costco", "-yes"})
		require.NoError(t, err)
		assert.True(t, p2.last)
		assert.Equal(t, "costco", p2.provider)
		assert.True(t, p2.yes)
	})

	t.Run("help flag sets help", func(t *testing.T) {
		for _, flag := range []string{"-h", "--help"} {
			p, err := parseUndoArgs([]string{flag})
			require.NoError(t, err)
			assert.True(t, p.help)
		}
	})

	t.Run("validation errors", func(t *testing.T) {
		cases := [][]string{
			{},
			{"ORD-1", "-last"},
			{"-provider", "walmart", "ORD-1"},
			{"-last", "-provider"},
			{"-last", "-provider="},
			{"-unknown"},
			{"ORD-1", "ORD-2"},
		}
		for _, args := range cases {
			_, err := parseUndoArgs(args)
			assert.Error(t, err, "args=%v", args)
		}
	})
}

func TestRunUndoCommand(t *testing.T) {
	ctx := context.Background()
	samplePlan := &undosvc.Plan{
		OrderID:    "ORD-123",
		Provider:   "walmart",
		Status:     "success",
		OrderDate:  time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC),
		OrderTotal: 55.00,
		Actions: []undosvc.TransactionAction{
			{
				Kind:                undosvc.ActionRestore,
				Role:                "matched",
				TransactionID:       "TXN-1",
				TargetTransactionID: "TXN-1",
				MerchantName:        "WALMART",
				Amount:              -55.00,
				Date:                "2026-11-20",
				NeedUnsplit:         true,
				Changes: []undosvc.FieldChange{
					{Field: "Splits", Before: "2 split(s)", After: "unsplit"},
					{Field: "Category", Before: "(split)", After: "Uncategorized"},
				},
			},
		},
		Warnings: []string{"sample warning"},
	}

	t.Run("help prints usage without calling service", func(t *testing.T) {
		svc := &fakeUndoService{}
		var out bytes.Buffer
		err := RunUndoCommand(ctx, UndoDeps{Service: svc}, []string{"-h"}, nil, &out)
		require.NoError(t, err)
		assert.Equal(t, 0, svc.planCalls)
		assert.Contains(t, out.String(), "Usage:")
		assert.Contains(t, out.String(), "itemize undo <order-id>")
	})

	t.Run("non-TTY without -yes or -dry-run fails fast before Plan", func(t *testing.T) {
		svc := &fakeUndoService{plan: samplePlan}
		var out bytes.Buffer
		err := RunUndoCommand(ctx, UndoDeps{
			Service:    svc,
			IsTerminal: func(io.Reader) bool { return false },
		}, []string{"ORD-123"}, strings.NewReader(""), &out)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "stdin is not a terminal")
		assert.Equal(t, 0, svc.planCalls)
	})

	t.Run("dry-run previews plan without calling Apply", func(t *testing.T) {
		svc := &fakeUndoService{plan: samplePlan}
		var out bytes.Buffer
		err := RunUndoCommand(ctx, UndoDeps{
			Service:    svc,
			IsTerminal: func(io.Reader) bool { return false },
		}, []string{"ORD-123", "-dry-run"}, strings.NewReader(""), &out)
		require.NoError(t, err)
		assert.Equal(t, 1, svc.planCalls)
		assert.Equal(t, 0, svc.applyCalls)
		assert.Contains(t, out.String(), "ORD-123")
		assert.Contains(t, out.String(), "Splits:")
		assert.Contains(t, out.String(), "sample warning")
		assert.Contains(t, out.String(), "Dry run: no Monarch or database changes made.")
	})

	t.Run("-yes applies without prompting", func(t *testing.T) {
		svc := &fakeUndoService{
			plan: samplePlan,
			res: &undosvc.ApplyResult{
				OrderID:              "ORD-123",
				TransactionsRestored: 1,
				TransactionsUnsplit:  1,
				LocalStateReset:      true,
			},
		}
		var out bytes.Buffer
		err := RunUndoCommand(ctx, UndoDeps{
			Service:    svc,
			IsTerminal: func(io.Reader) bool { return false },
		}, []string{"-last", "-provider", "walmart", "-yes"}, strings.NewReader(""), &out)
		require.NoError(t, err)
		assert.Equal(t, 1, svc.planCalls)
		assert.Equal(t, 1, svc.applyCalls)
		assert.True(t, svc.lastOpts.Last)
		assert.Equal(t, "walmart", svc.lastOpts.Provider)
		assert.Contains(t, out.String(), "Reverted order ORD-123: 1 transaction(s) restored (1 unsplit)")
	})

	t.Run("interactive confirmation accepts y/yes and rejects n/empty/EOF", func(t *testing.T) {
		for _, input := range []string{"y\n", "YES\n"} {
			svc := &fakeUndoService{
				plan: samplePlan,
				res:  &undosvc.ApplyResult{OrderID: "ORD-123", TransactionsRestored: 1, LocalStateReset: true},
			}
			var out bytes.Buffer
			err := RunUndoCommand(ctx, UndoDeps{
				Service:    svc,
				IsTerminal: func(io.Reader) bool { return true },
			}, []string{"ORD-123"}, strings.NewReader(input), &out)
			require.NoError(t, err)
			assert.Equal(t, 1, svc.applyCalls, "input=%q", input)
		}

		for _, input := range []string{"n\n", "\n", ""} {
			svc := &fakeUndoService{plan: samplePlan}
			var out bytes.Buffer
			err := RunUndoCommand(ctx, UndoDeps{
				Service:    svc,
				IsTerminal: func(io.Reader) bool { return true },
			}, []string{"ORD-123"}, strings.NewReader(input), &out)
			require.NoError(t, err)
			assert.Equal(t, 0, svc.applyCalls, "input=%q", input)
			assert.Contains(t, out.String(), "Aborted; nothing changed.")
		}
	})

	t.Run("propagates Plan and Apply errors", func(t *testing.T) {
		svcPlanErr := &fakeUndoService{planErr: errors.New("not found")}
		err := RunUndoCommand(ctx, UndoDeps{Service: svcPlanErr}, []string{"ORD-X", "-yes"}, nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")

		svcApplyErr := &fakeUndoService{plan: samplePlan, applyEr: errors.New("monarch error")}
		err = RunUndoCommand(ctx, UndoDeps{Service: svcApplyErr}, []string{"ORD-123", "-yes"}, nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "monarch error")
	})

	t.Run("RunUndoWithConfig fast-fails help and non-TTY without MONARCH_COOKIE", func(t *testing.T) {
		var out bytes.Buffer
		err := RunUndoWithConfig(ctx, nil, nil, []string{"-h"}, nil, &out)
		require.NoError(t, err)
		assert.Contains(t, out.String(), "itemize undo <order-id>")

		err = RunUndoWithConfig(ctx, nil, nil, []string{"ORD-1"}, strings.NewReader(""), &out)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "stdin is not a terminal")
	})
}
