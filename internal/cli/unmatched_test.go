package cli

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunUnmatchedCommand_ListDismissAndClear(t *testing.T) {
	repo := storage.NewMockRepository()
	now := time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)

	require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:              "WMT-200",
		Provider:             "walmart",
		OrderDate:            now.AddDate(0, 0, -20),
		OrderTotal:           84.19,
		ItemsSummary:         "Milk, Bread (+2 more)",
		Reason:               "no matching transaction found",
		MatchDiagnosticsJSON: `{"order_id":"WMT-200","expected_amount":84.19,"candidate_count":1,"candidates":[{"id":"tx1","date":"2026-11-13","amount":-86.19,"amount_diff":2.00,"date_diff_days":1,"reason":"amount_mismatch"}]}`,
		FirstSeenAt:          now.AddDate(0, 0, -18),
		LastSeenAt:           now.AddDate(0, 0, -6),
	}))
	require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:      "AMZ-WIFE-8",
		Provider:     "amazon",
		Account:      "wife",
		OrderDate:    now.AddDate(0, 0, -8),
		OrderTotal:   31.40,
		ItemsSummary: "Kindle Case",
		Reason:       "no matching transaction found",
		FirstSeenAt:  now.AddDate(0, 0, -7),
		LastSeenAt:   now,
	}))
	require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:      "TGT-FRESH-2",
		Provider:     "target",
		Account:      "default",
		OrderDate:    now.AddDate(0, 0, -2),
		OrderTotal:   19.99,
		ItemsSummary: "Dish Soap",
		Reason:       "payment pending",
		FirstSeenAt:  now,
		LastSeenAt:   now,
	}))

	// 1. Default `itemize unmatched` lists all open entries with age status & retry commands.
	var out bytes.Buffer
	require.NoError(t, runUnmatchedCommandAt(repo, nil, &out, now))
	got := out.String()
	assert.Contains(t, got, "WMT-200")
	assert.Contains(t, got, "AMZ-WIFE-8")
	assert.Contains(t, got, "TGT-FRESH-2")
	assert.Contains(t, got, "stale (20d)")
	assert.Contains(t, got, "pending (2d)")
	assert.Contains(t, got, "off by $2.00")
	assert.Contains(t, got, "itemize walmart -days 22")
	assert.Contains(t, got, "itemize amazon -account wife -days 10")

	// 2. `-stale` hides fresh <=5d entries; `-provider amazon:wife` scopes to exact target.
	out.Reset()
	require.NoError(t, runUnmatchedCommandAt(repo, []string{"list", "-stale"}, &out, now))
	assert.Contains(t, out.String(), "WMT-200")
	assert.Contains(t, out.String(), "AMZ-WIFE-8")
	assert.NotContains(t, out.String(), "TGT-FRESH-2")

	out.Reset()
	require.NoError(t, runUnmatchedCommandAt(repo, []string{"list", "-provider", "amazon:wife"}, &out, now))
	assert.Contains(t, out.String(), "AMZ-WIFE-8")
	assert.NotContains(t, out.String(), "WMT-200")

	// 3. `dismiss <order-id> -reason "..."` (flags after positional arg!) marks dismissed.
	out.Reset()
	require.NoError(t, runUnmatchedCommandAt(repo, []string{"dismiss", "AMZ-WIFE-8", "-reason", "Apple Card"}, &out, now))
	assert.Contains(t, out.String(), "Dismissed unmatched order AMZ-WIFE-8")

	// Default list omits dismissed; `-all` shows it with dismissed reason.
	out.Reset()
	require.NoError(t, runUnmatchedCommandAt(repo, []string{"list"}, &out, now))
	assert.NotContains(t, out.String(), "AMZ-WIFE-8")

	out.Reset()
	require.NoError(t, runUnmatchedCommandAt(repo, []string{"list", "-all"}, &out, now))
	assert.Contains(t, out.String(), "AMZ-WIFE-8")
	assert.Contains(t, out.String(), "dismissed")
	assert.Contains(t, out.String(), "Apple Card")

	// 4. `clear -older-than 15d` bulk-dismisses only WMT-200 (leaves TGT-FRESH-2 open).
	out.Reset()
	require.NoError(t, runUnmatchedCommandAt(repo, []string{"clear", "-older-than", "15d"}, &out, now))
	assert.Contains(t, out.String(), "Dismissed 1 unmatched order(s)")

	remaining, err := repo.ListUnmatchedOrders(storage.UnmatchedFilter{State: storage.UnmatchedStateOpen})
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	assert.Equal(t, "TGT-FRESH-2", remaining[0].OrderID)

	// 5. Help, empty list, and error validation paths.
	out.Reset()
	require.NoError(t, RunUnmatchedCommand(repo, []string{"-h"}, &out))
	assert.Contains(t, out.String(), "Usage:")

	out.Reset()
	require.NoError(t, RunUnmatchedCommand(repo, []string{"help"}, &out))
	assert.Contains(t, out.String(), "Examples:")

	out.Reset()
	require.NoError(t, runUnmatchedCommandAt(repo, []string{"list", "-stale"}, &out, now))
	assert.Contains(t, out.String(), "No stale unmatched orders found.")

	require.Error(t, RunUnmatchedCommand(repo, []string{"unknown"}, &out))
	require.Error(t, RunUnmatchedCommand(repo, []string{"dismiss"}, &out))
	require.Error(t, RunUnmatchedCommand(repo, []string{"dismiss", "NO-SUCH-ID"}, &out))
	require.Error(t, RunUnmatchedCommand(repo, []string{"clear", "-older-than", "bad"}, &out))
	require.Error(t, RunUnmatchedCommand(repo, []string{"list", "-provider", "invalid"}, &out))
}

func TestRouter_DispatchesUnmatchedCommand(t *testing.T) {
	var capturedArgs []string
	r := newTestRouter(t, RouterDeps{
		RunUnmatched: func(_ *config.Config, args []string, out io.Writer) error {
			capturedArgs = append([]string(nil), args...)
			_, _ = io.WriteString(out, "unmatched ok\n")
			return nil
		},
	})

	var stdout, stderr bytes.Buffer
	code := r.Run(context.Background(), []string{"unmatched", "-stale"}, strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, 0, code)
	assert.Equal(t, []string{"-stale"}, capturedArgs)
	assert.Equal(t, "unmatched ok\n", stdout.String())
	assert.Empty(t, stderr.String())
}
