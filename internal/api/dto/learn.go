package dto

import learnsvc "github.com/eshaffer321/itemize/internal/application/learn"

// LearnRequest is the optional JSON request body for POST /api/learn.
type LearnRequest struct {
	Days             int    `json:"days,omitempty"`
	Provider         string `json:"provider,omitempty"`
	IncludeMultiItem bool   `json:"include_multi_item,omitempty"`
	DryRun           bool   `json:"dry_run,omitempty"`
}

// LearnProposalResponse represents one learned item-to-category mapping.
type LearnProposalResponse = learnsvc.ProjectedProposal

// LearnSkipResponse represents one skipped item or order during POST /api/learn.
type LearnSkipResponse = learnsvc.ProjectedSkip

// LearnSummaryResponse summarizes scan, proposal, skip, and apply counts for POST /api/learn.
type LearnSummaryResponse = learnsvc.Summary

// LearnResponse is returned by POST /api/learn.
type LearnResponse struct {
	DryRun           bool                    `json:"dry_run"`
	Days             int                     `json:"days"`
	Provider         string                  `json:"provider,omitempty"`
	IncludeMultiItem bool                    `json:"include_multi_item"`
	Summary          LearnSummaryResponse    `json:"summary"`
	Proposals        []LearnProposalResponse `json:"proposals"`
	Skips            []LearnSkipResponse     `json:"skips"`
}
