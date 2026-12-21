package handlers

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// MatchCandidate describes one Monarch transaction evaluated when an order did not match.
type MatchCandidate struct {
	ID         string  `json:"id"`
	Date       string  `json:"date"`
	Amount     float64 `json:"amount"`
	AmountDiff float64 `json:"amount_diff"`
	DateDiff   float64 `json:"date_diff_days"`
	Used       bool    `json:"used"`
	HasSplits  bool    `json:"has_splits"`
	Reason     string  `json:"reason"`
}

// MatchDiagnostics captures why an order failed to match any Monarch transaction.
type MatchDiagnostics struct {
	OrderID        string           `json:"order_id"`
	OrderDate      string           `json:"order_date"`
	ExpectedAmount float64          `json:"expected_amount"`
	CandidateCount int              `json:"candidate_count"`
	Candidates     []MatchCandidate `json:"candidates"`
}

// BuildMatchDiagnostics serializes candidate comparison metadata for an unmatched order.
func BuildMatchDiagnostics(
	orderID string,
	orderDate time.Time,
	expectedAmount float64,
	txns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
) string {
	const dateTolerance = 5.0
	const amountTolerance = 0.01

	dateStr := ""
	if !orderDate.IsZero() {
		dateStr = orderDate.Format("2006-01-02")
	}

	diagnostics := MatchDiagnostics{
		OrderID:        orderID,
		OrderDate:      dateStr,
		ExpectedAmount: expectedAmount,
		CandidateCount: len(txns),
		Candidates:     make([]MatchCandidate, 0, len(txns)),
	}

	for _, tx := range txns {
		if tx == nil {
			continue
		}
		dateDiff := math.Abs(tx.Date.Time.Sub(orderDate).Hours() / 24)
		amountDiff := math.Abs(math.Abs(tx.Amount) - math.Abs(expectedAmount))
		used := usedTxnIDs != nil && usedTxnIDs[tx.ID]
		candidate := MatchCandidate{
			ID:         tx.ID,
			Date:       tx.Date.Format("2006-01-02"),
			Amount:     tx.Amount,
			AmountDiff: amountDiff,
			DateDiff:   dateDiff,
			Used:       used,
			HasSplits:  tx.HasSplits,
			Reason:     "candidate",
		}
		switch {
		case candidate.Used:
			candidate.Reason = "already_used"
		case (tx.Amount > 0 && expectedAmount > 0) || (tx.Amount < 0 && expectedAmount < 0):
			candidate.Reason = "wrong_sign"
		case dateDiff > dateTolerance:
			candidate.Reason = "date_out_of_range"
		case amountDiff > amountTolerance:
			candidate.Reason = "amount_mismatch"
		}
		diagnostics.Candidates = append(diagnostics.Candidates, candidate)
	}

	data, err := json.Marshal(diagnostics)
	if err != nil {
		return ""
	}
	return string(data)
}

// SummarizeMatchDiagnostics turns stored MatchDiagnostics JSON into a short
// human-readable explanation suitable for CLI tables and summaries.
func SummarizeMatchDiagnostics(rawJSON string) string {
	if strings.TrimSpace(rawJSON) == "" {
		return ""
	}
	var diag MatchDiagnostics
	if err := json.Unmarshal([]byte(rawJSON), &diag); err != nil {
		return ""
	}
	if diag.CandidateCount == 0 || len(diag.Candidates) == 0 {
		return "0 retailer txns in Monarch window"
	}

	// Prefer unused, right-sign candidates within date tolerance first; otherwise pick lowest combined score.
	var best *MatchCandidate
	bestScore := math.MaxFloat64
	for i := range diag.Candidates {
		c := &diag.Candidates[i]
		if c.Reason == "wrong_sign" {
			continue
		}
		penalty := 0.0
		if c.Used {
			penalty += 1000
		}
		if c.DateDiff > 5.0 {
			penalty += 100 + c.DateDiff*5
		}
		score := penalty + c.AmountDiff + c.DateDiff*0.25
		if score < bestScore {
			bestScore = score
			best = c
		}
	}
	if best == nil {
		return fmt.Sprintf("%d retailer txns (none matching)", len(diag.Candidates))
	}

	amtStr := formatDiagAmount(best.Amount)
	switch best.Reason {
	case "already_used":
		return fmt.Sprintf("closest %s on %s (claimed by another order)", amtStr, best.Date)
	case "date_out_of_range":
		days := int(math.Round(best.DateDiff))
		if best.AmountDiff <= 0.01 {
			return fmt.Sprintf("closest %s on %s (%dd apart, >5d window)", amtStr, best.Date, days)
		}
		return fmt.Sprintf("closest %s on %s (%dd apart, off by $%.2f)", amtStr, best.Date, days, best.AmountDiff)
	default:
		return fmt.Sprintf("closest %s on %s (off by $%.2f)", amtStr, best.Date, best.AmountDiff)
	}
}

func formatDiagAmount(amount float64) string {
	if amount < 0 {
		return fmt.Sprintf("-$%.2f", -amount)
	}
	return fmt.Sprintf("+$%.2f", amount)
}
