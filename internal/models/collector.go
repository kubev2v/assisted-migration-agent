package models

import "github.com/vmware/govmomi"

var CollectorRequiredPrivileges = []string{
	"System.Read",
	"System.View",
}

// CollectorStateType represents the current state of the collector.
type CollectorStateType string

func (c CollectorStateType) IsRunning() bool {
	switch c {
	case CollectorStateConnecting:
		fallthrough
	case CollectorStateCollecting:
		fallthrough
	case CollectorStateApplianceDetection:
		fallthrough
	case CollectorStateMetricsCollecting:
		fallthrough
	case CollectorStateParsing:
		return true
	default:
		return false
	}
}

const (
	// CollectorStateReady - credentials saved, waiting for collection request
	CollectorStateReady CollectorStateType = "ready"
	// CollectorStateConnecting - verifying credentials with vCenter
	CollectorStateConnecting CollectorStateType = "connecting"
	// CollectorStateCollecting - async collection in progress
	CollectorStateCollecting CollectorStateType = "collecting"
	// CollectorStateApplianceDetection appliance detection is running
	CollectorStateApplianceDetection CollectorStateType = "appliance detection"
	// Collectinc metrics
	CollectorStateMetricsCollecting CollectorStateType = "collecting metrics"
	// CollectorStateParsing - parsing collected data into duckdb
	CollectorStateParsing CollectorStateType = "parsing"
	// CollectorStateCollected - collection complete (auto-transitions to ready)
	CollectorStateCollected CollectorStateType = "collected"
	// CollectorStateError - error during connecting or collecting
	CollectorStateError CollectorStateType = "error"
)

// CollectorStatus holds the current collector state and metadata.
type CollectorStatus struct {
	ID    string
	State CollectorStateType
	Error error
}

// CollectorResult is the shared result struct threaded through collector work units.
// Completed is false by default; the last work unit sets it to true on success.
// Finalize uses it to distinguish cancel (pipeline stopped before last unit) from completion.
type CollectorResult struct {
	Err           error
	Canceled      bool
	Completed     bool
	SQLitePath    string
	Inventory     []byte
	Client        *govmomi.Client
	ChangedGroups []Group
}

// DetectorStateType represents the current state of the detector.
type DetectorStateType string

func (d DetectorStateType) IsRunning() bool {
	return d == DetectorStateDetecting
}

const (
	// DetectorStateReady - waiting for detection request
	DetectorStateReady DetectorStateType = "ready"
	// DetectorStateDetecting - async detection in progress
	DetectorStateDetecting DetectorStateType = "detecting"
	// DetectorStateDone - detection complete
	DetectorStateDone DetectorStateType = "done"
	// DetectorStateError - error during detection
	DetectorStateError DetectorStateType = "error"
)

type DetectorStatus struct {
	ID    string
	State DetectorStateType
	Error error
}

type DetectorResult struct {
	Err error
}
