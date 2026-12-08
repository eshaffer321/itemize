package handlers

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPartialChargesSkipReason(t *testing.T) {
	reason := FormatPartialChargesSkipReason(1, 2)
	assert.Equal(t, "1 of 2 charges in Monarch; waiting for the rest", reason)
	assert.True(t, IsPartialChargesSkipReason(reason))
	assert.True(t, IsPartialChargesSkipReason(reason+" (6d old)"))
	assert.True(t, IsPartialChargesSkipReason("  2 of 3 charges in Monarch; waiting for the rest  "))

	assert.False(t, IsPartialChargesSkipReason("0 of 2 charges in Monarch; waiting for the rest"))
	assert.False(t, IsPartialChargesSkipReason("2 of 2 charges in Monarch; waiting for the rest"))
	assert.False(t, IsPartialChargesSkipReason("3 of 2 charges in Monarch; waiting for the rest"))
	assert.False(t, IsPartialChargesSkipReason("+1 of +2 charges in Monarch; waiting for the rest"))
	assert.False(t, IsPartialChargesSkipReason("-1 of 2 charges in Monarch; waiting for the rest"))
	assert.False(t, IsPartialChargesSkipReason("a of b charges in Monarch; waiting for the rest"))
	assert.False(t, IsPartialChargesSkipReason("1 of 2 charges in Monarch; waiting for the rest; unexpected error"))
	assert.False(t, IsPartialChargesSkipReason("1 of 2 charges in Monarch; waiting for the rest (0d old)"))
	assert.False(t, IsPartialChargesSkipReason("not yet charged"))
	assert.False(t, IsPartialChargesSkipReason(""))
}
