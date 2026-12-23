package models

// VirtualMachineSummary represents a lightweight VM record for list views.
type VirtualMachineSummary struct {
	ID                       string
	Name                     string
	VCenterID                string
	PowerState               string
	Cluster                  string
	Datacenter               string
	CpuCount                 int32
	Memory                   int32 // MB
	SharedDisks              []string
	DiskSize                 int64 // MB (stored as MiB in DB, treated as MB)
	IssueCount               int
	IsMigratable             bool
	IsTemplate               bool
	InspectionStatus         InspectionStatus
	InspectionConcernCount   int
	Groups                   []string
	UtilizationCpuP95        *float64 // CPU utilization at p95 (%); nil when no utilization data
	UtilizationMemP95        *float64 // Memory utilization at p95 (%); nil when no utilization data
	UtilizationCpuMax        *float64 // CPU utilization at max (%); nil when no utilization data
	UtilizationMemMax        *float64 // Memory utilization at max (%); nil when no utilization data
	UtilizationDisk          *float64 // Disk utilization (%); nil when no utilization data
	UtilizationConfidence    *float64 // Data confidence (%); nil when no utilization data
	MigrationExcluded        bool
	Labels                   []string
	Tags                     []string
	Metadata                 map[string][]string
	GuestName                string
	GuestNameFromVmwareTools string
}

type VM struct {
	NICCount        int32
	ID              string
	Name            string
	Annotation      string
	VCenterID       string
	UUID            string
	Firmware        string
	PowerState      string
	ConnectionState string
	Host            string
	Folder          string
	Datacenter      string
	Cluster         string

	CpuCount       int32
	CoresPerSocket int32
	CpuAffinity    []int32
	MemoryMB       int32

	GuestName string
	GuestID   string
	HostName  string
	IPAddress string

	DiskSize    int64 // total disk size in MB (for list view)
	StorageUsed int64

	IsTemplate            bool
	IsMigratable          bool
	MigrationExcluded     bool
	FaultToleranceEnabled bool
	NestedHVEnabled       bool

	ToolsStatus        string
	ToolsRunningStatus string

	GuestDisks             []GuestDisk
	Disks                  []Disk
	HostPhysicalNICs       []HostPhysicalNIC
	HostNetworkPolicies    []HostNetworkPolicy
	HostVMkernelInterfaces []VMkernelInterface
	NICs                   []NIC
	Devices                []Device

	Issues []Issue

	Utilization *VmUtilizationDetails

	InspectionStatus   InspectionStatus
	InspectionConcerns []VmInspectionConcern

	Labels []string
	Groups []string

	Metadata    map[string][]string
	GuestApps   []GuestApp
	AppProducts []AppProduct
}

// GuestDisk contains guest filesystem usage in MiB; nil numbers are unknown.
type GuestDisk struct {
	DiskPath       string
	FilesystemType string
	Capacity       *int64
	FreeSpace      *int64
	UsedSpace      *int64
}

type GuestApp struct {
	Name    string
	Version string
}

type AppProduct struct {
	Key         int32
	ClassId     string
	InstanceId  string
	Name        string
	Vendor      string
	Version     string
	FullVersion string
	VendorUrl   string
	ProductUrl  string
	AppUrl      string
}

type Issue struct {
	ID          string
	Label       string
	Description string
	Category    string
}

type Disk struct {
	Key             int32
	File            string
	Capacity        int64
	Shared          bool
	Members         []SharedDiskMember
	RDM             bool
	RDMBacking      *RDMBacking
	Bus             string
	Mode            string
	Datastore       *DiskDatastore
	ThinProvisioned *bool
	EagerlyScrubbed *bool
}

type DiskInventoryEntry struct {
	VCenterID     string
	CapacityMiB   int64
	RDM           bool
	File          string
	DatastoreID   string
	DatastoreName string
	Members       []SharedDiskMember
}

type SharedDiskMember struct {
	VMID       string
	Name       string
	Cluster    string
	PowerState string
	File       string
	Bus        string
	Mode       string
}

type RDMBacking struct {
	LunUUID           string
	DeviceName        string
	CompatibilityMode string
	BackingUUID       string
	HostLun           *RDMHostLun
}

type RDMHostLun struct {
	HostID        string
	Key           string
	CanonicalName string
	LunUUID       string
}

