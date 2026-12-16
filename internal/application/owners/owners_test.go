package owners

import (
	"testing"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testHousehold() *monarch.Household {
	return &monarch.Household{
		ID:   "hh-1",
		Name: "Shaffer Household",
		Users: []*monarch.HouseholdUser{
			{
				ID:          "u-1",
				Name:        "Erick Shaffer",
				DisplayName: "Erick",
				Email:       "erick@example.com",
			},
			{
				ID:          "u-2",
				Name:        "jane@example.com",
				DisplayName: "jane@example.com",
				Email:       "jane@example.com",
			},
		},
	}
}

func TestResolve(t *testing.T) {
	hh := testHousehold()

	t.Run("empty returns unconfigured", func(t *testing.T) {
		res, err := Resolve("   ", hh)
		require.NoError(t, err)
		assert.False(t, res.Configured)
		assert.Nil(t, res.OwnerUserIDPtr())
	})

	t.Run("shared resolves case-insensitively even with nil household", func(t *testing.T) {
		res, err := Resolve("shared", nil)
		require.NoError(t, err)
		assert.True(t, res.Configured)
		assert.True(t, res.IsShared)
		assert.Equal(t, "", res.UserID)
		assert.Equal(t, SharedOwnerValue, res.Label)
		ptr := res.OwnerUserIDPtr()
		require.NotNil(t, ptr)
		assert.Equal(t, "", *ptr)
	})

	t.Run("matches by ID, email, displayName, and full name", func(t *testing.T) {
		for _, input := range []string{"u-1", "ERICK@EXAMPLE.COM", "erick", "Erick Shaffer"} {
			res, err := Resolve(input, hh)
			require.NoError(t, err, "input=%q", input)
			assert.True(t, res.Configured)
			assert.False(t, res.IsShared)
			assert.Equal(t, "u-1", res.UserID)
			assert.Equal(t, "Erick (erick@example.com)", res.Label)
			ptr := res.OwnerUserIDPtr()
			require.NotNil(t, ptr)
			assert.Equal(t, "u-1", *ptr)
		}

		res2, err := Resolve("JANE@example.com", hh)
		require.NoError(t, err)
		assert.Equal(t, "u-2", res2.UserID)
		assert.Equal(t, "jane@example.com", res2.Label)
	})

	t.Run("missing household fails for non-shared owner", func(t *testing.T) {
		_, err := Resolve("Erick", nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrHouseholdUnavailable)
		assert.Contains(t, err.Error(), "household members unavailable")
	})

	t.Run("unknown owner lists valid choices and CLI hint", func(t *testing.T) {
		_, err := Resolve("Bob", hh)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrUnknownOwner)
		assert.Contains(t, err.Error(), `unknown Monarch owner "Bob"`)
		assert.Contains(t, err.Error(), "Erick (erick@example.com)")
		assert.Contains(t, err.Error(), "jane@example.com")
		assert.Contains(t, err.Error(), "Shared")
		assert.Contains(t, err.Error(), "itemize owners set")
	})

	t.Run("ambiguous display name fails clearly", func(t *testing.T) {
		dupHH := &monarch.Household{
			Users: []*monarch.HouseholdUser{
				{ID: "u-a", DisplayName: "Alex", Email: "alex1@example.com"},
				{ID: "u-b", DisplayName: "Alex", Email: "alex2@example.com"},
			},
		}
		_, err := Resolve("Alex", dupHH)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrAmbiguousOwner)
		assert.Contains(t, err.Error(), "ambiguous")
		assert.Contains(t, err.Error(), "alex1@example.com")
		assert.Contains(t, err.Error(), "alex2@example.com")

		// Resolving by email disambiguates cleanly.
		res, err := Resolve("alex2@example.com", dupHH)
		require.NoError(t, err)
		assert.Equal(t, "u-b", res.UserID)
	})
}

