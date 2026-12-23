package v2

import (
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kubev2v/migration-planner-common/estimations/estimation"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/util"
	"github.com/kubev2v/assisted-migration-agent/pkg/converters"
)

// diskGeometryFunctionName is the wire name of the only predicate a rule
// condition can call. The storage layer adds the mode as a suffix.
const diskGeometryFunctionName = "disk_geometry"

// CredsFromAPI converts a VcenterCredentials API type to models.Credentials.
func CredsFromAPI(v VcenterCredentials) (models.Credentials, error) {
	c := models.Credentials{
		URL:      v.Url,
		Username: v.Username,
		Password: v.Password,
	}
	if v.Cacert != nil {
		if v.SkipTls != nil && *v.SkipTls {
			return models.Credentials{}, errors.New("skipTls and cacert are mutually exclusive")
		}
		pemBytes := []byte(*v.Cacert)
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return models.Credentials{}, errors.New("cacert: no valid PEM certificates found")
		}
		c.CACert = pemBytes
	} else {
		// no cacert: default to skip-verify for backwards compat unless explicitly false
		c.SkipTLS = v.SkipTls == nil || *v.SkipTls
	}
	return c, nil
}

func (a *AgentStatus) FromModel(m models.AgentStatus) {
	switch m.Console.Current {
	case models.ConsoleStatusConnected:
		a.ConsoleConnection.Status = ConsoleConnectionStatusConnected
	case models.ConsoleStatusDisconnected:
		a.ConsoleConnection.Status = ConsoleConnectionStatusDisconnected
	}
	if m.Console.Error != nil {
		err := m.Console.Error.Error()
		a.ConsoleConnection.Error = &err
	}
	a.Mode = AgentStatusMode(m.Console.Target)

	noRvtoolMode := false
	a.RvtoolsModeEnabled = &noRvtoolMode
	s := m.ImageUpgradeStatus
	a.ImageUpgradeStatus = ImageUpgradeStatus{
		CurrentVersion: s.CurrentVersion,
		Upload:         ImageUploadStatus{State: ImageUploadStatusState(s.Upload.State), LastError: s.Upload.LastError},
		UpgradeError:   s.UpgradeError,
	}
	if l := s.Latest; l != nil {
		a.ImageUpgradeStatus.Latest = &ImageUpgradeLatest{
			UpdateAvailable: l.UpdateAvailable, LatestVersion: l.LatestVersion, MeetsMinimumVersion: l.MeetsMinimumVersion, Reason: l.Reason,
		}
	}
	if s.Upgrade != nil {
		r := s.Upgrade
		a.ImageUpgradeStatus.Upgrade = &ImageUpgradeResult{
			File: r.File, Outcome: ImageUpgradeResultOutcome(r.Result), Time: r.Time,
			Error: &r.Error, ErrorStage: &r.ErrorStage,
		}
		if r.RunningImage != nil {
			a.ImageUpgradeStatus.Upgrade.RunningImage = &ImageUpgradeImage{Version: r.RunningImage.Version, Digest: r.RunningImage.Digest}
		}
		if r.LastSuccessfulUpdate != nil {
			u := r.LastSuccessfulUpdate
			a.ImageUpgradeStatus.Upgrade.LastSuccessfulUpdate = &SuccessfulImageUpgrade{Version: u.Version, Digest: u.Digest, Time: u.Time}
		}
	}
}

// NewVirtualMachineFromSummary converts a models.VirtualMachineSummary to a v2 VirtualMachine.
func NewVirtualMachineFromSummary(vm models.VirtualMachineSummary) VirtualMachine {
	metadata := vm.Metadata
	if metadata == nil {
		metadata = make(map[string][]string)
	}

	result := VirtualMachine{
		Id:                vm.ID,
		Name:              vm.Name,
		VCenterID:         vm.VCenterID,
		VCenterState:      vm.PowerState,
		Cluster:           vm.Cluster,
		Datacenter:        vm.Datacenter,
		DiskSize:          vm.DiskSize,
		Memory:            int64(vm.Memory),
		IssueCount:        vm.IssueCount,
		Metadata:          &metadata,
		Migratable:        &vm.IsMigratable,
		Template:          &vm.IsTemplate,
		MigrationExcluded: &vm.MigrationExcluded,
	}

	if len(vm.SharedDisks) > 0 {
		result.SharedDisks = &vm.SharedDisks
	}

	if len(vm.Groups) > 0 {
		result.Groups = &vm.Groups
	}
	if len(vm.Labels) > 0 {
		result.Labels = &vm.Labels
	}

	if vm.InspectionStatus.State != models.InspectionStateNotStarted {
		s := NewInspectionStatus(vm.InspectionStatus)
		result.InspectionStatus = &s
	}
	if vm.InspectionConcernCount > 0 {
		result.InspectionConcernCount = &vm.InspectionConcernCount
	}

	result.UtilizationCpuP95 = vm.UtilizationCpuP95
	result.UtilizationMemP95 = vm.UtilizationMemP95
	result.UtilizationCpuMax = vm.UtilizationCpuMax
	result.UtilizationMemMax = vm.UtilizationMemMax
	result.UtilizationDisk = vm.UtilizationDisk
	result.UtilizationConfidence = vm.UtilizationConfidence

	if vm.GuestName != "" {
		result.GuestName = &vm.GuestName
	}
	if vm.GuestNameFromVmwareTools != "" {
		result.GuestNameFromVmwareTools = &vm.GuestNameFromVmwareTools
	}

	return result
}

func NewDiskInventoryEntry(disk models.DiskInventoryEntry) DiskInventoryEntry {
	entry := DiskInventoryEntry{
		VCenterID: disk.VCenterID,
		Capacity:  disk.CapacityMiB * 1024 * 1024,
		Rdm:       disk.RDM,
		File:      disk.File,
		Name:      util.DiskFileName(disk.File),
		Members:   sharedDiskMembersFromModel(disk.Members),
	}
	if disk.DatastoreID != "" {
		entry.DatastoreId = &disk.DatastoreID
	}
	if disk.DatastoreName != "" {
		entry.DatastoreName = &disk.DatastoreName
	}

	return entry
}

func sharedDiskMembersFromModel(source []models.SharedDiskMember) []SharedDiskMember {
	members := make([]SharedDiskMember, 0, len(source))
	for _, member := range source {
		members = append(members, SharedDiskMember{
			VmId:       member.VMID,
			Name:       member.Name,
			Cluster:    member.Cluster,
			PowerState: member.PowerState,
			Attachment: SharedDiskAttachment{File: member.File, Bus: member.Bus, Mode: member.Mode},
		})
	}

	return members
}

