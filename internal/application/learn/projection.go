package learn

import (
	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	appstatus "github.com/eshaffer321/itemize/internal/application/status"
)

// Projection holds the shared structured output for a learn plan and optional apply.
type Projection struct {
	Summary   Summary
	Proposals []ProjectedProposal
	Skips     []ProjectedSkip
}

// Project converts a learn plan and apply result into the shared structured
// payload used by both CLI JSON output and HTTP API responses, sanitizing skip
// details so upstream error messages cannot leak secrets or home paths.
func Project(plan *Plan, applyRes ApplyResult) Projection {
	proposals := make([]ProjectedProposal, 0)
	skips := make([]ProjectedSkip, 0)
	skipCounts := make(map[string]int)
	recordsScanned := 0

	if plan != nil {
		recordsScanned = plan.RecordsScanned
		proposals = make([]ProjectedProposal, 0, len(plan.Proposals))
		for _, p := range plan.Proposals {
			proposals = append(proposals, ProjectedProposal{
				ItemName:        p.ItemName,
				CacheKey:        p.CacheKey,
				OldCategoryID:   p.OldCategoryID,
				OldCategoryName: p.OldCategoryName,
				NewCategoryID:   p.NewCategoryID,
				NewCategoryName: p.NewCategoryName,
				OrderID:         p.OrderID,
				Provider:        p.Provider,
				ProcessedAt:     appstatus.FormatRFC3339UTC(p.ProcessedAt),
			})
		}
		skips = make([]ProjectedSkip, 0, len(plan.Skips))
		for _, s := range plan.Skips {
			reason := string(s.Reason)
			skipCounts[reason]++
			skips = append(skips, ProjectedSkip{
				OrderID:  s.OrderID,
				Provider: s.Provider,
				ItemName: s.ItemName,
				Reason:   reason,
				Detail:   httpsec.SanitizeDiagnosticText(s.Detail),
			})
		}
	}

	return Projection{
		Summary: Summary{
			RecordsScanned: recordsScanned,
			Proposals:      len(proposals),
			Skipped:        len(skips),
			Applied:        applyRes.Written,
			Preserved:      applyRes.Preserved,
			SkipCounts:     skipCounts,
		},
		Proposals: proposals,
		Skips:     skips,
	}
}
