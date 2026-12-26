package model

import "time"

// DetachedRunCapability is daemon-owned state for the original guest execution.
// The raw credential stays in the guest environment, not in the run record.
type DetachedRunCapability struct {
	TokenHash        string `json:"-"`
	SandboxID        string `json:"-"`
	ProjectID        string `json:"-"`
	Scope            string
	AgentID          string          `json:",omitempty"`
	CapsetIDs        []string        `json:",omitempty"`
	TrustedHeaders   []TrustedHeader `json:",omitempty"`
	Execution        RootExecution
	RuntimeID        string `json:",omitempty"`
	RuntimeStartedAt time.Time
}
