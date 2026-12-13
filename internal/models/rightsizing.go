package models

import "time"

// Store I/O types (RightSizingXxx — capital S).
// These match the DuckDB schema in 008_rightsizing.sql and are used exclusively
// by RightSizingStore in internal/store/rightsizing.go.

// RightSizingReport is the input type for RightSizingStore.CreateReport.
type RightSizingReport struct {
	VCenter             string
	ClusterID           string
	IntervalID          int
	WindowStart         time.Time
	WindowEnd           time.Time
	ExpectedSampleCount int
}

// RightSizingMetric holds aggregated stats for one VM × metric key, used by RightSizingStore.WriteBatch.
// Its stat fields (SampleCount, Average, etc.) mirror RightsizingMetricStats intentionally:
// this is a flat row type for bulk DB insertion; RightsizingMetricStats composes into the nested API read model.
type RightSizingMetric struct {
	VMName      string
	MOID        string
	MetricKey   string
	SampleCount int
	Average     float64
	P95         float64
	P99         float64
	Max         float64
	Latest      float64
}

// InventoryVM is a VM read from the local inventory (vinfo table).
type InventoryVM struct {
	ID   string // MoRef value, e.g. "vm-12345"
	Name string
}

// API read-model types (RightsizingXxx — lowercase s).
// These are returned by RightsizingService and consumed by the HTTP handler layer.

// RightsizingMetricStats holds per-metric aggregated statistics for the API read model.
type RightsizingMetricStats struct {
	SampleCount int
	Average     float64
	P95         float64
	P99         float64
	Max         float64
	Latest      float64
}

// RightsizingVMReport groups all metric stats for a single VM in the API read model.
type RightsizingVMReport struct {
	Name     string
	MOID     string
	Metrics  map[string]RightsizingMetricStats
	Warnings []string // non-empty when VM was queried but had no metrics data
}

// VMWarning is a VM that was queried but had no historical metrics data.
type VMWarning struct {
	MOID    string
	VMName  string
	Warning string
}

// RightsizingReportSummary is the API read model returned by ListReports (metadata only, no VM metrics).
type RightsizingReportSummary struct {
	ID                  string
	VCenter             string
	ClusterID           string
	WindowStart         time.Time
	WindowEnd           time.Time
	IntervalID          int
	ExpectedSampleCount int
	CreatedAt           time.Time
}

// RightsizingReport is the API read model returned by GetReport (includes full VM metrics).
type RightsizingReport struct {
	ID                  string
	VCenter             string
	ClusterID           string
	WindowStart         time.Time
	WindowEnd           time.Time
	IntervalID          int
	ExpectedSampleCount int
	VMs                 []RightsizingVMReport
	CreatedAt           time.Time
}

// RightsizingClusterUtilization holds weighted utilization aggregates for a single cluster.
// Utilization formula: SUM(allocated × utilization) / SUM(allocated)
// Confidence formula:  SUM(vCPUs × confidence) / SUM(vCPUs)
// p95/max are weighted summaries of per-VM peaks, not true cluster-wide percentiles.
type RightsizingClusterUtilization struct {
	ClusterID                string
	ClusterName              string
	VMCount                  int
	CpuAvg                   float64
	CpuP95                   float64
	CpuMax                   float64
	MemAvg                   float64
	MemP95                   float64
	MemMax                   float64
	Disk                     float64
	Confidence               float64
	TotalProvisionedCpus     int64
	TotalProvisionedMemoryMb int64
	TotalProvisionedDiskKb   float64
}

// VmUtilizationDetails holds the full utilization breakdown for a single VM.
// Returned by GET /vms/{id}/utilization.
type VmUtilizationDetails struct {
	MOID   string
	VMName string
	// Provisioned resources — denominators for the utilization percentages below.
	ProvisionedCpus     int
	ProvisionedMemoryMb int
	ProvisionedDiskKb   float64
	// Utilization percentages.
	CpuAvg     float64
	CpuP95     float64
	CpuMax     float64
	CpuLatest  float64
	MemAvg     float64
	MemP95     float64
	MemMax     float64
	MemLatest  float64
	Disk       float64
	Confidence float64
}
