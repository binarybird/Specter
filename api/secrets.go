package api

type SecretStatus struct {
	Keys       map[string]bool `json:"keys"` // whether each has a value
	UsedBy     []string        `json:"usedBy"`
	Conditions []Condition     `json:"conditions"`
}

type Condition struct {
	Type   string `json:"type"`
	Status bool   `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// KeyCheck says whether a derived key can be built.
type KeyCheck struct {
	Key     string `json:"key"`
	Problem string `json:"problem,omitempty"`
}
