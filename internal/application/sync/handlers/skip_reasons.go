package handlers

import (
	"fmt"
	"strconv"
	"strings"
)

// Waiting skip reasons shared across provider handlers and sync classification.
// These are not errors: the order remains eligible on later syncs once charges
// are billed and posted in Monarch.
const (
	SkipReasonNotCharged      = "not yet charged"
	SkipReasonAwaitingPosting = "waiting for all charges to post before merging"
	SkipReasonRefundNotPosted = "no matching refund transaction found"

	partialChargesSuffix = " charges in Monarch; waiting for the rest"
)

// SkipReasonAlreadySplit marks an order whose matched Monarch transaction
// already carries splits. Unlike the waiting reasons above it is permanent:
// itemize never overwrites existing splits, not even with -force.
const SkipReasonAlreadySplit = "transaction already has splits"

// SkipReasonGiftCardOnly marks an order paid entirely with gift cards or points,
// so no bank transaction will ever exist to match in Monarch.
const SkipReasonGiftCardOnly = "paid entirely with gift cards/points"

// SkipReasonTransactionsUnavailable marks an order whose payment transactions
// could not be fetched from the retailer. Unlike the waiting reasons above it
// is an order-level fetch error, never recorded as pending or unmatched.
const SkipReasonTransactionsUnavailable = "transactions unavailable"

// FormatPartialChargesSkipReason describes a multi-charge order where some,
// but not all, reported charges were matched in Monarch.
func FormatPartialChargesSkipReason(found, expected int) string {
	return fmt.Sprintf("%d of %d%s", found, expected, partialChargesSuffix)
}

// IsPartialChargesSkipReason reports whether reason was produced by
// FormatPartialChargesSkipReason (optionally followed by an age suffix such as
// " (6d old)").
func IsPartialChargesSkipReason(reason string) bool {
	r := strings.TrimSpace(reason)
	prefix, rest, ok := strings.Cut(r, partialChargesSuffix)
	if !ok {
		return false
	}
	if !isEmptyOrAgeSuffix(rest) {
		return false
	}
	foundStr, expectedStr, ok := strings.Cut(prefix, " of ")
	if !ok {
		return false
	}
	found, ok1 := parsePositiveDigits(foundStr)
	expected, ok2 := parsePositiveDigits(expectedStr)
	return ok1 && ok2 && expected > found
}

func isEmptyOrAgeSuffix(rest string) bool {
	if rest == "" {
		return true
	}
	inner, ok := strings.CutPrefix(rest, " (")
	if !ok {
		return false
	}
	daysStr, ok := strings.CutSuffix(inner, "d old)")
	if !ok {
		return false
	}
	_, ok = parsePositiveDigits(daysStr)
	return ok
}

func parsePositiveDigits(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	return n, err == nil && n > 0
}

// awaitingPosting reports whether res skips the order until a charge posts.
func awaitingPosting(res *ProcessResult) bool {
	return res != nil && res.Skipped && res.SkipReason == SkipReasonAwaitingPosting
}
