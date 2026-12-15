package dto

// UndoSnapshotResponse represents one recorded pre-mutation Monarch transaction snapshot.
type UndoSnapshotResponse struct {
	ID                   int64    `json:"id"`
	TransactionID        string   `json:"transaction_id"`
	Role                 string   `json:"role"`
	WasSplit             bool     `json:"was_split"`
	WasConsolidated      bool     `json:"was_consolidated"`
	OriginalAmount       float64  `json:"original_amount"`
	OriginalDate         string   `json:"original_date,omitempty"`
	OriginalMerchantName string   `json:"original_merchant_name,omitempty"`
	OriginalCategoryID   string   `json:"original_category_id,omitempty"`
	OriginalCategoryName string   `json:"original_category_name,omitempty"`
	OriginalNotes        string   `json:"original_notes,omitempty"`
	OriginalNeedsReview  bool     `json:"original_needs_review"`
	OriginalTagIDs       []string `json:"original_tag_ids"`
	OwnerModified        bool     `json:"owner_modified"`
	CapturedAt           string   `json:"captured_at"`
}

// UndoSnapshotsResponse is returned by GET /api/undo/snapshots/{orderId}.
type UndoSnapshotsResponse struct {
	OrderID         string                 `json:"order_id"`
	SnapshotOrderID string                 `json:"snapshot_order_id"`
	RelatedOrderIDs []string               `json:"related_order_ids,omitempty"`
	Provider        string                 `json:"provider"`
	Status          string                 `json:"status"`
	Revertible      bool                   `json:"revertible"`
	HasSnapshots    bool                   `json:"has_snapshots"`
	Snapshots       []UndoSnapshotResponse `json:"snapshots"`
}

// UndoFieldChangeResponse describes one planned Monarch transaction field restoration.
type UndoFieldChangeResponse struct {
	Field  string `json:"field"`
	Before string `json:"before"`
	After  string `json:"after"`
}

// UndoActionResponse describes one planned Monarch transaction action without
// exposing internal SDK update parameter structs.
type UndoActionResponse struct {
	Kind                string                    `json:"kind"`
	Role                string                    `json:"role"`
	TransactionID       string                    `json:"transaction_id"`
	TargetTransactionID string                    `json:"target_transaction_id,omitempty"`
	MerchantName        string                    `json:"merchant_name,omitempty"`
	Amount              float64                   `json:"amount"`
	Date                string                    `json:"date,omitempty"`
	NeedUnsplit         bool                      `json:"need_unsplit"`
	CurrentSplitCount   int                       `json:"current_split_count"`
	Changes             []UndoFieldChangeResponse `json:"changes"`
	Warnings            []string                  `json:"warnings,omitempty"`
}

// UndoPlanResponse is returned by GET /api/undo/plan and embedded in POST /api/undo.
type UndoPlanResponse struct {
	OrderID         string               `json:"order_id"`
	SnapshotOrderID string               `json:"snapshot_order_id"`
	RelatedOrderIDs []string             `json:"related_order_ids,omitempty"`
	Provider        string               `json:"provider"`
	Status          string               `json:"status"`
	OrderDate       string               `json:"order_date"`
	ProcessedAt     string               `json:"processed_at"`
	OrderTotal      float64              `json:"order_total"`
	HasSnapshots    bool                 `json:"has_snapshots"`
	Actions         []UndoActionResponse `json:"actions"`
	Warnings        []string             `json:"warnings,omitempty"`
}

// UndoRequest is the JSON request body for POST /api/undo.
type UndoRequest struct {
	OrderID  string `json:"order_id,omitempty"`
	Last     bool   `json:"last,omitempty"`
	Provider string `json:"provider,omitempty"`
	DryRun   bool   `json:"dry_run,omitempty"`
}

// UndoResponse is returned by POST /api/undo for both dry-run previews and live rollbacks.
type UndoResponse struct {
	DryRun               bool             `json:"dry_run"`
	OrderID              string           `json:"order_id"`
	TransactionsRestored int              `json:"transactions_restored"`
	TransactionsUnsplit  int              `json:"transactions_unsplit"`
	LocalStateReset      bool             `json:"local_state_reset"`
	Warnings             []string         `json:"warnings,omitempty"`
	Plan                 UndoPlanResponse `json:"plan"`
}
