package dto

// OwnerSetRequest is the JSON request body for PUT /api/owners/{target}.
type OwnerSetRequest struct {
	Owner string `json:"owner"`
}

// HouseholdMemberResponse represents one Monarch household member returned by
// GET /api/owners.
type HouseholdMemberResponse struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email"`
	Label       string `json:"label"`
	ConfigValue string `json:"config_value"`
}

// HouseholdResponse describes the Monarch household and selectable owner values.
type HouseholdResponse struct {
	ID          string                    `json:"id"`
	Name        string                    `json:"name"`
	Members     []HouseholdMemberResponse `json:"members"`
	SharedValue string                    `json:"shared_value"`
}

// OwnerMappingResponse represents one provider or provider:account target's
// effective household owner mapping and resolution status.
type OwnerMappingResponse struct {
	Provider        string `json:"provider"`
	Account         string `json:"account,omitempty"`
	Target          string `json:"target"`
	DisplayName     string `json:"display_name"`
	ConfiguredOwner string `json:"configured_owner,omitempty"`
	ResolvedLabel   string `json:"resolved_label,omitempty"`
	ResolvedUserID  string `json:"resolved_user_id,omitempty"`
	IsShared        bool   `json:"is_shared"`
	Status          string `json:"status"`
	Error           string `json:"error,omitempty"`
}

// OwnersListResponse is returned by GET /api/owners.
type OwnersListResponse struct {
	Household HouseholdResponse      `json:"household"`
	Mappings  []OwnerMappingResponse `json:"mappings"`
}

// OwnerSetResponse is returned by PUT /api/owners/{target}.
type OwnerSetResponse struct {
	Target          string `json:"target"`
	Provider        string `json:"provider"`
	Account         string `json:"account,omitempty"`
	ConfiguredOwner string `json:"configured_owner"`
	ResolvedLabel   string `json:"resolved_label"`
	ResolvedUserID  string `json:"resolved_user_id,omitempty"`
	IsShared        bool   `json:"is_shared"`
}

// OwnerClearResponse is returned by DELETE /api/owners/{target}.
type OwnerClearResponse struct {
	Target         string `json:"target"`
	Provider       string `json:"provider"`
	Account        string `json:"account,omitempty"`
	Cleared        bool   `json:"cleared"`
	EffectiveOwner string `json:"effective_owner,omitempty"`
}