// NewVirtualMachineDetailFromModel converts a models.VM to a v2 VirtualMachineDetail.
func NewVirtualMachineDetailFromModel(vm models.VM) VirtualMachineDetail {
	details := VirtualMachineDetail{
		NicCount:        vm.NICCount,
		Id:              vm.ID,
		Name:            vm.Name,
		VCenterID:       vm.VCenterID,
		PowerState:      vm.PowerState,
		ConnectionState: vm.ConnectionState,
		CpuCount:        vm.CpuCount,
		CoresPerSocket:  vm.CoresPerSocket,
		MemoryMB:        vm.MemoryMB,
		Disks:           make([]VirtualMachineDisk, 0, len(vm.Disks)),
		Nics:            make([]VirtualMachineNIC, 0, len(vm.NICs)),
	}

	hostNICs := make([]HostPhysicalNIC, 0, len(vm.HostPhysicalNICs))

	for _, nic := range vm.HostPhysicalNICs {
		item := HostPhysicalNIC{
			Id:            nic.ID,
			LinkSpeedMbps: nic.LinkSpeedMbps,
			Make:          nic.Make,
			Model:         nic.Model,
		}

		if len(nic.Connections) > 0 {
			connections := make([]PhysicalNICConnection, 0, len(nic.Connections))

			for _, connection := range nic.Connections {
				connections = append(connections, PhysicalNICConnection{
					SwitchName:         connection.SwitchName,
					SwitchId:           connection.SwitchID,
					SwitchType:         connection.SwitchType,
					UplinkName:         connection.UplinkName,
					UplinkPortKey:      connection.UplinkPortKey,
					UplinkPortGroupKey: connection.UplinkPortGroupKey,
				})
			}

			item.Connections = &connections
		}

		hostNICs = append(hostNICs, item)
	}

	details.HostPhysicalNics = &hostNICs

	policies := make([]HostNetworkPolicy, 0, len(vm.HostNetworkPolicies))

	for _, policy := range vm.HostNetworkPolicies {
		item := HostNetworkPolicy{
			SwitchName:    policy.SwitchName,
			SwitchId:      policy.SwitchID,
			SwitchType:    policy.SwitchType,
			PortGroupName: policy.PortGroupName,
			PortGroupId:   policy.PortGroupID,
		}

		if policy.Teaming != nil {
			item.Teaming = &NetworkTeamingPolicy{
				Policy:               policy.Teaming.Policy,
				Inherited:            policy.Teaming.Inherited,
				PolicyInherited:      policy.Teaming.PolicyInherited,
				UplinkOrderInherited: policy.Teaming.UplinkOrderInherited,
				ActiveUplinks:        policy.Teaming.ActiveUplinks,
				StandbyUplinks:       policy.Teaming.StandbyUplinks,
			}
		}

		if policy.LACPGroups != nil {
			groups := make([]LACPGroup, 0, len(*policy.LACPGroups))

			for _, group := range *policy.LACPGroups {
				groups = append(groups, LACPGroup{
					Name:                 group.Name,
					Mode:                 group.Mode,
					LoadBalanceAlgorithm: group.LoadBalanceAlgorithm,
				})
			}

			item.LacpGroups = &groups
		}

		policies = append(policies, item)
	}

	details.HostNetworkPolicies = &policies

	if vm.Annotation != "" {
		details.Annotation = &vm.Annotation
	}

	interfaces := make([]VMkernelInterface, 0, len(vm.HostVMkernelInterfaces))
	for _, iface := range vm.HostVMkernelInterfaces {
		item := VMkernelInterface{
			Device: iface.Device,
			Mtu:    iface.MTU,
		}

		if iface.PortGroupRef != "" {
			item.PortGroupRef = &iface.PortGroupRef
		}

		item.PortGroup = newNetworkPortGroup(iface.PortGroup)
		interfaces = append(interfaces, item)
	}

	details.HostVmkernelInterfaces = &interfaces

	if vm.UUID != "" {
		details.Uuid = &vm.UUID
	}
	if vm.Firmware != "" {
		details.Firmware = &vm.Firmware
	}
	if vm.Host != "" {
		details.Host = &vm.Host
	}
	if vm.Datacenter != "" {
		details.Datacenter = &vm.Datacenter
	}
	if vm.Cluster != "" {
		details.Cluster = &vm.Cluster
	}
	if vm.Folder != "" {
		details.Folder = &vm.Folder
	}
	if vm.GuestName != "" {
		details.GuestName = &vm.GuestName
	}
	if vm.GuestID != "" {
		details.GuestId = &vm.GuestID
	}
	if vm.HostName != "" {
		details.HostName = &vm.HostName
	}
	if vm.IPAddress != "" {
		details.IpAddress = &vm.IPAddress
	}
	if vm.StorageUsed > 0 {
		details.StorageUsed = &vm.StorageUsed
	}
	if vm.ToolsStatus != "" {
		details.ToolsStatus = &vm.ToolsStatus
	}
	if vm.ToolsRunningStatus != "" {
		details.ToolsRunningStatus = &vm.ToolsRunningStatus
	}
	if len(vm.CpuAffinity) > 0 {
		details.CpuAffinity = &vm.CpuAffinity
	}

	details.Template = &vm.IsTemplate
	details.Migratable = &vm.IsMigratable
	details.MigrationExcluded = &vm.MigrationExcluded
	if vm.InspectionStatus.State != models.InspectionStateNotStarted {
		s := NewInspectionStatus(vm.InspectionStatus)
		details.InspectionStatus = &s
	}
	details.FaultToleranceEnabled = &vm.FaultToleranceEnabled
	details.NestedHVEnabled = &vm.NestedHVEnabled
	if len(vm.Labels) > 0 {
		details.Labels = &vm.Labels
	}
	metadata := vm.Metadata
	if metadata == nil {
		metadata = make(map[string][]string)
	}
	details.Metadata = &metadata

	if len(vm.GuestDisks) > 0 {
		guestDisks := make([]GuestDisk, 0, len(vm.GuestDisks))
		for _, d := range vm.GuestDisks {
			disk := GuestDisk{DiskPath: d.DiskPath}
			if d.FilesystemType != "" {
				filesystem := d.FilesystemType
				disk.FilesystemType = &filesystem
			}
			if d.Capacity != nil {
				capacity := *d.Capacity * 1048576
				disk.Capacity = &capacity
			}
			if d.FreeSpace != nil {
				free := *d.FreeSpace * 1048576
				disk.FreeSpace = &free
			}
			if d.UsedSpace != nil {
				used := *d.UsedSpace * 1048576
				disk.UsedSpace = &used
			}
			guestDisks = append(guestDisks, disk)
		}
		details.GuestDisks = &guestDisks
	}

	for _, d := range vm.Disks {
		capacityBytes := d.Capacity * 1024 * 1024
		disk := VirtualMachineDisk{
			File:            &d.File,
			Name:            util.DiskFileName(d.File),
			Capacity:        &capacityBytes,
			Shared:          &d.Shared,
			Rdm:             &d.RDM,
			Bus:             &d.Bus,
			Mode:            &d.Mode,
			ThinProvisioned: d.ThinProvisioned,
			EagerlyScrubbed: d.EagerlyScrubbed,
		}

		if len(d.Members) > 0 {
			members := sharedDiskMembersFromModel(d.Members)
			disk.Members = &members
		}

		if d.RDM && d.RDMBacking != nil {
			backing := RDMBacking{}

			if d.RDMBacking.LunUUID != "" {
				backing.LunUuid = &d.RDMBacking.LunUUID
			}

			if d.RDMBacking.DeviceName != "" {
				backing.DeviceName = &d.RDMBacking.DeviceName
			}

			if d.RDMBacking.BackingUUID != "" {
				backing.BackingUuid = &d.RDMBacking.BackingUUID
			}

			mode := RDMBackingCompatibilityMode(d.RDMBacking.CompatibilityMode)
			if mode == "" {
				mode = RDMBackingCompatibilityModeUnknown
			}
			backing.CompatibilityMode = &mode

			if d.RDMBacking.HostLun != nil {
				hostLun := RDMHostLun{HostId: d.RDMBacking.HostLun.HostID}

				if d.RDMBacking.HostLun.Key != "" {
					hostLun.Key = &d.RDMBacking.HostLun.Key
				}

				if d.RDMBacking.HostLun.CanonicalName != "" {
					hostLun.CanonicalName = &d.RDMBacking.HostLun.CanonicalName
				}

				if d.RDMBacking.HostLun.LunUUID != "" {
					hostLun.LunUuid = &d.RDMBacking.HostLun.LunUUID
				}

				backing.HostLun = &hostLun
			}

			disk.RdmBacking = &backing
		}
		if d.Key != 0 {
			key := d.Key
			disk.Key = &key
		}
		if d.Datastore != nil {
			datastore := VirtualMachineDatastore{}
			if d.Datastore.ID != "" {
				datastore.Id = &d.Datastore.ID
			}
			if d.Datastore.Name != "" {
				datastore.Name = &d.Datastore.Name
			}
			if d.Datastore.Type != "" {
				datastore.Type = &d.Datastore.Type
			}
			if d.Datastore.FilesystemType != "" {
				datastore.FilesystemType = &d.Datastore.FilesystemType
			}
			if d.Datastore.FilesystemMajorVersion > 0 {
				datastore.FilesystemMajorVersion = &d.Datastore.FilesystemMajorVersion
			}
			if d.Datastore.ProtocolType != "" {
				datastore.ProtocolType = &d.Datastore.ProtocolType
			}
			if d.Datastore.StorageProtocol != "" {
				datastore.StorageProtocol = &d.Datastore.StorageProtocol
			}
			if len(d.Datastore.BackingDeviceIDs) > 0 {
				backingDeviceIDs := append([]string(nil), d.Datastore.BackingDeviceIDs...)
				datastore.BackingDeviceIds = &backingDeviceIDs
			}
			datastore.StorageArrays = converters.StorageArraysToAPI(d.Datastore.StorageArrays)
			if d.Datastore.StorageContainerID != "" {
				datastore.StorageContainerId = &d.Datastore.StorageContainerID
			}
			if d.Datastore.Vendor != "" {
				datastore.Vendor = &d.Datastore.Vendor
			}
			if d.Datastore.Model != "" {
				datastore.Model = &d.Datastore.Model
			}
			disk.Datastore = &datastore
		}
		details.Disks = append(details.Disks, disk)
	}

	for _, n := range vm.NICs {
		ipv4 := append([]string{}, n.IPv4Addresses...)
		ipv6 := append([]string{}, n.IPv6Addresses...)
		nic := VirtualMachineNIC{
			Label:           n.Label,
			Connected:       n.Connected,
			StartsConnected: n.StartsConnected,
			Adapter:         &n.Adapter,
			Mac:             &n.MAC,
			Network:         &n.Network,
			Index:           &n.Index,
			VlanId:          &n.VlanID,
			Ipv4Addresses:   &ipv4,
			Ipv6Addresses:   &ipv6,
		}
		nic.PortGroup = newNetworkPortGroup(n.PortGroup)

		details.Nics = append(details.Nics, nic)
	}

	if len(vm.Devices) > 0 {
		devices := make([]VirtualMachineDevice, 0, len(vm.Devices))
		for _, d := range vm.Devices {
			devices = append(devices, VirtualMachineDevice{Kind: &d.Kind})
		}
		details.Devices = &devices
	}

	if len(vm.InspectionConcerns) > 0 {
		concerns := make([]VirtualMachineInspectionConcern, 0, len(vm.InspectionConcerns))
		for _, co := range vm.InspectionConcerns {
			concerns = append(concerns, VirtualMachineInspectionConcern{
				Category: co.Category,
				Label:    co.Label,
				Message:  co.Msg,
			})
		}
		details.Inspection = &VirtualMachineInspectionResults{Concerns: &concerns}
	}

	if len(vm.Issues) > 0 {
		issues := make([]VirtualMachineIssue, 0, len(vm.Issues))
		for _, issue := range vm.Issues {
			description := issue.Description
			if description == "" {
				description = issue.Label
			}
			issues = append(issues, VirtualMachineIssue{
				Label:       issue.Label,
				Category:    VirtualMachineIssueCategory(issue.Category),
				Description: description,
			})
		}
		details.Issues = &issues
	}

	if vm.Utilization != nil {
		u := NewVmUtilizationDetailsFromModel(*vm.Utilization)
		details.Utilization = &u
	}

	if len(vm.GuestApps) > 0 {
		apps := make([]Process, 0, len(vm.GuestApps))
		for _, g := range vm.GuestApps {
			app := Process{Name: g.Name}
			if g.Version != "" {
				app.Version = &g.Version
			}
			apps = append(apps, app)
		}
		details.Processes = &apps
	}

	if len(vm.AppProducts) > 0 {
		products := make([]Product, 0, len(vm.AppProducts))
		for _, p := range vm.AppProducts {
			products = append(products, Product{
				Key:         p.Key,
				ClassId:     optionalString(p.ClassId),
				InstanceId:  optionalString(p.InstanceId),
				Name:        optionalString(p.Name),
				Vendor:      optionalString(p.Vendor),
				Version:     optionalString(p.Version),
				FullVersion: optionalString(p.FullVersion),
				VendorUrl:   optionalString(p.VendorUrl),
				ProductUrl:  optionalString(p.ProductUrl),
				AppUrl:      optionalString(p.AppUrl),
			})
		}
		details.Products = &products
	}

	return details
}

