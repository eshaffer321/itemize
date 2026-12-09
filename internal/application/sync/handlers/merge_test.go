package handlers

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMergeNote(t *testing.T) {
	assert.Equal(t, "Multi-delivery order (3 charges: $50.00, $30.25, $0.01)", MergeNote([]float64{-50, 30.25, -0.01}))
}

func TestMergeNoteCharges(t *testing.T) {
	charges, ok := mergeNoteCharges(MergeNote([]float64{75.6, 0.01}))
	assert.True(t, ok)
	assert.Equal(t, []float64{75.6, 0.01}, charges)

	for _, note := range []string{
		"",
		"Groceries: Milk",
		"Multi-delivery order (3 charges: $50.00, $30.00)",          // count doesn't match
		"Multi-delivery order (2 charges: $50.00, $30.00) edited",   // the user changed it
		"Multi-delivery order (2 charges: $50.00, 30.00)",           // not the merge format
		"Multi-delivery order (2 charges: $50.00, $30.001)",         // not the merge format
		"Multi-delivery order (1 charges: $50.00)\nGroceries: Milk", // overwritten by a split
	} {
		_, ok := mergeNoteCharges(note)
		assert.False(t, ok, note)
	}
}
