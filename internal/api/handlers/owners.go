package handlers

import (
	"errors"
	"net/http"
	"strings"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/owners"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// OwnersHandler handles GET /api/owners, PUT /api/owners/{target}, and
// DELETE /api/owners/{target}.
type OwnersHandler struct {
	*Base
	ownersService   *owners.Service
	monarchProvider MonarchProvider
	allowMutations  bool
}

// NewOwnersHandler creates a household owners handler. allowMutations must be
// true only for loopback server binds so non-loopback binds reject owners.yaml
// writes with 403 Forbidden.
func NewOwnersHandler(
	ownersService *owners.Service,
	monarchProvider MonarchProvider,
	allowMutations bool,
) *OwnersHandler {
	return &OwnersHandler{
		Base:            &Base{},
		ownersService:   ownersService,
		monarchProvider: monarchProvider,
		allowMutations:  allowMutations,
	}
}

// List handles GET /api/owners.
func (h *OwnersHandler) List(w http.ResponseWriter, r *http.Request) {
	if h.ownersService == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("owners service is not configured"))
		return
	}

	mClient, ok := h.resolveMonarchClient(w, h.monarchProvider)
	if !ok {
		return
	}

	hh, err := clients.NewMonarchAdapter(mClient, clients.MonarchAdapterOptions{}).GetHousehold(r.Context())
	if err != nil {
		h.writeMonarchError(w, err, "failed to fetch Monarch household")
		return
	}
	if hh == nil {
		hh = &monarch.Household{}
	}

	rows, err := h.ownersService.List(hh)
	if err != nil {
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	members := make([]dto.HouseholdMemberResponse, 0, len(hh.Users))
	for _, u := range hh.Users {
		if u == nil || strings.TrimSpace(u.ID) == "" {
			continue
		}
		members = append(members, dto.HouseholdMemberResponse{
			ID:          strings.TrimSpace(u.ID),
			Name:        strings.TrimSpace(u.Name),
			DisplayName: strings.TrimSpace(u.DisplayName),
			Email:       strings.TrimSpace(u.Email),
			Label:       owners.UserLabel(u),
			ConfigValue: owners.ConfigValueForUser(u, hh.Users),
		})
	}

	mappings := make([]dto.OwnerMappingResponse, 0, len(rows))
	for _, row := range rows {
		mappings = append(mappings, dto.OwnerMappingResponse{
			Provider:        row.Provider,
			Account:         row.Account,
			Target:          row.Target,
			DisplayName:     row.DisplayName,
			ConfiguredOwner: row.ConfiguredOwner,
			ResolvedLabel:   row.ResolvedLabel,
			ResolvedUserID:  row.ResolvedUserID,
			IsShared:        row.IsShared,
			Status:          row.Status,
			Error:           row.Error,
		})
	}

	h.WriteJSON(w, http.StatusOK, dto.OwnersListResponse{
		Household: dto.HouseholdResponse{
			ID:          strings.TrimSpace(hh.ID),
			Name:        strings.TrimSpace(hh.Name),
			Members:     members,
			SharedValue: owners.SharedOwnerValue,
		},
		Mappings: mappings,
	})
}

// Set handles PUT /api/owners/{target}.
func (h *OwnersHandler) Set(w http.ResponseWriter, r *http.Request) {
	if !h.allowMutations {
		h.WriteError(w, http.StatusForbidden, dto.ForbiddenError("owner mutations are only allowed on loopback binds"))
		return
	}
	if h.ownersService == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("owners service is not configured"))
		return
	}

	var req dto.OwnerSetRequest
	if !h.DecodeJSONBody(w, r, maxJSONRequestBytes, false, &req) {
		return
	}

	target, ok := decodePathParam(r, "target")
	if !ok {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid target encoding"))
		return
	}
	if _, err := owners.ParseTarget(target); err != nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(err.Error()))
		return
	}

	ownerInput := strings.TrimSpace(req.Owner)
	if ownerInput == "" {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(owners.ErrEmptyOwner.Error()))
		return
	}

	var hh *monarch.Household
	if !strings.EqualFold(ownerInput, owners.SharedOwnerValue) {
		mClient, ok := h.resolveMonarchClient(w, h.monarchProvider)
		if !ok {
			return
		}
		var err error
		hh, err = clients.NewMonarchAdapter(mClient, clients.MonarchAdapterOptions{}).GetHousehold(r.Context())
		if err != nil {
			h.writeMonarchError(w, err, "failed to fetch Monarch household")
			return
		}
	}

	res, err := h.ownersService.Set(target, ownerInput, hh)
	if err != nil {
		switch {
		case errors.Is(err, owners.ErrInvalidTarget),
			errors.Is(err, owners.ErrEmptyOwner),
			errors.Is(err, owners.ErrUnknownOwner),
			errors.Is(err, owners.ErrAmbiguousOwner):
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(err.Error()))
		case errors.Is(err, owners.ErrHouseholdUnavailable):
			h.WriteError(w, http.StatusBadGateway, dto.BadGatewayError("Monarch household members are unavailable"))
		default:
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		}
		return
	}

	h.WriteJSON(w, http.StatusOK, dto.OwnerSetResponse{
		Target:          res.Target,
		Provider:        res.Provider,
		Account:         res.Account,
		ConfiguredOwner: res.ConfiguredOwner,
		ResolvedLabel:   res.ResolvedLabel,
		ResolvedUserID:  res.ResolvedUserID,
		IsShared:        res.IsShared,
	})
}

// Clear handles DELETE /api/owners/{target}.
func (h *OwnersHandler) Clear(w http.ResponseWriter, r *http.Request) {
	if !h.allowMutations {
		h.WriteError(w, http.StatusForbidden, dto.ForbiddenError("owner mutations are only allowed on loopback binds"))
		return
	}
	if h.ownersService == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("owners service is not configured"))
		return
	}

	target, ok := decodePathParam(r, "target")
	if !ok {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid target encoding"))
		return
	}

	res, err := h.ownersService.Clear(target)
	if err != nil {
		if errors.Is(err, owners.ErrInvalidTarget) {
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(err.Error()))
			return
		}
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	h.WriteJSON(w, http.StatusOK, dto.OwnerClearResponse{
		Target:         res.Target,
		Provider:       res.Provider,
		Account:        res.Account,
		Cleared:        res.Cleared,
		EffectiveOwner: res.EffectiveOwner,
	})
}