func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func NewCollectionFromDatabase(db *store.Database) Collection {
	name := strings.TrimSuffix(db.Path, filepath.Ext(db.Path))
	return Collection{
		Id:        db.ID,
		Name:      name,
		CreatedAt: db.CreatedAt,
	}
}

// NewCollectorStatus converts a models.CollectorStatus to a v2 CollectorStatus.
func NewCollectorStatus(status models.CollectorStatus) CollectorStatus {
	var c CollectorStatus

	switch status.State {
	case models.CollectorStateReady:
		c.Status = CollectorStatusStatusReady
	case models.CollectorStateConnecting:
		c.Status = CollectorStatusStatusConnecting
		// TODO: fix rightsizing status
	case models.CollectorStateCollecting:
		c.Status = CollectorStatusStatusCollecting
	case models.CollectorStateApplianceDetection:
		c.Status = CollectorStatusStatusCollecting
	case models.CollectorStateMetricsCollecting:
		c.Status = CollectorStatusMetricsCollecting
	case models.CollectorStateParsing:
		c.Status = CollectorStatusStatusParsing
	case models.CollectorStateCollected:
		c.Status = CollectorStatusStatusCollected
	case models.CollectorStateError:
		c.Status = CollectorStatusStatusError
	default:
		c.Status = CollectorStatusStatusConnecting
	}

	if status.Error != nil {
		e := status.Error.Error()
		c.Error = &e
	}

	return c
}