type DiskDatastore struct {
	ID                     string
	Name                   string
	Type                   string
	FilesystemType         string
	FilesystemMajorVersion int32
	ProtocolType           string
	StorageProtocol        string
	BackingDeviceIDs       []string
	Vendor                 string
	Model                  string
	StorageArrays          []StorageArray
	StorageContainerID     string
}

// StorageArray holds the source-reported VASA identity of the array backing a
// datastore. The agent owns this model because the data lives in its database,
// even though the planner reports the same shape.
type StorageArray struct {
	UUID     string
	Name     string
	VendorID string
	ModelID  string
}

type PhysicalNICConnection struct {
	SwitchName         string  `json:"switchName"`
	SwitchID           *string `json:"switchId,omitempty"`
	SwitchType         *string `json:"switchType,omitempty"`
	UplinkName         *string `json:"uplinkName,omitempty"`
	UplinkPortKey      *string `json:"uplinkPortKey,omitempty"`
	UplinkPortGroupKey *string `json:"uplinkPortGroupKey,omitempty"`
}

type NetworkTeamingPolicy struct {
	Policy               *string   `json:"policy,omitempty"`
	Inherited            *bool     `json:"inherited,omitempty"`
	PolicyInherited      *bool     `json:"policyInherited,omitempty"`
	UplinkOrderInherited *bool     `json:"uplinkOrderInherited,omitempty"`
	ActiveUplinks        *[]string `json:"activeUplinks,omitempty"`
	StandbyUplinks       *[]string `json:"standbyUplinks,omitempty"`
}

type LACPGroup struct {
	Name                 string `json:"name"`
	Mode                 string `json:"mode"`
	LoadBalanceAlgorithm string `json:"loadBalanceAlgorithm"`
}

type HostNetworkPolicy struct {
	SwitchName    string                `json:"switchName"`
	SwitchID      *string               `json:"switchId,omitempty"`
	SwitchType    string                `json:"switchType"`
	PortGroupName *string               `json:"portGroupName,omitempty"`
	PortGroupID   *string               `json:"portGroupId,omitempty"`
	Teaming       *NetworkTeamingPolicy `json:"teaming,omitempty"`
	LACPGroups    *[]LACPGroup          `json:"lacpGroups,omitempty"`
}

type HostPhysicalNIC struct {
	Connections   []PhysicalNICConnection
	ID            string
	LinkSpeedMbps *int32
	Make          *string
	Model         *string
}

type NIC struct {
	Label           *string
	Connected       *bool
	StartsConnected *bool
	PortGroup       *NetworkPortGroup
	Adapter         string
	MAC             string
	Network         string
	Index           int
	IPv4Addresses   []string
	IPv6Addresses   []string
	VlanID          string
}

type VirtualSwitch struct {
	ID   string
	Name string
	Type string
	MTU  *int32
}

type NetworkPortGroup struct {
	ID     string
	Name   string
	Type   string
	Switch *VirtualSwitch
}

type VMkernelInterface struct {
	Device       string
	MTU          *int32
	PortGroupRef string
	PortGroup    *NetworkPortGroup
}

type Device struct {
	Kind string
}

// VMFilterOptions holds the distinct values available for filtering VMs.
type VMFilterOptions struct {
	Clusters          []string
	Datacenters       []string
	ConcernLabels     []string
	ConcernCategories []string
	Applications      []string
	OsConfigs         []string
	OsTools           []string
	Metadata          map[string][]string
}

// Folder represents a VM folder in the vCenter hierarchy.
type Folder struct {
	ID   string
	Name string
}

// BatchOperationResult represents the result of a batch operation on VMs.
type BatchOperationResult struct {
	Results []OperationResult
}

// OperationResult represents the result of an operation on a single VM.
type OperationResult struct {
	VMID  string
	Error error
}

// Succeeded returns the count of successful operations.
func (r *BatchOperationResult) Succeeded() int {
	count := 0
	for _, result := range r.Results {
		if result.Error == nil {
			count++
		}
	}
	return count
}

// Failed returns the count of failed operations.
func (r *BatchOperationResult) Failed() int {
	count := 0
	for _, result := range r.Results {
		if result.Error != nil {
			count++
		}
	}
	return count
}

// Failures returns only the failed operation results.
func (r *BatchOperationResult) Failures() []OperationResult {
	var failures []OperationResult
	for _, result := range r.Results {
		if result.Error != nil {
			failures = append(failures, result)
		}
	}
	return failures
}
