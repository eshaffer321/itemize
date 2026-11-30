package clients

import (
	"testing"

	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewMonarchOnly_DoesNotRequireLLMKey(t *testing.T) {
	clearLLMEnv(t)
	t.Setenv("MONARCH_COOKIE", "")

	_, err := NewMonarchOnly(&config.Config{}, discardLogger())
	assert.Error(t, err, "missing MONARCH_COOKIE fails")

	client, err := NewMonarchOnly(&config.Config{
		Monarch: config.MonarchConfig{Cookie: "sessionid=abc; csrftoken=xyz"},
	}, discardLogger())
	require.NoError(t, err)
	assert.NotNil(t, client)
}

func TestCompileRules_ExportedHelper(t *testing.T) {
	rules, err := CompileRules([]config.CategorizationRule{
		{Contains: "dog food", Category: "Pets"},
	})
	require.NoError(t, err)
	require.Len(t, rules, 1)
	cat, ok := categorizer.FindRule(rules, categorizer.Item{Name: "Kirkland Dog Food"})
	assert.True(t, ok)
	assert.Equal(t, "pets", cat)
}

func TestEligibleCategories(t *testing.T) {
	cats := []*monarch.TransactionCategory{
		nil,
		{ID: "dis", Name: "Old", IsDisabled: true},
		{ID: "inc", Name: "Paycheck", Group: &monarch.CategoryGroup{Type: "income", Name: "Income"}},
		{ID: "xfr", Name: "Transfer", Group: &monarch.CategoryGroup{Type: "transfer", Name: "Transfers"}},
		{ID: "exc", Name: "Uncategorized", Group: &monarch.CategoryGroup{Type: "expense", Name: "Other"}},
		{ID: "groc", Name: "Groceries", Group: &monarch.CategoryGroup{Type: "expense", Name: " Food "}},
	}
	got := EligibleCategories(cats, []string{"  uncategorized "})
	assert.Equal(t, []categorizer.Category{
		{ID: "groc", Name: "Groceries", GroupName: "Food"},
	}, got)
}