// NewInspectionStatus converts a models.InspectionStatus to a v2 InspectionStatus.
func NewInspectionStatus(status models.InspectionStatus) InspectionStatus {
	var s InspectionStatus
	switch status.State.Value() {
	case models.InspectionStatePending.Value():
		s.State = InspectionStatusStatePending
	case models.InspectionStateRunning.Value():
		s.State = InspectionStatusStateRunning
	case models.InspectionStateCompleted.Value():
		s.State = InspectionStatusStateCompleted
	case models.InspectionStateCanceled.Value():
		s.State = InspectionStatusStateCanceled
	case models.InspectionStateError.Value():
		s.State = InspectionStatusStateError
	}

	if status.Details != "" {
		s.Details = &status.Details
	}
	if status.Error != nil {
		err := status.Error.Error()
		s.Error = &err
	}

	return s
}

// NewRightsizingClusterUtilizationFromModel converts a models.RightsizingClusterUtilization to the API type.
func NewRightsizingClusterUtilizationFromModel(c models.RightsizingClusterUtilization) RightsizingClusterUtilization {
	return RightsizingClusterUtilization{
		ClusterId:                c.ClusterID,
		ClusterName:              c.ClusterName,
		VmCount:                  c.VMCount,
		CpuAvg:                   c.CpuAvg,
		CpuP95:                   c.CpuP95,
		CpuMax:                   c.CpuMax,
		MemAvg:                   c.MemAvg,
		MemP95:                   c.MemP95,
		MemMax:                   c.MemMax,
		Disk:                     c.Disk,
		Confidence:               c.Confidence,
		TotalProvisionedCpus:     int(c.TotalProvisionedCpus),
		TotalProvisionedMemoryMb: int(c.TotalProvisionedMemoryMb),
		TotalProvisionedDiskKb:   c.TotalProvisionedDiskKb,
	}
}

// NewVmUtilizationDetailsFromModel converts a models.VmUtilizationDetails to the API type.
func NewVmUtilizationDetailsFromModel(d models.VmUtilizationDetails) VmUtilizationDetails {
	return VmUtilizationDetails{
		Moid:                d.MOID,
		VmName:              d.VMName,
		ProvisionedCpus:     d.ProvisionedCpus,
		ProvisionedMemoryMb: d.ProvisionedMemoryMb,
		ProvisionedDiskKb:   d.ProvisionedDiskKb,
		CpuAvg:              d.CpuAvg,
		CpuP95:              d.CpuP95,
		CpuMax:              d.CpuMax,
		CpuLatest:           d.CpuLatest,
		MemAvg:              d.MemAvg,
		MemP95:              d.MemP95,
		MemMax:              d.MemMax,
		MemLatest:           d.MemLatest,
		Disk:                d.Disk,
		Confidence:          d.Confidence,
	}
}

func NewInspectorStatusFromModel(s models.InspectorStatus) InspectorStatus {
	switch s.State {
	case models.InspectorStateRunning:
		return InspectorStatus{State: InspectorStatusStateRunning}
	default:
		return InspectorStatus{State: InspectorStatusStateReady}
	}
}

// NewForecasterStatusFromModel converts a models.ForecasterStatus to the API type.
func NewForecasterStatusFromModel(s models.ForecasterStatus) ForecasterStatus {
	pairs := make([]ForecastPairStatus, len(s.Pairs))
	for i, p := range s.Pairs {
		pairs[i] = ForecastPairStatus{
			State:           ForecastPairStatusState(p.State),
			PairName:        p.PairName,
			SourceDatastore: p.SourceDatastore,
			TargetDatastore: p.TargetDatastore,
			CompletedRuns:   p.CompletedRuns,
			TotalRuns:       p.TotalRuns,
		}
		if p.Host != "" {
			pairs[i].Host = &p.Host
		}
		if p.PrepBytesTotal > 0 {
			pairs[i].PrepBytesTotal = &p.PrepBytesTotal
		}
		if p.PrepBytesUploaded > 0 {
			pairs[i].PrepBytesUploaded = &p.PrepBytesUploaded
		}
		if p.Error != nil {
			e := p.Error.Error()
			pairs[i].Error = &e
		}
	}
	return ForecasterStatus{
		State: ForecasterStatusState(s.State),
		Pairs: pairs,
	}
}

// NewBenchmarkRunFromModel converts a models.BenchmarkRun to the API type.
func NewBenchmarkRunFromModel(r models.BenchmarkRun) BenchmarkRun {
	run := BenchmarkRun{
		Id:              r.ID,
		SessionId:       r.SessionID,
		PairName:        r.PairName,
		SourceDatastore: r.SourceDS,
		TargetDatastore: r.TargetDS,
		Iteration:       r.Iteration,
		DiskSizeGb:      r.DiskSizeGB,
		DurationSec:     r.DurationSec,
		ThroughputMBps:  r.ThroughputMBps,
		Method:          r.Method,
		CreatedAt:       r.CreatedAt,
	}
	if r.PrepDurationSec > 0 {
		run.PrepDurationSec = &r.PrepDurationSec
	}
	if r.Error != "" {
		run.Error = &r.Error
	}
	return run
}

// NewBenchmarkRunsFromModel converts a slice of models.BenchmarkRun to API types.
func NewBenchmarkRunsFromModel(runs []models.BenchmarkRun) []BenchmarkRun {
	out := make([]BenchmarkRun, len(runs))
	for i, r := range runs {
		out[i] = NewBenchmarkRunFromModel(r)
	}
	return out
}

// NewForecastStatsFromModel converts a models.ForecastStats to the API type.
func NewForecastStatsFromModel(s models.ForecastStats) ForecastStats {
	return ForecastStats{
		PairName:    s.PairName,
		SampleCount: s.SampleCount,
		MeanMBps:    s.MeanMBps,
		MedianMBps:  s.MedianMBps,
		MinMBps:     s.MinMBps,
		MaxMBps:     s.MaxMBps,
		StdDevMBps:  s.StdDevMBps,
		Ci95Lower:   s.CI95Lower,
		Ci95Upper:   s.CI95Upper,
		EstPer1TB: EstimateRange{
			BestCase:  s.EstPer1TB.BestCase.String(),
			Expected:  s.EstPer1TB.Expected.String(),
			WorstCase: s.EstPer1TB.WorstCase.String(),
		},
	}
}

// NewDatastorePairsFromAPI converts API DatastorePairRequest types to model types.
func NewDatastorePairsFromAPI(pairs []DatastorePairRequest) []models.DatastorePair {
	out := make([]models.DatastorePair, len(pairs))
	for i, p := range pairs {
		out[i] = models.DatastorePair{
			Name:            p.Name,
			SourceDatastore: p.SourceDatastore,
			TargetDatastore: p.TargetDatastore,
		}
		if p.Host != nil {
			out[i].Host = *p.Host
		}
	}
	return out
}

