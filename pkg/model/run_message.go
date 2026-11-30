package model

import "time"

// RunMessagePosition orders a conversation scan by run creation, run ID and
// the persisted sequence within that run, independently of message timestamps.
type RunMessagePosition struct {
	RunCreatedAt time.Time
	RunID        string
	Sequence     uint64
}

// RunMessageRecord includes the ordering position needed to continue a scan.
type RunMessageRecord struct {
	ProjectRunEventRecord
	RunCreatedAt time.Time
}
