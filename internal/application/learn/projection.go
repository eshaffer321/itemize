package learn

import (
	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	appstatus "github.com/eshaffer321/itemize/internal/application/status"
)

// ProjectedProposal is the serialized item-to-category mapping shared by
// `itemize learn -json` and `POST /api/learn`.
type ProjectedProposal struct {
	ItemName        string `json:"item_name"`
	CacheKey        string `json:"cache_key"`
	OldCategoryID   string `json:"old_category_id,omitempty"`
	OldCategoryName string `json:"old_category_name,omitempty"`
	NewCategoryID   string `json:"new_category_id"`
	NewCategoryName string `json:"new_category_name,omitempty"`
	OrderID         string `json:"order_id"`
	Provider        string `json:"provider"`
	ProcessedAt     string `json:"processed_at,omitempty"`
}

// ProjectedSkip is the serialized skipped item/order entry shared by
// `itemize learn -json` and `POST /api/learn`.
type ProjectedSkip struct {
	OrderID  string `json:"order_id"`
	Provider string `json:"provider,omitempty"`
	ItemName string `json:"item_name,omitempty"`
	Reason   string `json:"reason"`
	Detail   string `json:"detail,omitempty"`
}

// Summary aggregates scan, proposal, skip, and apply counts for structured
// learn output.
type Summary struct {
	RecordsScanned int            `json:"records_scanned"`
	Proposals      int            `json:"proposals"`
	Skipped        int            `json:"skipped"`
	Applied        int            `json:"applied"`
	Preserved      int            `json:"preserved"`
	SkipCounts     map[string]int `json:"skip_counts"`
}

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