// NewDatastoreDetailFromModel converts a models.DatastoreDetail to the API type.
func NewDatastoreDetailFromModel(d models.DatastoreDetail) DatastoreDetail {
	detail := DatastoreDetail{
		Name:       d.Name,
		Type:       d.Type,
		CapacityGb: d.CapacityGB,
		FreeGb:     d.FreeGB,
	}
	if d.StorageVendor != "" {
		detail.StorageVendor = &d.StorageVendor
	}
	if d.StorageModel != "" {
		detail.StorageModel = &d.StorageModel
	}
	if d.StorageArrayID != "" {
		detail.StorageArrayId = &d.StorageArrayID
	}
	if len(d.NAADevices) > 0 {
		detail.NaaDevices = &d.NAADevices
	}
	if len(d.Capabilities) > 0 {
		detail.Capabilities = &d.Capabilities
	}
	return detail
}

// NewDatastoreDetailsFromModel converts a slice of models.DatastoreDetail to API types.
func NewDatastoreDetailsFromModel(details []models.DatastoreDetail) []DatastoreDetail {
	out := make([]DatastoreDetail, len(details))
	for i, d := range details {
		out[i] = NewDatastoreDetailFromModel(d)
	}
	return out
}

// NewPairCapabilityFromModel converts a models.PairCapability to the API type.
func NewPairCapabilityFromModel(p models.PairCapability) PairCapability {
	return PairCapability{
		PairName:        p.PairName,
		SourceDatastore: p.SourceDatastore,
		TargetDatastore: p.TargetDatastore,
		Capabilities:    p.Capabilities,
	}
}

// NewPairCapabilitiesFromModel converts a slice of models.PairCapability to API types.
func NewPairCapabilitiesFromModel(caps []models.PairCapability) []PairCapability {
	out := make([]PairCapability, len(caps))
	for i, c := range caps {
		out[i] = NewPairCapabilityFromModel(c)
	}
	return out
}

// NewGroupFromModel converts a models.Group to a v2 Group.
func NewGroupFromModel(g models.Group) Group {
	createdAt := g.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	updatedAt := g.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now()
	}
	group := Group{
		Id:        g.ID.String(),
		Name:      g.Name,
		Filter:    g.Filter,
		CreatedAt: &createdAt,
		UpdatedAt: &updatedAt,
	}
	if g.Description != "" {
		group.Description = &g.Description
	}
	if g.VmCount > 0 {
		group.VmCount = &g.VmCount
	}
	return group
}

func comparisonDiffEntry(e models.ComparisonDiffEntry) ComparisonDiffEntry {
	onlyInA := e.OnlyInA
	onlyInB := e.OnlyInB
	return ComparisonDiffEntry{Delta: e.Delta, OnlyInA: &onlyInA, OnlyInB: &onlyInB}
}

func comparisonDiffEntryDeltaOnly(e models.ComparisonDiffEntry) ComparisonDiffEntry {
	// Clusters has no per-VM identity; OnlyInA/OnlyInB do not apply.
	return ComparisonDiffEntry{Delta: e.Delta}
}

func collectionAggregateFromModel(a models.CollectionAggregate) CollectionAggregate {
	return CollectionAggregate{
		Id:            a.ID,
		CreatedAt:     a.CreatedAt,
		TotalVMs:      a.TotalVMs,
		Migratable:    a.Migratable,
		NonMigratable: a.NonMigratable,
		Clusters:      a.Clusters,
	}
}

// NewCollectionComparisonSummaryFromModel converts a models.ComparisonSummary to the V2 API type.
func NewCollectionComparisonSummaryFromModel(s models.ComparisonSummary) CollectionComparisonSummary {
	return CollectionComparisonSummary{
		Collections: []CollectionAggregate{collectionAggregateFromModel(s.A), collectionAggregateFromModel(s.B)},
		Diff: struct {
			Clusters      ComparisonDiffEntry `json:"clusters"`
			Migratable    ComparisonDiffEntry `json:"migratable"`
			NonMigratable ComparisonDiffEntry `json:"nonMigratable"`
			TotalVMs      ComparisonDiffEntry `json:"totalVMs"`
		}{
			TotalVMs:      comparisonDiffEntry(s.TotalVMs),
			Migratable:    comparisonDiffEntry(s.Migratable),
			NonMigratable: comparisonDiffEntry(s.NonMigratable),
			Clusters:      comparisonDiffEntryDeltaOnly(s.Clusters),
		},
	}
}

// NewCollectionComparisonDiffFromModel converts a models.ComparisonDiff to the V2 API type.
func NewCollectionComparisonDiffFromModel(d models.ComparisonDiff) CollectionComparisonDiff {
	toPage := func(p models.ComparisonDiffPage) ComparisonDiffPage {
		vmIds := p.VMIDs
		if vmIds == nil {
			vmIds = []string{}
		}
		return ComparisonDiffPage{
			Total:     p.Total,
			Page:      p.Page,
			PageCount: p.PageCount,
			VmIds:     vmIds,
		}
	}
	return CollectionComparisonDiff{
		Dimension: CollectionComparisonDiffDimension(d.Dimension),
		OnlyInA:   toPage(d.OnlyInA),
		OnlyInB:   toPage(d.OnlyInB),
	}
}

func NewApplicationList(apps []models.ApplicationOverview) []ApplicationOverview {
	apiApps := make([]ApplicationOverview, 0, len(apps))
	for _, app := range apps {
		vms := make([]ApplicationVM, 0, len(app.VMs))
		for _, vm := range app.VMs {
			vms = append(vms, ApplicationVM{Id: vm.ID, Name: vm.Name})
		}
		confidence := app.Confidence
		apiApp := ApplicationOverview{
			Name:        app.Name,
			Description: app.Description,
			Vendor:      app.Vendor,
			Category:    app.Category,
			Confidence:  &confidence,
			VmCount:     app.VMCount,
			Vms:         vms,
		}
		if app.ContainerizationCandidate {
			candidate := true
			apiApp.ContainerizationCandidate = &candidate
		}
		apiApps = append(apiApps, apiApp)
	}

	return apiApps
}

// NewApplianceList renders one page of detected appliances. The page math is the
// caller's, so total and page count are passed in as they were requested.
func NewApplianceList(appliances []models.DetectedAppliance, total, page, pageCount int) ApplianceEvidenceListResponse {
	apiAppliances := make([]ApplianceEvidence, 0, len(appliances))

	for _, appliance := range appliances {
		vms := make([]ApplianceVM, 0, len(appliance.VirtualMachines))

		for _, vm := range appliance.VirtualMachines {
			groups := make([]ApplianceVMGroup, 0, len(vm.Groups))

			for _, group := range vm.Groups {
				groups = append(groups, ApplianceVMGroup{Id: group.ID, Name: group.Name})
			}

			matchingRules := make([]ApplianceMatchingRule, 0, len(vm.MatchingRules))

			for _, rule := range vm.MatchingRules {
				matchingRules = append(matchingRules, ApplianceMatchingRule{
					RuleId: strconv.FormatInt(rule.RuleID, 10),
					Name:   rule.Name,
				})
			}

			vms = append(vms, ApplianceVM{
				Id:            vm.ID,
				Name:          vm.Name,
				Confidence:    applianceConfidence(vm.Confidence),
				Labels:        vm.Labels,
				Groups:        groups,
				MatchingRules: matchingRules,
			})
		}

		apiAppliances = append(apiAppliances, ApplianceEvidence{
			RuleId:             strconv.FormatInt(appliance.RuleID, 10),
			Name:               appliance.Name,
			Vendor:             appliance.Vendor,
			Category:           appliance.Category,
			Confidence:         applianceConfidence(appliance.Confidence),
			MigrationReadiness: applianceMigrationReadiness(appliance.OsvVerdict),
			VmCount:            len(vms),
			Vms:                vms,
		})
	}

	return ApplianceEvidenceListResponse{
		Appliances: apiAppliances,
		Total:      total,
		Page:       page,
		PageCount:  pageCount,
	}
}

