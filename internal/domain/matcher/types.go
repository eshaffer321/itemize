package matcher

import (
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// epsilon absorbs IEEE-754 float64 representation error at amount-tolerance
// boundaries (for example, math.Abs(103.28-103.27) == 0.010000000000005116 > 0.01).
const epsilon = 0.0000001

// Config holds matcher configuration
type Config struct {
	AmountTolerance float64 // Default: 0.01 (1 cent)
	DateTolerance   int     // Days tolerance (default: 5)
}

// DefaultConfig returns sensible defaults
func DefaultConfig() Config {
	return Config{
		AmountTolerance: 0.01,
		DateTolerance:   5,
	}
}

// MatchResult contains match information
type MatchResult struct {
	Transaction *monarch.Transaction
	DateDiff    float64 // Days difference
	AmountDiff  float64 // Absolute amount difference
}
