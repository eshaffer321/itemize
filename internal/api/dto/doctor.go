package dto

// DoctorResponse is returned by GET /api/doctor.
type DoctorResponse struct {
	Offline bool                  `json:"offline"`
	Timeout string                `json:"timeout"`
	Healthy bool                  `json:"healthy"`
	Checks  []DoctorCheckResponse `json:"checks"`
	Summary DoctorSummaryResponse `json:"summary"`
}

// DoctorCheckResponse represents a single diagnostic check result.
type DoctorCheckResponse struct {
	Group      string `json:"group"`
	Key        string `json:"key"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Detail     string `json:"detail"`
	Fix        string `json:"fix,omitempty"`
	DurationMs int64  `json:"duration_ms"`
}

// DoctorSummaryResponse tallies doctor check outcomes by status.
type DoctorSummaryResponse struct {
	OK      int `json:"ok"`
	Warn    int `json:"warn"`
	Failed  int `json:"failed"`
	Skipped int `json:"skipped"`
}