// NewRuleEvaluationList renders one page of rule verdict counts. The counts are
// already aggregated by the store, so the list only renames them for the UI.
func NewRuleEvaluationList(page models.RuleEvaluationPage) RuleEvidenceListResponse {
	vms := make([]VMRuleEvidenceSummary, 0, len(page.VirtualMachines))

	for _, summary := range page.VirtualMachines {
		vms = append(vms, VMRuleEvidenceSummary{
			Id:             summary.VirtualMachineID,
			Name:           summary.VirtualMachineName,
			RuleEvaluation: newRuleEvaluationCounts(summary),
		})
	}

	return RuleEvidenceListResponse{
		VirtualMachines: vms,
		Total:           page.Total,
		Page:            page.Page,
		PageCount:       page.PageCount,
	}
}

// NewVMRuleEvaluation renders every rule verdict of one VM together with the
// conditions behind the verdict. A skipped rule has no conditions, so the field
// stays absent instead of rendering an empty list.
func NewVMRuleEvaluation(evaluation models.VMRuleEvaluation) VMRuleEvidenceResponse {
	rules := make([]RuleEvidence, 0, len(evaluation.Rules))

	for _, result := range evaluation.Rules {
		rule := RuleEvidence{
			RuleId: strconv.FormatInt(result.RuleID, 10),
			Name:   result.RuleName,
			Kind:   RuleEvidenceKindDefault,
			Result: ruleEvidenceResult(result.Status),
		}

		if result.RuleKind == models.CustomRule {
			rule.Kind = RuleEvidenceKindCustom
		}

		if result.Status != models.SkippedStatus {
			confidence := applianceConfidence(result.Confidence)
			minMatched := result.RuleMinMatches
			matchedConditions := 0
			for _, condition := range result.Conditions {
				if condition.Status == models.MatchedStatus {
					matchedConditions++
				}
			}

			totalConditions := len(result.Conditions)

			rule.Confidence = &confidence
			rule.MinMatched = &minMatched
			rule.MatchedConditions = &matchedConditions
			rule.TotalConditions = &totalConditions
		}

		if len(result.Conditions) > 0 {
			conditions := make([]RuleEvidenceCondition, 0, len(result.Conditions))

			for _, condition := range result.Conditions {
				conditions = append(conditions, RuleEvidenceCondition{
					Name:           condition.Name,
					Description:    condition.Description,
					Result:         ruleEvidenceConditionResult(condition.Status),
					CollectedValue: condition.VMValue,
				})
			}

			rule.Conditions = &conditions
		}

		rules = append(rules, rule)
	}

	return VMRuleEvidenceResponse{
		VirtualMachine: VMIdentity{
			Id:   evaluation.VirtualMachineID,
			Name: evaluation.VirtualMachineName,
		},
		RuleEvaluation: newRuleEvaluationCounts(evaluation.Summary),
		Rules:          rules,
	}
}

func newRuleEvaluationCounts(summary models.RuleEvaluationSummary) RuleEvaluationCounts {
	return RuleEvaluationCounts{
		TotalRuleCount:       summary.TotalRuleCount,
		MatchingRuleCount:    summary.MatchingRuleCount,
		UnmatchedRuleCount:   summary.UnmatchedRuleCount,
		MissingDataRuleCount: summary.MissingDataRuleCount,
		SkippedRuleCount:     summary.SkippedRuleCount,
	}
}

func ruleEvidenceResult(status models.StatusType) RuleEvidenceResult {
	switch status {
	case models.MatchedStatus:
		return RuleEvidenceResultMatched
	case models.DataUnavailableStatus:
		return RuleEvidenceResultDataUnavailable
	case models.SkippedStatus:
		return RuleEvidenceResultSkipped
	default:
		return RuleEvidenceResultDidNotMatch
	}
}

func ruleEvidenceConditionResult(status models.StatusType) RuleEvidenceConditionResult {
	switch status {
	case models.MatchedStatus:
		return RuleEvidenceConditionResultMatched
	case models.DataUnavailableStatus:
		return RuleEvidenceConditionResultDataUnavailable
	case models.NotEvaluatedStatus:
		return RuleEvidenceConditionResultNotEvaluated
	default:
		return RuleEvidenceConditionResultDidNotMatch
	}
}

// NewApplianceRuleFromModel converts a stored rule into its API shape. The rule
// ID is a database integer, so it is rendered as a decimal string.
//
// Only expression and disk geometry conditions have an API shape. A condition of
// any other shape is an error, because dropping it would leave the response
// describing a rule that does not exist.
// applianceConfidence maps the internal confidence level to the level the API
// reports. The percentage is a presentation detail, so it never leaves the agent.
func applianceConfidence(level models.ConfidenceLevel) ApplianceConfidence {
	switch level {
	case models.ConfidenceHighLevel:
		return ApplianceConfidenceHigh
	case models.ConfidenceMediumLevel:
		return ApplianceConfidenceMedium
	default:
		return ApplianceConfidenceLow
	}
}

// applianceMigrationReadiness derives readiness from the OSV verdict of the rule,
// because that is the only signal the agent has about the appliance.
func applianceMigrationReadiness(verdict models.OsvVerdict) ApplianceMigrationReadiness {
	switch verdict.MigrationReadiness() {
	case models.ReadinessSupported:
		return ApplianceMigrationReadinessSupported
	case models.ReadinessPreparationNeeded:
		return ApplianceMigrationReadinessPreparationNeeded
	case models.ReadinessNotSupported:
		return ApplianceMigrationReadinessNotSupported
	default:
		return ApplianceMigrationReadinessUnknown
	}
}

