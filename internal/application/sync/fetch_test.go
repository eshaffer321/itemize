package sync

import (
	"testing"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFilterMonarchCategories(t *testing.T) {
	categories := []*monarch.TransactionCategory{
		nil,
		{
			ID:    "cat_groc",
			Name:  "Groceries",
			Group: &monarch.CategoryGroup{Name: "Food & Dining", Type: "expense"},
		},
		{
			ID:         "cat_disabled",
			Name:       "Old Budget",
			IsDisabled: true,
			Group:      &monarch.CategoryGroup{Name: "Other", Type: "expense"},
		},
		{
			ID:    "cat_income",
			Name:  "Paychecks",
			Group: &monarch.CategoryGroup{Name: "Income", Type: "income"},
		},
		{
			ID:    "cat_transfer",
			Name:  "Credit Card Payment",
			Group: &monarch.CategoryGroup{Name: "Transfers", Type: "transfer"},
		},
		{
			ID:    "cat_temp",
			Name:  "[TEMP] Amazon",
			Group: &monarch.CategoryGroup{Name: "Shopping", Type: "expense"},
		},
		{
			ID:   "cat_no_group",
			Name: "Pets",
		},
	}

	got := FilterMonarchCategories(categories, []string{"  [temp] amazon  "})

	require.Len(t, got, 2)
	assert.Equal(t, "cat_groc", got[0].ID)
	assert.Equal(t, "Groceries", got[0].Name)
	assert.Equal(t, "Food & Dining", got[0].GroupName)

	assert.Equal(t, "cat_no_group", got[1].ID)
	assert.Equal(t, "Pets", got[1].Name)
	assert.Equal(t, "", got[1].GroupName)
}
