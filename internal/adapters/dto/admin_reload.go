package dto

// ReloadResponse represents a reload response.
type ReloadResponse struct {
	Status string `json:"status"`
	// RestartRequired lists the changed config keys that stay at their
	// previous value until Gordon restarts.
	RestartRequired []string `json:"restart_required,omitempty"`
}