func NewApplianceRuleFromModel(rule models.Rule) (ApplianceRule, error) {
	id := strconv.FormatInt(rule.ID, 10)

	kind := ApplianceRuleKindDefault
	if rule.RuleKind == models.CustomRule {
		kind = ApplianceRuleKindCustom
	}

	osvVerdict := ApplianceRuleOsvVerdictUnknown
	switch rule.OsvVerdict {
	case models.OsvBlocked:
		osvVerdict = ApplianceRuleOsvVerdictBlocked
	case models.OsvConditional:
		osvVerdict = ApplianceRuleOsvVerdictConditional
	case models.OsvSupported:
		osvVerdict = ApplianceRuleOsvVerdictSupported
	}

	confidence := ApplianceRuleConfidenceLow
	switch rule.Confidence {
	case models.ConfidenceHighLevel:
		confidence = ApplianceRuleConfidenceHigh
	case models.ConfidenceMediumLevel:
		confidence = ApplianceRuleConfidenceMedium
	}

	conditions := make([]ApplianceRuleCondition, 0, len(rule.Conditions))

	for i, condition := range rule.Conditions {
		switch c := condition.(type) {
		case models.ExpressionCondition:
			expression := c.Expression
			conditions = append(conditions, ApplianceRuleCondition{
				Name:       c.Name,
				Expression: &expression,
			})

		case models.FuncCondition[models.DiskGeometry]:
			disks := make([]json.Number, 0, len(c.Data.Disks))
			for _, size := range c.Data.Disks {
				disks = append(disks, json.Number(strconv.FormatInt(size, 10)))
			}

			conditions = append(conditions, ApplianceRuleCondition{
				Name: c.Name,
				Function: &ApplianceRuleFunction{
					Name: diskGeometryFunctionName,
					DiskGeometry: &DiskGeometryCondition{
						Disks:        disks,
						Mode:         DiskGeometryConditionMode(c.Data.Mode),
						ToleranceMib: json.Number(strconv.Itoa(c.Data.Tolerance)),
					},
				},
			})

		default:
			return ApplianceRule{}, fmt.Errorf("rule %q: condition[%d] has type %T, which the API cannot express", rule.Name, i, condition)
		}
	}

	return ApplianceRule{
		Id:         &id,
		Name:       rule.Name,
		Vendor:     rule.Vendor,
		Category:   rule.Category,
		Kind:       kind,
		Active:     rule.Active,
		OsvVerdict: osvVerdict,
		Confidence: confidence,
		MinMatched: json.Number(strconv.Itoa(rule.MinMatches)),
		Conditions: conditions,
	}, nil
}

// NewRuleFromRequest converts an API request into a domain rule. The conditions
// are models.ConditionInput: the service resolves them against its condition
// registry, so an unknown condition or function name is only caught there.
func NewRuleFromRequest(req ApplianceRuleRequest) (models.Rule, error) {
	minMatched, err := req.MinMatched.Int64()
	if err != nil {
		return models.Rule{}, fmt.Errorf("minMatched must be an integer, got %q", req.MinMatched)
	}

	osvVerdict := models.OsvBlocked
	switch req.OsvVerdict {
	case ApplianceRuleRequestOsvVerdictConditional:
		osvVerdict = models.OsvConditional
	case ApplianceRuleRequestOsvVerdictSupported:
		osvVerdict = models.OsvSupported
	case ApplianceRuleRequestOsvVerdictUnknown:
		osvVerdict = models.OsvUnknown
	}

	confidence := models.ConfidenceLowerLevel
	switch req.Confidence {
	case ApplianceRuleRequestConfidenceHigh:
		confidence = models.ConfidenceHighLevel
	case ApplianceRuleRequestConfidenceMedium:
		confidence = models.ConfidenceMediumLevel
	}

	conditions := make([]any, 0, len(req.Conditions))

	for _, condition := range req.Conditions {
		input := models.ConditionInput{Name: condition.Name}

		if condition.Expression != nil {
			input.Expression = *condition.Expression
		}

		if condition.Function != nil {
			input.Function = &models.FunctionInput{Name: condition.Function.Name}

			if geometry := condition.Function.DiskGeometry; geometry != nil {
				disks := make([]int64, 0, len(geometry.Disks))
				for _, disk := range geometry.Disks {
					size, err := disk.Int64()
					if err != nil {
						return models.Rule{}, fmt.Errorf("disk size must be an integer, got %q", disk)
					}

					disks = append(disks, size)
				}

				tolerance, err := geometry.ToleranceMib.Int64()
				if err != nil {
					return models.Rule{}, fmt.Errorf("toleranceMib must be an integer, got %q", geometry.ToleranceMib)
				}

				input.Function.DiskGeometry = &models.DiskGeometry{
					Disks:     disks,
					Tolerance: int(tolerance),
					Mode:      models.DiskGeometryMode(geometry.Mode),
				}
			}
		}

		conditions = append(conditions, input)
	}

	return models.Rule{
		Name:       req.Name,
		Vendor:     req.Vendor,
		Category:   req.Category,
		Active:     req.Active == nil || *req.Active,
		RuleKind:   models.CustomRule,
		OsvVerdict: osvVerdict,
		Confidence: confidence,
		MinMatches: int(minMatched),
		Conditions: conditions,
	}, nil
}

// ToModel converts a ClusterRequirementsRequest to a models.ClusterRequirementsRequestForm.
func (r ClusterRequirementsRequest) ToModel() models.ClusterRequirementsRequestForm {
	form := models.ClusterRequirementsRequestForm{
		WorkerNodeCPU:           r.WorkerNodeCPU,
		WorkerNodeMemory:        r.WorkerNodeMemory,
		WorkerNodeThreads:       r.WorkerNodeThreads,
		ControlPlaneSchedulable: r.ControlPlaneSchedulable,
		ControlPlaneCPU:         r.ControlPlaneCPU,
		ControlPlaneMemory:      r.ControlPlaneMemory,
		HostedControlPlane:      r.HostedControlPlane,
		CompactMode:             r.CompactMode,
	}

	switch r.CpuOverCommitRatio {
	case CpuOneToOne:
		form.CPUOverCommitMultiplier = 1
	case CpuOneToTwo:
		form.CPUOverCommitMultiplier = 2
	case CpuOneToFour:
		form.CPUOverCommitMultiplier = 4
	case CpuOneToSix:
		form.CPUOverCommitMultiplier = 6
	case CpuOneToEight:
		form.CPUOverCommitMultiplier = 8
	}

	switch r.MemoryOverCommitRatio {
	case MemoryOneToOne:
		form.MemoryOverCommitMultiplier = 1
	case MemoryOneToTwo:
		form.MemoryOverCommitMultiplier = 2
	case MemoryOneToFour:
		form.MemoryOverCommitMultiplier = 4
	}

	if r.FilterExpression != nil {
		form.Expression = *r.FilterExpression
	}
	if r.ControlPlaneNodeCount != nil {
		count := int(*r.ControlPlaneNodeCount)
		form.ControlPlaneNodeCount = &count
	}

	return form
}

// NewClusterRequirementsResponseFromModel converts a models.ClusterRequirementsResponse to the API type.
func NewClusterRequirementsResponseFromModel(result models.ClusterRequirementsResponse) ClusterRequirementsResponse {
	response := ClusterRequirementsResponse{
		ClusterSizing: newClusterSizingFromModel(result.ClusterSizing),
		ResourceConsumption: SizingResourceConsumption{
			Cpu:    result.ResourceConsumption.CPU,
			Memory: result.ResourceConsumption.Memory,
		},
		InventoryTotals: InventoryTotals{
			TotalVMs:    result.InventoryTotals.TotalVMs,
			TotalCPU:    result.InventoryTotals.TotalCPU,
			TotalMemory: result.InventoryTotals.TotalMemory,
		},
	}

	if result.OptimizedSizing != nil {
		sizing := newClusterSizingFromModel(*result.OptimizedSizing)
		response.OptimizedSizing = &sizing
	}
	if result.Savings != nil {
		response.Savings = &Savings{
			NodesSaved:          result.Savings.NodesSaved,
			PercentageReduction: result.Savings.PercentageReduction,
			Description:         result.Savings.Description,
		}
	}
	if result.OptimizationStatus != nil {
		response.OptimizationStatus = &OptimizationStatus{
			Attempted: result.OptimizationStatus.Attempted,
			Reason:    OptimizationStatusReason(result.OptimizationStatus.Reason),
		}
	}
	if result.ResourceConsumption.Limits != nil {
		response.ResourceConsumption.Limits = &SizingResourceLimits{
			Cpu:    result.ResourceConsumption.Limits.CPU,
			Memory: result.ResourceConsumption.Limits.Memory,
		}
	}
	if result.ResourceConsumption.OverCommitRatio != nil {
		response.ResourceConsumption.OverCommitRatio = &SizingOverCommitRatio{
			Cpu:    result.ResourceConsumption.OverCommitRatio.CPU,
			Memory: result.ResourceConsumption.OverCommitRatio.Memory,
		}
	}

	return response
}