func TestConfigValueForUser(t *testing.T) {
	hh := testHousehold()
	assert.Equal(t, "Erick", ConfigValueForUser(hh.Users[0], hh.Users))
	assert.Equal(t, "jane@example.com", ConfigValueForUser(hh.Users[1], hh.Users))

	dup := []*monarch.HouseholdUser{
		{ID: "u-a", DisplayName: "Alex", Email: "alex1@example.com"},
		{ID: "u-b", DisplayName: "Alex", Email: "alex2@example.com"},
		{ID: "u-c", DisplayName: "Shared", Email: "shared@example.com"},
	}
	assert.Equal(t, "alex1@example.com", ConfigValueForUser(dup[0], dup))
	assert.Equal(t, "shared@example.com", ConfigValueForUser(dup[2], dup))

	// Cross-tier collisions: a user's DisplayName matching another user's Email or ID
	// must not be chosen because Resolve evaluates ID and Email before DisplayName.
	crossTier := []*monarch.HouseholdUser{
		{ID: "u-a", DisplayName: "alex@example.com", Email: "other@example.com"},
		{ID: "u-b", DisplayName: "Alex", Email: "alex@example.com"},
		{ID: "u-c", DisplayName: "u-b", Email: "u-b"},
	}
	assert.Equal(t, "other@example.com", ConfigValueForUser(crossTier[0], crossTier))
	assert.Equal(t, "Alex", ConfigValueForUser(crossTier[1], crossTier))
	assert.Equal(t, "u-c", ConfigValueForUser(crossTier[2], crossTier))

	crossHH := &monarch.Household{Users: crossTier}
	for _, u := range crossTier {
		val := ConfigValueForUser(u, crossTier)
		res, err := Resolve(val, crossHH)
		require.NoError(t, err, "user=%s val=%q", u.ID, val)
		assert.Equal(t, u.ID, res.UserID, "ConfigValueForUser(%s) must round-trip back to the same user", u.ID)
	}

	// Candidates containing '$' are skipped so YAML env expansion on reload cannot rewrite them.
	dollarUsers := []*monarch.HouseholdUser{
		{ID: "u-dollar-1", DisplayName: "Family ${HOUSEHOLD_SUFFIX}", Email: "family@example.com"},
		{ID: "u-dollar-2", DisplayName: "Family $HOUSEHOLD_SUFFIX", Email: "$USER@example.com"},
	}
	assert.Equal(t, "family@example.com", ConfigValueForUser(dollarUsers[0], dollarUsers))
	assert.Equal(t, "u-dollar-2", ConfigValueForUser(dollarUsers[1], dollarUsers))
}

func TestHouseholdMembers(t *testing.T) {
	assert.Empty(t, HouseholdMembers(nil))

	hh := &monarch.Household{
		ID:   "hh-1",
		Name: "Shaffer Household",
		Users: []*monarch.HouseholdUser{
			nil,
			{ID: "   ", DisplayName: "Blank"},
			{ID: "u-1", Name: "Erick Shaffer", DisplayName: "Erick", Email: "erick@example.com"},
			{ID: "u-2", DisplayName: "Family ${SUFFIX}", Email: "jane@example.com"},
		},
	}
	members := HouseholdMembers(hh)
	require.Len(t, members, 2)
	assert.Equal(t, HouseholdMember{
		ID:          "u-1",
		Name:        "Erick Shaffer",
		DisplayName: "Erick",
		Email:       "erick@example.com",
		Label:       "Erick (erick@example.com)",
		ConfigValue: "Erick",
	}, members[0])
	assert.Equal(t, "jane@example.com", members[1].ConfigValue)
}

func TestCanonicalConfigValue(t *testing.T) {
	hh := testHousehold()

	assert.Equal(t, SharedOwnerValue, CanonicalConfigValue(ResolvedOwner{Configured: true, IsShared: true}, hh))
	assert.Equal(t, SharedOwnerValue, CanonicalConfigValue(ResolvedOwner{}, hh))
	assert.Equal(t, "Erick", CanonicalConfigValue(ResolvedOwner{Configured: true, UserID: "u-1"}, hh))
	assert.Equal(t, "jane@example.com", CanonicalConfigValue(ResolvedOwner{Configured: true, UserID: "u-2"}, hh))
	assert.Equal(t, "u-missing", CanonicalConfigValue(ResolvedOwner{Configured: true, UserID: "u-missing"}, hh))
	assert.Equal(t, "u-1", CanonicalConfigValue(ResolvedOwner{Configured: true, UserID: "u-1"}, nil))
}
