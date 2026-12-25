package dto

// DoctorResponse is returned by GET /api/doctor.
type DoctorResponse struct {
	Offline bool                  `json:"offline"`
	Timeout string                `json:"timeout"`
	Healthy bool                  `json:"healthy"`
	Checks  []DoctorCheckResponse `json:"checks"`
	Summary DoctorSummaryResponse `json:"summary"`
}

// DoctorCheckStatus is the wire status of a single diagnostic check.
type DoctorCheckStatus string

const (
	DoctorCheckStatusOK   DoctorCheckStatus = "ok"
	DoctorCheckStatusWarn DoctorCheckStatus = "warn"
	DoctorCheckStatusSkip DoctorCheckStatus = "skip"
	DoctorCheckStatusFail DoctorCheckStatus = "fail"
)

// DoctorCheckGroup is the wire section grouping for a diagnostic check.
type DoctorCheckGroup string

const (
	DoctorCheckGroupCore      DoctorCheckGroup = "core"
	DoctorCheckGroupProviders DoctorCheckGroup = "providers"
)

// DoctorCheckResponse represents a single diagnostic check result.
type DoctorCheckResponse struct {
	Group      DoctorCheckGroup  `json:"group"`
	Key        string            `json:"key"`
	Name       string            `json:"name"`
	Status     DoctorCheckStatus `json:"status"`
	Detail     string            `json:"detail"`
	Fix        string            `json:"fix,omitempty"`
	DurationMs int64             `json:"duration_ms"`
}

// DoctorSummaryResponse tallies doctor check outcomes by status.
type DoctorSummaryResponse struct {
	OK      int `json:"ok"`
	Warn    int `json:"warn"`
	Failed  int `json:"failed"`
	Skipped int `json:"skipped"`
}
