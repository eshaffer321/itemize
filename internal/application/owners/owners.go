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

// ConfigValueForUser returns the friendliest config.yaml value for u among all
// household users that round-trips back to u via Resolve without colliding with
// "Shared", any higher-priority tier (ID, Email, DisplayName), or YAML env-var
// expansion ($VAR / ${VAR}) on reload.
func ConfigValueForUser(u *monarch.HouseholdUser, all []*monarch.HouseholdUser) string {
	if u == nil {
		return ""
	}
	targetID := strings.TrimSpace(u.ID)
	hh := &monarch.Household{Users: all}
	for _, candidate := range []string{strings.TrimSpace(u.DisplayName), strings.TrimSpace(u.Email)} {
		if candidate == "" || strings.EqualFold(candidate, SharedOwnerValue) || strings.Contains(candidate, "$") {
			continue
		}
		res, err := Resolve(candidate, hh)
		if err == nil && res.Configured && !res.IsShared && res.UserID == targetID {
			return candidate
		}
	}
	return targetID
}

// HouseholdMember is the normalized, selectable projection of one Monarch
// household user shared by CLI menus and HTTP API responses.
type HouseholdMember struct {
	ID          string
	Name        string
	DisplayName string
	Email       string
	Label       string
	ConfigValue string
}

// HouseholdMembers returns the normalized non-empty-ID members of hh with their
// human-readable labels and canonical config values.
func HouseholdMembers(hh *monarch.Household) []HouseholdMember {
	if hh == nil || len(hh.Users) == 0 {
		return []HouseholdMember{}
	}
	members := make([]HouseholdMember, 0, len(hh.Users))
	for _, u := range hh.Users {
		if u == nil || strings.TrimSpace(u.ID) == "" {
			continue
		}
		members = append(members, HouseholdMember{
			ID:          strings.TrimSpace(u.ID),
			Name:        strings.TrimSpace(u.Name),
			DisplayName: strings.TrimSpace(u.DisplayName),
			Email:       strings.TrimSpace(u.Email),
			Label:       UserLabel(u),
			ConfigValue: ConfigValueForUser(u, hh.Users),
		})
	}
	return members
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
