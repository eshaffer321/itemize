// Package owners resolves configured Monarch transaction owner strings
// (display names, full names, emails, user IDs, or "Shared") against a
// Monarch household and manages thread-safe owners.yaml overlay persistence.
package owners

import (
	"errors"
	"fmt"
	"strings"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// Sentinel errors returned by owners resolution and target/mutation helpers so
// CLI and HTTP layers can classify failures via errors.Is.
var (
	ErrInvalidTarget        = errors.New("invalid owner target")
	ErrEmptyOwner           = errors.New("owner is required")
	ErrUnknownOwner         = errors.New("unknown Monarch owner")
	ErrAmbiguousOwner       = errors.New("ambiguous Monarch owner")
	ErrHouseholdUnavailable = errors.New("household members unavailable")
)

// SharedOwnerValue is the canonical config value representing Monarch's
// "Shared" household ownership (ownerUserId: null).
const SharedOwnerValue = "Shared"

// ResolvedOwner represents the resolved Monarch ownership target.
type ResolvedOwner struct {
	Configured bool
	IsShared   bool
	UserID     string
	Label      string
}

// OwnerUserIDPtr returns the pointer representation expected by monarch-go:
//   - nil when no owner is configured (leave existing Monarch owner unchanged)
//   - pointer to "" when Shared is configured (explicit JSON null)
//   - pointer to UserID when a household user is configured
func (r ResolvedOwner) OwnerUserIDPtr() *string {
	if !r.Configured {
		return nil
	}
	if r.IsShared {
		shared := ""
		return &shared
	}
	id := r.UserID
	return &id
}

// Resolve resolves a configured owner value against a Monarch household.
// Empty/whitespace values return ResolvedOwner{Configured: false}, nil.
// "Shared" (case-insensitive) resolves without requiring household members.
func Resolve(configured string, household *monarch.Household) (ResolvedOwner, error) {
	trimmed := strings.TrimSpace(configured)
	if trimmed == "" {
		return ResolvedOwner{}, nil
	}
	if strings.EqualFold(trimmed, SharedOwnerValue) {
		return ResolvedOwner{
			Configured: true,
			IsShared:   true,
			UserID:     "",
			Label:      SharedOwnerValue,
		}, nil
	}

	if household == nil || len(household.Users) == 0 {
		return ResolvedOwner{}, fmt.Errorf("cannot resolve Monarch owner %q: %w", trimmed, ErrHouseholdUnavailable)
	}

	tiers := []struct {
		match func(u *monarch.HouseholdUser) bool
	}{
		{match: func(u *monarch.HouseholdUser) bool { return strings.TrimSpace(u.ID) == trimmed }},
		{match: func(u *monarch.HouseholdUser) bool {
			return strings.TrimSpace(u.Email) != "" && strings.EqualFold(strings.TrimSpace(u.Email), trimmed)
		}},
		{match: func(u *monarch.HouseholdUser) bool {
			return strings.TrimSpace(u.DisplayName) != "" && strings.EqualFold(strings.TrimSpace(u.DisplayName), trimmed)
		}},
		{match: func(u *monarch.HouseholdUser) bool {
			return strings.TrimSpace(u.Name) != "" && strings.EqualFold(strings.TrimSpace(u.Name), trimmed)
		}},
	}

	for _, tier := range tiers {
		var matches []*monarch.HouseholdUser
		for _, u := range household.Users {
			if u == nil || strings.TrimSpace(u.ID) == "" {
				continue
			}
			if tier.match(u) {
				matches = append(matches, u)
			}
		}
		if len(matches) == 1 {
			return ResolvedOwner{
				Configured: true,
				IsShared:   false,
				UserID:     strings.TrimSpace(matches[0].ID),
				Label:      UserLabel(matches[0]),
			}, nil
		}
		if len(matches) > 1 {
			choices := make([]string, 0, len(matches))
			for _, m := range matches {
				choices = append(choices, fmt.Sprintf("%s [%s]", UserLabel(m), strings.TrimSpace(m.ID)))
			}
			return ResolvedOwner{}, fmt.Errorf("%w %q matches multiple household members (%s); use email or user ID instead", ErrAmbiguousOwner, trimmed, strings.Join(choices, ", "))
		}
	}

	return ResolvedOwner{}, fmt.Errorf("%w %q (valid: %s) — run 'itemize owners set' to configure", ErrUnknownOwner, trimmed, FormatValidOwners(household))
}

// UserLabel returns a concise human-readable label for a household user.
func UserLabel(u *monarch.HouseholdUser) string {
	if u == nil {
		return ""
	}
	display := strings.TrimSpace(u.DisplayName)
	name := strings.TrimSpace(u.Name)
	email := strings.TrimSpace(u.Email)

	primary := display
	if primary == "" {
		primary = name
	}
	if primary == "" {
		primary = email
	}
	if primary == "" {
		return strings.TrimSpace(u.ID)
	}
	if email != "" && !strings.EqualFold(primary, email) {
		return fmt.Sprintf("%s (%s)", primary, email)
	}
	return primary
}

// ConfigValueForUser returns the friendliest unambiguous config.yaml value for u
// among all household users.
func ConfigValueForUser(u *monarch.HouseholdUser, all []*monarch.HouseholdUser) string {
	if u == nil {
		return ""
	}
	display := strings.TrimSpace(u.DisplayName)
	if display != "" && !strings.EqualFold(display, SharedOwnerValue) && countDisplayNames(all, display) == 1 {
		return display
	}
	email := strings.TrimSpace(u.Email)
	if email != "" && !strings.EqualFold(email, SharedOwnerValue) && countEmails(all, email) == 1 {
		return email
	}
	return strings.TrimSpace(u.ID)
}

// CanonicalConfigValue returns the canonical value to persist in owners.yaml
// for resolved against hh ("Shared", a unique display name, a unique email, or
// the Monarch user ID).
func CanonicalConfigValue(resolved ResolvedOwner, hh *monarch.Household) string {
	if resolved.IsShared || !resolved.Configured {
		return SharedOwnerValue
	}
	if hh != nil {
		for _, u := range hh.Users {
			if u != nil && strings.TrimSpace(u.ID) == resolved.UserID {
				return ConfigValueForUser(u, hh.Users)
			}
		}
	}
	return resolved.UserID
}

// FormatValidOwners formats all selectable household members plus "Shared".
func FormatValidOwners(h *monarch.Household) string {
	var labels []string
	if h != nil {
		for _, u := range h.Users {
			if lbl := UserLabel(u); lbl != "" {
				labels = append(labels, lbl)
			}
		}
	}
	labels = append(labels, SharedOwnerValue)
	return strings.Join(labels, ", ")
}

func countDisplayNames(users []*monarch.HouseholdUser, target string) int {
	n := 0
	for _, u := range users {
		if u != nil && strings.EqualFold(strings.TrimSpace(u.DisplayName), target) {
			n++
		}
	}
	return n
}

func countEmails(users []*monarch.HouseholdUser, target string) int {
	n := 0
	for _, u := range users {
		if u != nil && strings.EqualFold(strings.TrimSpace(u.Email), target) {
			n++
		}
	}
	return n
}