func newClusterSizingFromModel(sizing models.ClusterSizing) ClusterSizing {
	return ClusterSizing{
		TotalNodes:           sizing.TotalNodes,
		WorkerNodes:          sizing.WorkerNodes,
		ControlPlaneNodes:    sizing.ControlPlaneNodes,
		FailoverNodes:        sizing.FailoverNodes,
		TotalCPU:             sizing.TotalCPU,
		TotalMemory:          sizing.TotalMemory,
		CpuUtilizationMax:    sizing.CPUUtilizationMax,
		MemoryUtilizationMax: sizing.MemoryUtilizationMax,
		Confidence:           sizing.Confidence,
	}
}

// NewMigrationComplexityResponseFromModel converts a models.MigrationComplexityResult to the API type.
func NewMigrationComplexityResponseFromModel(result models.MigrationComplexityResult) MigrationComplexityResponse {
	response := MigrationComplexityResponse{
		ComplexityByDisk:   make([]ComplexityDiskScoreEntry, len(result.ComplexityByDisk)),
		ComplexityByOS:     make([]ComplexityOSScoreEntry, len(result.ComplexityByOS)),
		ComplexityByOSName: make([]ComplexityOSNameEntry, len(result.ComplexityByOSName)),
		DiskSizeRatings:    result.DiskSizeRatings,
		OsRatings:          result.OSRatings,
	}

	for i, entry := range result.ComplexityByDisk {
		response.ComplexityByDisk[i] = ComplexityDiskScoreEntry{
			Score:       entry.Score,
			VmCount:     entry.VMCount,
			TotalSizeTB: entry.TotalSizeTB,
		}
	}

	for i, entry := range result.ComplexityByOS {
		response.ComplexityByOS[i] = ComplexityOSScoreEntry{
			Score:   entry.Score,
			VmCount: entry.VMCount,
		}
	}

	for i, entry := range result.ComplexityByOSName {
		response.ComplexityByOSName[i] = ComplexityOSNameEntry{
			OsName:  entry.Name,
			Score:   entry.Score,
			VmCount: entry.VMCount,
		}
	}

	return response
}

// ToModel converts a MigrationEstimationRequest to the internal model.
func (r MigrationEstimationRequest) ToModel() models.MigrationEstimationRequestParams {
	var params models.MigrationEstimationRequestParams
	if r.FilterExpression != nil {
		params.Expression = *r.FilterExpression
	}
	if r.EstimationSchema != nil {
		params.Schemas = *r.EstimationSchema
	}
	if r.Params != nil {
		params.Parameters = make([]estimation.Param, 0, len(*r.Params))
		for key, value := range *r.Params {
			params.Parameters = append(params.Parameters, estimation.Param{Key: key, Value: value})
		}
	}
	return params
}

// NewMigrationEstimationResponseFromModel converts a models.MigrationEstimationResult to the API type.
func NewMigrationEstimationResponseFromModel(result models.MigrationEstimationResult) MigrationEstimationResponse {
	return MigrationEstimationResponse{
		Estimation:        newSchemaEstimations(result.Estimation),
		EstimationContext: newEstimationContext(result.EstimationContext),
	}
}

// NewMigrationEstimationByComplexityResponseFromModel converts a
// models.MigrationEstimationByComplexityResult to the API type.
func NewMigrationEstimationByComplexityResponseFromModel(result models.MigrationEstimationByComplexityResult) MigrationEstimationByComplexityResponse {
	entries := make([]OsDiskEstimationEntry, len(result.ComplexityByOSDisk))
	for i, bucket := range result.ComplexityByOSDisk {
		entries[i] = OsDiskEstimationEntry{
			Score:           bucket.Score,
			VmCount:         bucket.VMCount,
			TotalDiskSizeTB: float32(bucket.TotalSizeTB),
		}
		if bucket.Estimation != nil {
			estimates := newSchemaEstimations(bucket.Estimation)
			entries[i].Estimation = &estimates
		}
	}

	matrix := make(map[string]map[string]int, len(result.ComplexityMatrix))
	for osScore, diskScores := range result.ComplexityMatrix {
		inner := make(map[string]int, len(diskScores))
		for diskScore, combinedScore := range diskScores {
			inner[strconv.Itoa(diskScore)] = combinedScore
		}
		matrix[strconv.Itoa(osScore)] = inner
	}

	ctx := newEstimationContext(result.EstimationContext)
	return MigrationEstimationByComplexityResponse{
		ComplexityByOsDisk: entries,
		ComplexityMatrix:   matrix,
		EstimationContext:  &ctx,
	}
}

func newSchemaEstimations(results map[string]estimation.Result) map[string]SchemaEstimationResult {
	estimates := make(map[string]SchemaEstimationResult, len(results))
	for schema, result := range results {
		breakdown := make(map[string]EstimationDetail, len(result.Breakdown))
		for name, estimate := range result.Breakdown {
			detail := EstimationDetail{Reason: estimate.Reason}
			if estimate.IsRanged() {
				minDuration := estimate.MinDuration.String()
				maxDuration := estimate.MaxDuration.String()
				detail.MinDuration = &minDuration
				detail.MaxDuration = &maxDuration
			} else {
				duration := estimate.Duration.String()
				detail.Duration = &duration
			}
			breakdown[name] = detail
		}

		estimates[schema] = SchemaEstimationResult{
			MinTotalDuration: result.MinTotalDuration.String(),
			MaxTotalDuration: result.MaxTotalDuration.String(),
			Breakdown:        breakdown,
		}
	}
	return estimates
}

func newEstimationContext(ctx models.EstimationContext) EstimationContext {
	params := make(map[string]float32, len(ctx.Parameters))
	for _, param := range ctx.Parameters {
		switch value := param.Value.(type) {
		case float64:
			params[param.Key] = float32(value)
		case float32:
			params[param.Key] = value
		case int:
			params[param.Key] = float32(value)
		case int64:
			params[param.Key] = float32(value)
		}
	}
	return EstimationContext{Schemas: &ctx.Schemas, Params: &params}
}

func newNetworkPortGroup(group *models.NetworkPortGroup) *NetworkPortGroup {
	if group == nil {
		return nil
	}

	result := &NetworkPortGroup{
		Name: group.Name,
		Type: group.Type,
	}

	if group.ID != "" {
		result.Id = &group.ID
	}

	sw := group.Switch
	if sw != nil {
		result.Switch = &VirtualSwitch{
			Type: sw.Type,
			Mtu:  sw.MTU,
		}

		if sw.ID != "" {
			result.Switch.Id = &sw.ID
		}

		if sw.Name != "" {
			result.Switch.Name = &sw.Name
		}
	}

	return result
}
