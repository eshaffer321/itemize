package clients

import (
	"log/slog"
	"strings"

	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// NewMonarchOnly builds just the Monarch client (no LLM key required), for
// commands such as `itemize learn` that never call a categorizer backend.
func NewMonarchOnly(cfg *config.Config, logger *slog.Logger) (*monarch.Client, error) {
	return NewMonarchClient(cfg, logger)
}

// CompileRules compiles the configured categorization rules.
func CompileRules(cfgRules []config.CategorizationRule) ([]categorizer.Rule, error) {
	return CompileCategorizerRules(cfgRules)
}

// EligibleCategories filters Monarch categories down to active, non-excluded
// expense categories (dropping income/transfer groups) suitable for retail item
// categorization. Same rules the sync orchestrator applies.
func EligibleCategories(categories []*monarch.TransactionCategory, excluded []string) []categorizer.Category {
	excludeSet := make(map[string]struct{}, len(excluded))
	for _, name := range excluded {
		if key := strings.ToLower(strings.TrimSpace(name)); key != "" {
			excludeSet[key] = struct{}{}
		}
	}

	result := make([]categorizer.Category, 0, len(categories))
	for _, cat := range categories {
		if cat == nil || cat.IsDisabled {
			continue
		}
		var groupName string
		if cat.Group != nil {
			groupType := strings.ToLower(strings.TrimSpace(cat.Group.Type))
			if groupType == "income" || groupType == "transfer" {
				continue
			}
			groupName = strings.TrimSpace(cat.Group.Name)
		}
		if _, isExcluded := excludeSet[strings.ToLower(strings.TrimSpace(cat.Name))]; isExcluded {
			continue
		}
		result = append(result, categorizer.Category{ID: cat.ID, Name: cat.Name, GroupName: groupName})
	}
	return result
}
