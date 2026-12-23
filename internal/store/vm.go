package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"

	sq "github.com/Masterminds/squirrel"
	duckdb "github.com/duckdb/duckdb-go/v2"
	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"
	duckdb_models "github.com/kubev2v/migration-planner/pkg/duckdb_parser/models"
	plannerInventory "github.com/kubev2v/migration-planner/pkg/inventory"
	"go.uber.org/zap"

	vmfilter "github.com/kubev2v/assisted-migration-agent/internal/filter"
	"github.com/kubev2v/assisted-migration-agent/internal/models"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
)

type VMStore struct {
	db QueryInterceptor
}

func NewVMStore(db QueryInterceptor) *VMStore {
	return &VMStore{db: db}
}

// FilterOption is a SQL WHERE condition for filtering VMs in the flat filter subquery.
type FilterOption = sq.Sqlizer

// List returns VM summaries with filters, sorting, and pagination.
func (s *VMStore) List(ctx context.Context, filter sq.Sqlizer, opts ...ListOption) ([]models.VirtualMachineSummary, error) {
	builder := vmOutputQuery.
		Columns(
			`u.cpu_p95_pct AS cpu_p95_pct`,
			`u.mem_p95_pct AS mem_p95_pct`,
			`u.cpu_max_pct AS cpu_max_pct`,
			`u.mem_max_pct AS mem_max_pct`,
			`u.disk_pct    AS disk_pct`,
			`u.confidence_pct AS confidence_pct`,
		).
		LeftJoin(`rightsizing_vm_utilization u ON u.moid = v."VM ID" AND u.report_id = (` +
			`SELECT id FROM rightsizing_reports WHERE written_batch_count > 0 ORDER BY created_at DESC LIMIT 1` +
			`)`)

	// Apply external filters via subquery (filters reference table aliases in vmFilterSubquery)
	if filter != nil {
		subSQL, subArgs, err := vmFilterSubquery.Where(filter).ToSql()
		if err != nil {
			return nil, err
		}

		builder = builder.Where(sq.Expr(fmt.Sprintf(`v."VM ID" IN (%s)`, subSQL), subArgs...))
	}

	// Apply options (sort, limit, offset)
	for _, opt := range opts {
		builder = opt(builder)
	}

	query, args, err := builder.ToSql()
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = rows.Close()
	}()

	var vms []models.VirtualMachineSummary
	for rows.Next() {
		var vm models.VirtualMachineSummary
		var sqlErr string
		var inspectionConcernCount int
		var sharedDisks StringArray
		var groups StringArray
		var migrationExcluded bool
		var labels StringArray
		var guestOsEffective string
		err := rows.Scan(
			&vm.ID,
			&vm.Name,
			&vm.PowerState,
			&vm.Cluster,
			&vm.Datacenter,
			&vm.CpuCount,
			&vm.Memory,
			&vm.DiskSize,
			&sharedDisks,
			&vm.IssueCount,
			&vm.InspectionStatus.State,
			&vm.InspectionStatus.Details,
			&vm.IsTemplate,
			&vm.IsMigratable,
			&sqlErr,
			&inspectionConcernCount,
			&groups,
			&migrationExcluded,
			&labels,
			&vm.GuestName,
			&vm.GuestNameFromVmwareTools,
			&guestOsEffective,
			&vm.UtilizationCpuP95,
			&vm.UtilizationMemP95,
			&vm.UtilizationCpuMax,
			&vm.UtilizationMemMax,
			&vm.UtilizationDisk,
			&vm.UtilizationConfidence,
		)
		if err != nil {
			return nil, err
		}
		if sqlErr != "" {
			vm.InspectionStatus.Error = errors.New(sqlErr)
		}
		vm.InspectionConcernCount = inspectionConcernCount
		vm.SharedDisks = sharedDisks
		vm.Groups = groups
		vm.MigrationExcluded = migrationExcluded
		vm.Labels = labels
		vms = append(vms, vm)
	}

	err = rows.Err()
	if err != nil {
		return nil, err
	}
	if len(vms) == 0 {
		return vms, nil
	}

	vmIDs := make([]string, 0, len(vms))
	metadataByVMID := make(map[string]map[string][]string, len(vms))

	for i := range vms {
		vm := &vms[i]
		vmIDs = append(vmIDs, vm.ID)
		vm.Metadata = make(map[string][]string)
		metadataByVMID[vm.ID] = vm.Metadata
	}

	query, args, err = vmPageMetadataQuery.Where("vm_id IN (SELECT unnest(?))", vmIDs).ToSql()
	if err != nil {
		return nil, err
	}

	metadataRows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = metadataRows.Close() }()

	for metadataRows.Next() {
		var vmID, key, value string
		err = metadataRows.Scan(&vmID, &key, &value)
		if err != nil {
			return nil, err
		}

		metadata := metadataByVMID[vmID]
		metadata[key] = append(metadata[key], value)
	}

	return vms, metadataRows.Err()
}

// ListForApplianceDetection returns the VM attributes appliance rules are
// evaluated against, optionally narrowed by a filter.
func (s *VMStore) ListForApplianceDetection(ctx context.Context, filter sq.Sqlizer, opts ...ListOption) ([]models.ApplianceVirtualMachine, error) {
	builder := vmApplianceDetectionQuery

	if filter != nil {
		subSQL, subArgs, err := vmFilterSubquery.Where(filter).ToSql()
		if err != nil {
			return nil, err
		}

		builder = builder.Where(sq.Expr(fmt.Sprintf(`v."VM ID" IN (%s)`, subSQL), subArgs...))
	}

	for _, opt := range opts {
		builder = opt(builder)
	}

	query, args, err := builder.ToSql()
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = rows.Close()
	}()

	var vms []models.ApplianceVirtualMachine
	for rows.Next() {
		var (
			vm        models.ApplianceVirtualMachine
			diskSizes IntArray
		)

		err := rows.Scan(
			&vm.ID,
			&vm.Name,
			&vm.Annotation,
			&vm.ProductName,
			&vm.GuestID,
			&vm.OSTools,
			&vm.NestedHVEnabled,
			&vm.NICCount,
			&diskSizes,
		)
		if err != nil {
			return nil, err
		}

		vm.Disks = make([]models.ApplianceDisk, 0, len(diskSizes))
		for _, size := range diskSizes {
			vm.Disks = append(vm.Disks, models.ApplianceDisk{Size: int64(size)})
		}

		vms = append(vms, vm)
	}

	return vms, rows.Err()
}

// Count returns the total number of VMs matching the filters.
func (s *VMStore) Count(ctx context.Context, filter sq.Sqlizer) (int, error) {
	builder := sq.Select("COUNT(*)").From("vinfo v")

	if filter != nil {
		subSQL, subArgs, err := vmFilterSubquery.Where(filter).ToSql()
		if err != nil {
			return 0, err
		}
		builder = builder.Where(sq.Expr(fmt.Sprintf(`v."VM ID" IN (%s)`, subSQL), subArgs...))
	}

	query, args, err := builder.ToSql()
	if err != nil {
		return 0, err
	}

	var count int
	err = s.db.QueryRowContext(ctx, query, args...).Scan(&count)
	return count, err
}

func (s *VMStore) ListSharedDisks(ctx context.Context, vcenterID string, opts ...ListOption) ([]models.DiskInventoryEntry, int, error) {
	topology, err := duckdb_parser.StorageTopologyQuery(ctx, s.db)
	if err != nil {
		return nil, 0, err
	}

	page := sq.Select("*").From("inventory_disks").OrderBy("file", "datastore_id", "identity")
	for _, opt := range opts {
		page = opt(page)
	}

	query := "WITH " + normalizedDisksQuery + "," + inventoryDiskCandidatesQuery +
		topology + ", " + diskIdentitiesQuery + sharedDiskInventoryQuery
	query, args, err := sq.Expr(query, vcenterID, page).ToSql()
	if err != nil {
		return nil, 0, err
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("querying disk inventory: %w", err)
	}
	defer func() { _ = rows.Close() }()

	disks := []models.DiskInventoryEntry{}
	var total int
	for rows.Next() {
		var disk models.DiskInventoryEntry
		var members sharedDiskMembers
		var hasDisk bool
		err = rows.Scan(
			&total, &hasDisk, &disk.VCenterID, &disk.File, &disk.DatastoreID, &disk.DatastoreName,
			&disk.CapacityMiB, &disk.RDM, &members,
		)
		if err != nil {
			return nil, 0, fmt.Errorf("scanning disk inventory: %w", err)
		}

		if hasDisk {
			disk.Members = members
			disks = append(disks, disk)
		}
	}

	return disks, total, rows.Err()
}

// Get returns full VM details by ID, including utilization data from the latest rightsizing report.
func (s *VMStore) Get(ctx context.Context, id string) (*models.VM, error) {
	topology, err := duckdb_parser.StorageTopologyQuery(ctx, s.db)
	if err != nil {
		return nil, err
	}

	network, err := duckdb_parser.NewBuilder().NetworkTopologyQuery()
	if err != nil {
		return nil, fmt.Errorf("building network topology query: %w", err)
	}

	query := "WITH " + normalizedDisksQuery + "," + vmDiskCandidatesQuery +
		topology + ", " + network + ", " + diskIdentitiesQuery + vmGetQuery
	rows, err := s.db.QueryContext(ctx, query, id)
	if err != nil {
		return nil, fmt.Errorf("querying VM %s: %w", id, err)
	}
	defer func() { _ = rows.Close() }()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, srvErrors.NewResourceNotFoundError("vm", id)
	}

	type hostNetworkPolicyRow struct {
		SwitchName    string
		SwitchID      *string
		SwitchType    string
		PortGroupName *string
		PortGroupID   *string
		TeamingJSON   string
		LACPJSON      string
	}

	var interfacesJSON string
	var nicCount int32
	var pvm duckdb_models.VM
	var vmDisks vmDetailDisks
	var groups StringArray
	var metadata metadataMap
	var hostNICs duckdb.Composite[[]models.HostPhysicalNIC]
	var annotation string
	var nestedHVEnabled bool
	var networkPolicies duckdb.Composite[[]hostNetworkPolicyRow]
	var (
		uMoid                                               sql.NullString
		uVmName                                             sql.NullString
		uProvCpus                                           sql.NullInt64
		uProvMemMb                                          sql.NullInt64
		uProvDiskKb                                         sql.NullFloat64
		uCpuAvg, uCpuP95, uCpuMax, uCpuLatest               sql.NullFloat64
		uMemAvg, uMemP95, uMemMax, uMemLatest               sql.NullFloat64
		uDisk, uConfidence                                  sql.NullFloat64
		inspectionState, inspectionDetails, inspectionError string
		vAppProducts                                        AppProducts
	)

	err = rows.Scan(
		&pvm.ID, &pvm.Name, &annotation, &pvm.Folder, &pvm.Host, &pvm.UUID,
		&pvm.Firmware, &pvm.PowerState, &pvm.ConnectionState,
		&pvm.FaultToleranceEnabled, &nestedHVEnabled, &pvm.CpuCount, &pvm.MemoryMB,
		&pvm.GuestName, &pvm.GuestNameFromVmwareTools, &pvm.HostName,
		&pvm.IpAddress, &pvm.StorageUsed, &pvm.IsTemplate,
		&pvm.ChangeTrackingEnabled, &pvm.DiskEnableUuid, &pvm.Datacenter,
		&pvm.Cluster, &pvm.HWVersion, &pvm.TotalDiskCapacityMiB,
		&pvm.ProvisionedMiB, &pvm.ResourcePool, &pvm.OsDiskComplexity,
		&pvm.MigrationExcluded, &pvm.Labels, &groups,
		&pvm.CpuHotAddEnabled, &pvm.CpuHotRemoveEnabled, &pvm.CpuSockets,
		&pvm.CoresPerSocket, &pvm.MemoryHotAddEnabled, &pvm.BalloonedMemory,
		&pvm.GuestDisks, &vmDisks, &pvm.NICs, &pvm.Networks, &pvm.Concerns,
		&uMoid, &uVmName, &uProvCpus, &uProvMemMb, &uProvDiskKb,
		&uCpuAvg, &uCpuP95, &uCpuMax, &uCpuLatest,
		&uMemAvg, &uMemP95, &uMemMax, &uMemLatest,
		&uDisk, &uConfidence, &pvm.GuestApps,
		&metadata,
		&inspectionState, &inspectionDetails, &inspectionError, &nicCount,
		&hostNICs,
		&networkPolicies,
		&vAppProducts,
		&interfacesJSON,
	)
	if err != nil {
		return nil, fmt.Errorf("scanning VM %s: %w", id, err)
	}

	result := fromDB(pvm, vmDisks)
	result.NestedHVEnabled = nestedHVEnabled
	result.HostPhysicalNICs = hostNICs.Get()

	for _, row := range networkPolicies.Get() {
		policy := models.HostNetworkPolicy{
			SwitchName:    row.SwitchName,
			SwitchID:      row.SwitchID,
			SwitchType:    row.SwitchType,
			PortGroupName: row.PortGroupName,
			PortGroupID:   row.PortGroupID,
		}

		// The source policy JSON can omit individual fields.
		teamingErr := json.Unmarshal([]byte(row.TeamingJSON), &policy.Teaming)
		lacpErr := json.Unmarshal([]byte(row.LACPJSON), &policy.LACPGroups)
		err := errors.Join(teamingErr, lacpErr)
		if err != nil {
			zap.S().Warnw("skipping malformed host network policy", "vm_id", id, "error", err)
			continue
		}

		result.HostNetworkPolicies = append(result.HostNetworkPolicies, policy)
	}

	result.Annotation = annotation

	err = json.Unmarshal([]byte(interfacesJSON), &result.HostVMkernelInterfaces)
	if err != nil {
		return nil, fmt.Errorf("decoding VMkernel interfaces: %w", err)
	}

	result.Metadata = metadata
	if result.Metadata == nil {
		result.Metadata = make(map[string][]string)
	}

	result.NICCount = nicCount
	result.AppProducts = vAppProducts

	result.Groups = groups
	result.InspectionStatus.State = models.InspectionState(inspectionState)
	result.InspectionStatus.Details = inspectionDetails
	if inspectionError != "" {
		result.InspectionStatus.Error = errors.New(inspectionError)
	}

	if uMoid.Valid {
		result.Utilization = &models.VmUtilizationDetails{
			MOID:                uMoid.String,
			VMName:              uVmName.String,
			ProvisionedCpus:     int(uProvCpus.Int64),
			ProvisionedMemoryMb: int(uProvMemMb.Int64),
			ProvisionedDiskKb:   uProvDiskKb.Float64,
			CpuAvg:              uCpuAvg.Float64,
			CpuP95:              uCpuP95.Float64,
			CpuMax:              uCpuMax.Float64,
			CpuLatest:           uCpuLatest.Float64,
			MemAvg:              uMemAvg.Float64,
			MemP95:              uMemP95.Float64,
			MemMax:              uMemMax.Float64,
			MemLatest:           uMemLatest.Float64,
			Disk:                uDisk.Float64,
			Confidence:          uConfidence.Float64,
		}
	}

	return &result, nil
}

// GetFilterOptions returns the distinct values available for VM filtering.
func (s *VMStore) GetFilterOptions(ctx context.Context) (models.VMFilterOptions, error) {
	row := s.db.QueryRowContext(ctx, vmFilterOptionsQuery)

	var clusters, datacenters, concernLabels, concernCategories, applications StringArray
	var osConfigs, osTools StringArray
	var metadata metadataMap
	if err := row.Scan(&clusters, &datacenters, &concernLabels, &concernCategories, &applications, &osConfigs, &osTools, &metadata); err != nil {
		return models.VMFilterOptions{}, err
	}

	values := metadata
	if values == nil {
		values = make(map[string][]string)
	}
	return models.VMFilterOptions{
		Clusters:          clusters,
		Datacenters:       datacenters,
		ConcernLabels:     concernLabels,
		ConcernCategories: concernCategories,
		Applications:      applications,
		OsConfigs:         osConfigs,
		OsTools:           osTools,
		Metadata:          values,
	}, nil
}

// GetGuestApps returns VM guest application names and vApp product metadata.
func (s *VMStore) GetGuestApps(ctx context.Context) ([]models.VMGuestApps, error) {
	query, args, err := sq.Select(
		`v."VM ID"`,
		`v."VM"`,
		`COALESCE(v."guest_apps", '[]')`,
		"p.*",
	).From("vinfo v").LeftJoin(`vm_vapp_products p ON p.vm_id = v."VM ID"`).ToSql()
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	result := make(map[string]models.VMGuestApps)
	for rows.Next() {
		var id, name, guestAppsJSON string
		var (
			pKey                                                                 sql.NullInt32
			pVmID, pClassID, pInstanceID, pName, pVendor, pVersion, pFullVersion sql.NullString
			pVendorUrl, pProductUrl, pAppUrl                                     sql.NullString
		)

		if err := rows.Scan(
			&id, &name, &guestAppsJSON, &pVmID, &pKey, &pClassID,
			&pInstanceID, &pName, &pVendor, &pVersion, &pFullVersion,
			&pVendorUrl, &pProductUrl, &pAppUrl,
		); err != nil {
			return nil, err
		}

		var apps []struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal([]byte(guestAppsJSON), &apps); err != nil {
			return nil, fmt.Errorf("parsing guest_apps for VM %s: %w", id, err)
		}

		appNames := make([]string, 0, len(apps))
		for _, a := range apps {
			if a.Name != "" {
				appNames = append(appNames, a.Name)
			}
		}

		guestApp := models.VMGuestApps{
			ID:       id,
			Name:     name,
			AppNames: appNames,
			Products: make([]models.AppProduct, 0),
		}

		var product models.AppProduct
		if pVmID.Valid {
			if pKey.Valid {
				product.Key = pKey.Int32
			}
			if pClassID.Valid {
				product.ClassId = pClassID.String
			}
			if pInstanceID.Valid {
				product.InstanceId = pInstanceID.String
			}
			if pName.Valid {
				product.Name = pName.String
			}
			if pVendor.Valid {
				product.Vendor = pVendor.String
			}
			if pVersion.Valid {
				product.Version = pVersion.String
			}
			if pFullVersion.Valid {
				product.FullVersion = pFullVersion.String
			}
			if pVendorUrl.Valid {
				product.VendorUrl = pVendorUrl.String
			}
			if pProductUrl.Valid {
				product.ProductUrl = pProductUrl.String
			}
			if pAppUrl.Valid {
				product.AppUrl = pAppUrl.String
			}
			guestApp.Products = []models.AppProduct{product}
		}

		existingResult, found := result[id]
		if !found {
			result[id] = guestApp
		} else {
			existingResult.Products = append(existingResult.Products, guestApp.Products...)
			result[id] = existingResult
		}
	}

	var r []models.VMGuestApps
	for rr := range maps.Values(result) {
		r = append(r, rr)
	}

	return r, rows.Err()
}

// DuckDB does not support ON CASCADE on FK
// We need to remove the depending data first and after the vms.
// Ref: https://duckdb.org/docs/1.4/sql/statements/create_table#limitations
func (s *VMStore) Delete(ctx context.Context, filter sq.Sqlizer) error {
	dependentTables := []struct {
		name       string
		vmIDColumn string
	}{
		{name: "vm_inspection_concerns", vmIDColumn: `"VM ID"`},
		{name: "vm_metadata", vmIDColumn: "vm_id"},
		{name: "vcpu", vmIDColumn: `"VM ID"`},
		{name: "vmemory", vmIDColumn: `"VM ID"`},
		{name: "vdisk", vmIDColumn: `"VM ID"`},
		{name: "vpartition", vmIDColumn: `"VM ID"`},
		{name: "vnetwork", vmIDColumn: `"VM ID"`},
		{name: "concerns", vmIDColumn: `"VM_ID"`},
		{name: "vm_inspection_status", vmIDColumn: `"VM ID"`},
		{name: "vm_applications", vmIDColumn: "vm_id"},
	}

	filterQuery := vmFilterSubquery
	if filter != nil {
		filterQuery = filterQuery.Where(filter)
	}

	query, args, err := filterQuery.ToSql()
	if err != nil {
		return err
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}

	var vmIDs []string
	for rows.Next() {
		var vmID string
		if err := rows.Scan(&vmID); err != nil {
			_ = rows.Close()
			return err
		}
		vmIDs = append(vmIDs, vmID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(vmIDs) == 0 {
		return nil
	}

	for _, table := range dependentTables {
		query, args, err := sq.Delete(table.name).
			Where(sq.Eq{table.vmIDColumn: vmIDs}).
			ToSql()
		if err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
			return err
		}
	}

	query, args, err = sq.Delete("vinfo").
		Where(sq.Eq{`"VM ID"`: vmIDs}).
		ToSql()
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
		return err
	}

	return nil
}

// normalizeCategory validates and normalizes an issue category (case-insensitive).
func normalizeCategory(category, issueID string) string {
	// Valid issue categories (lowercase for case-insensitive comparison)
	var validCategories = map[string]string{
		"critical":    "Critical",
		"warning":     "Warning",
		"information": "Information",
		"advisory":    "Advisory",
		"error":       "Error",
	}

	normalized, ok := validCategories[strings.ToLower(category)]
	if ok {
		return normalized
	}
	zap.S().Named("vm_store").Warnw(
		"Unknown issue category encountered, mapping to 'Other'",
		"category", category,
		"issueID", issueID,
	)
	return "Other"
}

func fromDB(pvm duckdb_models.VM, vmDisks vmDetailDisks) models.VM {
	issues := make([]models.Issue, 0, len(pvm.Concerns))
	criticalCount := 0
	for _, c := range pvm.Concerns {
		normalizedCategory := normalizeCategory(c.Category, c.Id)
		issues = append(issues, models.Issue{
			ID:          c.Id,
			Label:       c.Label,
			Description: c.Assessment,
			Category:    normalizedCategory,
		})
		if normalizedCategory == "Critical" {
			criticalCount++
		}
	}

	disks := make([]models.Disk, 0, len(vmDisks))
	var totalDiskCapacityMiB int64
	for _, d := range vmDisks {
		var datastore *models.DiskDatastore
		if d.Datastore.ID != "" ||
			d.DatastoreName != "" ||
			d.DatastoreType != "" ||
			d.DatastoreFilesystemType != "" ||
			d.DatastoreFilesystemMajorVersion > 0 ||
			d.DatastoreStorageProtocol != "" ||
			d.DatastoreVendor != "" ||
			d.DatastoreModel != "" ||
			len(d.DatastoreBackingDeviceIDs) > 0 ||
			len(d.storageArrays) > 0 ||
			d.storageContainerID != "" {
			storageArrays := make([]models.StorageArray, 0, len(d.storageArrays))
			for _, array := range d.storageArrays {
				storageArrays = append(storageArrays, models.StorageArray{
					UUID:     array.UUID,
					Name:     array.Name,
					VendorID: array.VendorID,
					ModelID:  array.ModelID,
				})
			}
			datastore = &models.DiskDatastore{
				ID:                     d.Datastore.ID,
				Name:                   d.DatastoreName,
				Type:                   d.DatastoreType,
				FilesystemType:         d.DatastoreFilesystemType,
				FilesystemMajorVersion: d.DatastoreFilesystemMajorVersion,
				// ProtocolType is the reported transport (e.g. FibreChannel, iSCSI, or NFS).
				ProtocolType: d.DatastoreStorageProtocol,
				// StorageProtocol classifies datastore types as Block (VMFS), File (NFS), or Object (vSAN).
				StorageProtocol:    plannerInventory.StorageProtocolFromDatastoreType(d.DatastoreType),
				BackingDeviceIDs:   append([]string(nil), d.DatastoreBackingDeviceIDs...),
				Vendor:             d.DatastoreVendor,
				Model:              d.DatastoreModel,
				StorageArrays:      storageArrays,
				StorageContainerID: d.storageContainerID,
			}
		}
		var rdmBacking *models.RDMBacking
		if d.RDM && d.RDMBacking != nil {
			rdmBacking = &models.RDMBacking{
				LunUUID:           d.RDMBacking.LunUUID,
				DeviceName:        d.RDMBacking.DeviceName,
				CompatibilityMode: d.RDMBacking.CompatibilityMode,
				BackingUUID:       d.RDMBacking.BackingUUID,
			}

			if d.RDMBacking.HostLun != nil {
				rdmBacking.HostLun = &models.RDMHostLun{
					HostID:        d.RDMBacking.HostLun.HostID,
					Key:           d.RDMBacking.HostLun.Key,
					CanonicalName: d.RDMBacking.HostLun.CanonicalName,
					LunUUID:       d.RDMBacking.HostLun.LunUUID,
				}
			}
		}
		disks = append(disks, models.Disk{
			File:            d.File,
			Capacity:        d.Capacity,
			Shared:          d.Shared,
			Members:         d.members,
			RDM:             d.RDM,
			RDMBacking:      rdmBacking,
			Bus:             d.Bus,
			Mode:            d.Mode,
			Datastore:       datastore,
			ThinProvisioned: d.ThinProvisioned,
			EagerlyScrubbed: d.EagerlyScrubbed,
		})
		totalDiskCapacityMiB += d.Capacity
	}

	nics := make([]models.NIC, 0, len(pvm.NICs))
	for i, n := range pvm.NICs {
		var portGroup *models.NetworkPortGroup
		group := n.PortGroup

		if group != nil {
			portGroup = &models.NetworkPortGroup{
				ID:   group.ID,
				Name: group.Name,
				Type: group.Type,
			}

			sw := group.Switch
			if sw != nil {
				portGroup.Switch = &models.VirtualSwitch{
					ID:   sw.ID,
					Name: sw.Name,
					Type: sw.Type,
					MTU:  sw.MTU,
				}
			}
		}

		var label *string
		if n.Label != "" {
			label = &n.Label
		}

		nics = append(nics, models.NIC{
			Adapter:         n.Adapter,
			Label:           label,
			Connected:       n.Connected,
			StartsConnected: n.StartsConnected,
			MAC:             n.MAC,
			Network:         n.Network.ID,
			Index:           i,
			IPv4Addresses:   n.IPv4Addresses,
			IPv6Addresses:   n.IPv6Addresses,
			VlanID:          n.VlanID,
			PortGroup:       portGroup,
		})
	}

	guestDisks := make([]models.GuestDisk, 0, len(pvm.GuestDisks))
	for _, d := range pvm.GuestDisks {
		guestDisks = append(guestDisks, models.GuestDisk{DiskPath: d.DiskPath, FilesystemType: d.FilesystemType, Capacity: d.Capacity, FreeSpace: d.FreeSpace, UsedSpace: d.UsedSpace})
	}

	guestApps := make([]models.GuestApp, 0, len(pvm.GuestApps))
	for _, g := range pvm.GuestApps {
		guestApps = append(guestApps, models.GuestApp{
			Name:    g.Name,
			Version: g.Version,
		})
	}
	return models.VM{
		ID:                    pvm.ID,
		Name:                  pvm.Name,
		UUID:                  pvm.UUID,
		Firmware:              pvm.Firmware,
		PowerState:            pvm.PowerState,
		ConnectionState:       pvm.ConnectionState,
		Host:                  pvm.Host,
		Folder:                pvm.Folder,
		Datacenter:            pvm.Datacenter,
		Cluster:               pvm.Cluster,
		CpuCount:              pvm.CpuCount,
		CoresPerSocket:        pvm.CoresPerSocket,
		MemoryMB:              pvm.MemoryMB,
		GuestName:             pvm.GuestName,
		HostName:              pvm.HostName,
		IPAddress:             pvm.IpAddress,
		DiskSize:              totalDiskCapacityMiB,
		StorageUsed:           int64(pvm.StorageUsed),
		IsTemplate:            pvm.IsTemplate,
		IsMigratable:          criticalCount == 0,
		MigrationExcluded:     pvm.MigrationExcluded,
		FaultToleranceEnabled: pvm.FaultToleranceEnabled,
		GuestDisks:            guestDisks,
		Disks:                 disks,
		NICs:                  nics,
		Issues:                issues,
		Labels:                pvm.Labels,
		GuestApps:             guestApps,
	}
}

// ListOption modifies a SELECT query for sorting/pagination.
type ListOption func(sq.SelectBuilder) sq.SelectBuilder

// SortParam represents a single sort parameter with field name and direction.
type SortParam struct {
	Field string
	Desc  bool
}

// ByFilter applies a raw filter DSL expression.
// Returns nil if the expression is empty or fails to parse.
func ByFilter(expr string) sq.Sqlizer {
	if expr == "" {
		return nil
	}
	sqlizer, err := vmfilter.ParseWithDefaultMap([]byte(expr))
	if err != nil {
		zap.S().Named("vm_store").Warnw("failed to parse filter expression", "expression", expr, "error", err)
	}
	return sqlizer
}

// WithVMIDs filters the output query to only include VMs with the given IDs.
// This bypasses the filter subquery, using pre-computed group match results.
func WithVMIDs(ids []string) ListOption {
	return func(b sq.SelectBuilder) sq.SelectBuilder {
		return b.Where(sq.Eq{`v."VM ID"`: ids})
	}
}

// WithLimit sets the LIMIT clause.
func WithLimit(limit uint64) ListOption {
	return func(b sq.SelectBuilder) sq.SelectBuilder {
		return b.Limit(limit)
	}
}

// WithOffset sets the OFFSET clause.
func WithOffset(offset uint64) ListOption {
	return func(b sq.SelectBuilder) sq.SelectBuilder {
		return b.Offset(offset)
	}
}

// WithDefaultSort applies default sorting by VM ID.
func WithDefaultSort() ListOption {
	return func(b sq.SelectBuilder) sq.SelectBuilder {
		return b.OrderBy("id")
	}
}

// WithSort applies multi-field sorting using output aliases.
func WithSort(sorts []SortParam) ListOption {
	apiFieldToDBColumn := map[string]string{
		"name":         "name",
		"vCenterState": "power_state",
		"cluster":      "cluster",
		"datacenter":   "datacenter",
		"diskSize":     "disk_size",
		"memory":       "memory",
		"issues":       "issue_count",
		"cpuUsage":     "cpu_max_pct",
		"ramUsage":     "mem_max_pct",
		"diskUsage":    "disk_pct",
		"cpuAvg":       "cpu_avg_pct",
		"memAvg":       "mem_avg_pct",
		"guestOs":      "guest_os",
	}

	// Utilization columns are nullable: always sort NULLs last regardless of direction.
	nullsLastColumns := map[string]bool{
		"cpu_max_pct": true,
		"mem_max_pct": true,
		"disk_pct":    true,
		"cpu_avg_pct": true,
		"mem_avg_pct": true,
	}

	return func(b sq.SelectBuilder) sq.SelectBuilder {
		var orderClauses []string
		for _, s := range sorts {
			col, ok := apiFieldToDBColumn[s.Field]
			if !ok {
				continue
			}
			dir := "ASC"
			if s.Desc {
				dir = "DESC"
			}
			clause := col + " " + dir
			if nullsLastColumns[col] {
				clause += " NULLS LAST"
			}
			orderClauses = append(orderClauses, clause)
		}
		orderClauses = append(orderClauses, "id")
		return b.OrderBy(orderClauses...)
	}
}

// GetFolders returns a list of distinct folders from the vinfo table.
func (s *VMStore) GetFolders(ctx context.Context) ([]models.Folder, error) {
	builder := sq.Select(
		`COALESCE("Folder ID", '') AS id`,
		`COALESCE("Folder", '') AS name`,
	).Distinct().
		From("vinfo").
		Where(`COALESCE("Folder ID", "Folder", '') != ''`).
		OrderBy("name")

	query, args, err := builder.ToSql()
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = rows.Close()
	}()

	var folders []models.Folder
	for rows.Next() {
		var folder models.Folder
		if err := rows.Scan(&folder.ID, &folder.Name); err != nil {
			return nil, err
		}
		folders = append(folders, folder)
	}

	return folders, rows.Err()
}

// UpdateMigrationExcluded sets the migration_excluded flag for a VM in vinfo table.
func (s *VMStore) UpdateMigrationExcluded(ctx context.Context, vmID string, excluded bool) error {
	query, args, err := sq.Update("vinfo").
		Set(`"migration_excluded"`, excluded).
		Where(sq.Eq{`"VM ID"`: vmID}).
		ToSql()
	if err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return srvErrors.NewResourceNotFoundError("VM", vmID)
	}
	return nil
}

// GetMigrationExcludedStates returns the current migration_excluded state for a list of VMs.
// This is used for rollback purposes in batch update operations.
// Returns an error if any VM is not found.
func (s *VMStore) GetMigrationExcludedStates(ctx context.Context, vmIDs []string) (map[string]bool, error) {
	if len(vmIDs) == 0 {
		return make(map[string]bool), nil
	}

	query, args, err := sq.Select(`"VM ID"`, `"migration_excluded"`).
		From("vinfo").
		Where(sq.Expr(`"VM ID" IN (SELECT unnest(?))`, vmIDs)).
		ToSql()
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = rows.Close()
	}()

	states := make(map[string]bool)
	for rows.Next() {
		var vmID string
		var excluded bool
		if err := rows.Scan(&vmID, &excluded); err != nil {
			return nil, err
		}
		states[vmID] = excluded
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Validate all VMs were found
	if len(states) != len(vmIDs) {
		missing, err := s.validateVMsExist(ctx, vmIDs)
		if err != nil {
			return nil, err
		}
		if len(missing) > 0 {
			return nil, srvErrors.NewResourceNotFoundError("VM", missing[0])
		}
	}

	return states, nil
}

// UpdateMigrationExcludedBatch sets the migration_excluded flag for multiple VMs in a single UPDATE statement.
// Validates all VMs exist only on failure (lazy validation for performance).
// Returns an error if any VM is not found.
func (s *VMStore) UpdateMigrationExcludedBatch(ctx context.Context, vmIDs []string, excluded bool) error {
	// Deduplicate VM IDs to ensure accurate row count validation
	vmIDs = deduplicateVMIDs(vmIDs)

	if len(vmIDs) == 0 {
		return nil
	}

	query, args, err := sq.Update("vinfo").
		Set(`"migration_excluded"`, excluded).
		Where(sq.Expr(`"VM ID" IN (SELECT unnest(?))`, vmIDs)).
		ToSql()
	if err != nil {
		return err
	}

	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}

	// Verify all VMs were updated
	if int(rowsAffected) != len(vmIDs) {
		// Only query for missing VMs when we detect a mismatch
		missing, err := s.validateVMsExist(ctx, vmIDs)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			return srvErrors.NewResourceNotFoundError("VM", missing[0])
		}
		// Edge case: rows affected doesn't match but no VMs are missing
		// This could happen due to concurrent deletion or other race conditions
		return fmt.Errorf("expected to update %d VMs but only updated %d", len(vmIDs), rowsAffected)
	}

	return nil
}

// UpdateLabels sets the labels array for a VM in vinfo table.
func (s *VMStore) UpdateLabels(ctx context.Context, vmID string, labels []string) error {
	if labels == nil {
		labels = []string{}
	}

	// Build JSON array: ['label1', 'label2']
	labelsJSON := "[]"
	if len(labels) > 0 {
		escaped := make([]string, len(labels))
		for i, l := range labels {
			escaped[i] = fmt.Sprintf("'%s'", strings.ReplaceAll(l, "'", "''"))
		}
		labelsJSON = "[" + strings.Join(escaped, ",") + "]"
	}

	query, args, err := sq.Update("vinfo").
		Set(`"labels"`, sq.Expr(labelsJSON)).
		Where(sq.Eq{`"VM ID"`: vmID}).
		ToSql()
	if err != nil {
		return err
	}

	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return srvErrors.NewResourceNotFoundError("VM", vmID)
	}

	return nil
}

// ListLabels returns a map from VM ID to its labels, for all VMs with at least one label.
func (s *VMStore) ListLabels(ctx context.Context) (map[string][]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT "VM ID", CAST("labels" AS VARCHAR[]) FROM vinfo WHERE "labels" != '[]'`)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = rows.Close()
	}()

	result := make(map[string][]string)
	for rows.Next() {
		var vmID string
		var labels StringArray
		if err := rows.Scan(&vmID, &labels); err != nil {
			return nil, err
		}
		if len(labels) > 0 {
			result[vmID] = labels
		}
	}

	return result, rows.Err()
}

// GetAllLabels returns all distinct labels in use across VMs along with their counts.
// The labels and counts are returned in the same order (sorted alphabetically by label).
func (s *VMStore) GetAllLabels(ctx context.Context) ([]string, []int, error) {
	// Build subquery for unnesting labels
	subquery := sq.Select(`unnest(CAST(v."labels" AS VARCHAR[])) AS label`).
		From("vinfo v").
		Where(sq.NotEq{`v."labels"`: "[]"})

	// Build main query with COUNT grouped by label
	query, args, err := sq.Select("label", "COUNT(*) as count").
		FromSelect(subquery, "labels_unnested").
		Where(sq.NotEq{"label": ""}).
		GroupBy("label").
		OrderBy("label ASC").
		ToSql()
	if err != nil {
		return nil, nil, err
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		_ = rows.Close()
	}()

	var labels []string
	var counts []int
	for rows.Next() {
		var label string
		var count int
		if err := rows.Scan(&label, &count); err != nil {
			return nil, nil, err
		}
		labels = append(labels, label)
		counts = append(counts, count)
	}

	return labels, counts, rows.Err()
}

// sourceCatalog returns the DuckDB catalog name of the current (source) database.
// When a second database is ATTACHed, DuckDB requires fully-qualified references
// (catalog.schema.table) to resolve ambiguity between tables that share the same name
// in both databases. The catalog name matches the database filename without extension
// and is authoritative via current_catalog().
func (s *VMStore) sourceCatalog(ctx context.Context) (string, error) {
	var catalog string
	if err := s.db.QueryRowContext(ctx, "SELECT current_catalog()").Scan(&catalog); err != nil {
		return "", fmt.Errorf("querying current catalog: %w", err)
	}
	return catalog, nil
}

// CopyLabelsToAttached copies user-assigned labels from this store's vinfo into the attached
// database's vinfo, for VMs present in both. Labels whose keys appear in excludeLabels are
// omitted. VMs absent from the attached database are silently skipped.
func (s *VMStore) CopyLabelsToAttached(ctx context.Context, attachAlias string, excludeLabels map[string]bool) error {
	cat, err := s.sourceCatalog(ctx)
	if err != nil {
		return err
	}
	srcVinfo := cat + ".main.vinfo"
	exclusionArr := buildExclusionArray(excludeLabels)
	filterExpr := fmt.Sprintf(
		`list_filter(CAST(%s."labels" AS VARCHAR[]), lambda x: NOT list_contains(CAST(%s AS VARCHAR[]), x))`,
		srcVinfo, exclusionArr,
	)
	query, args, err := sq.Update(attachAlias+".vinfo").
		Set(`"labels"`, sq.Expr(filterExpr)).
		From(srcVinfo).
		Where(sq.Expr(srcVinfo + `."VM ID" = ` + attachAlias + `.vinfo."VM ID"`)).
		Where(sq.Expr(srcVinfo + `."labels" != '[]'`)).
		ToSql()
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, query, args...)
	return err
}

// CopyMigrationExclusionToAttached sets migration_excluded=true in the attached schema's vinfo
// for every VM that is excluded in this store. VMs absent from the attached schema are silently skipped.
func (s *VMStore) CopyMigrationExclusionToAttached(ctx context.Context, attachAlias string) error {
	cat, err := s.sourceCatalog(ctx)
	if err != nil {
		return err
	}
	srcVinfo := cat + ".main.vinfo"
	query, args, err := sq.Update(attachAlias+".vinfo").
		Set(`"migration_excluded"`, true).
		From(srcVinfo).
		Where(sq.Expr(srcVinfo + `."VM ID" = ` + attachAlias + `.vinfo."VM ID"`)).
		Where(sq.Eq{srcVinfo + `."migration_excluded"`: true}).
		ToSql()
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, query, args...)
	return err
}

// LabelNewVMsInAttached adds label to every VM in the attached schema whose VM ID does not
// appear in this store's vinfo. These are VMs that are new to the current collection run.
func (s *VMStore) LabelNewVMsInAttached(ctx context.Context, attachAlias string, label string) error {
	cat, err := s.sourceCatalog(ctx)
	if err != nil {
		return err
	}
	srcVinfo := cat + ".main.vinfo"
	query, args, err := sq.Update(attachAlias+".vinfo").
		Set(`"labels"`, sq.Expr(`list_distinct(list_append(CAST("labels" AS VARCHAR[]), ?))`, label)).
		Where(sq.Expr(`"VM ID" NOT IN (SELECT "VM ID" FROM ` + srcVinfo + `)`)).
		ToSql()
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, query, args...)
	return err
}

// AddLabel adds a label to a VM's labels array (idempotent - no duplicates).
func (s *VMStore) AddLabel(ctx context.Context, vmID string, label string) error {
	// Use DuckDB's list functions to add label without creating duplicates
	// list_append adds the element, list_distinct removes duplicates
	query, args, err := sq.Update("vinfo").
		Set(`"labels"`, sq.Expr("list_distinct(list_append(CAST(\"labels\" AS VARCHAR[]), ?))", label)).
		Where(sq.Eq{`"VM ID"`: vmID}).
		ToSql()
	if err != nil {
		return err
	}

	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return srvErrors.NewResourceNotFoundError("VM", vmID)
	}

	return nil
}

// RemoveLabel removes a label from a VM's labels array (idempotent).
func (s *VMStore) RemoveLabel(ctx context.Context, vmID string, label string) error {
	// Use DuckDB's list_filter with lambda to remove the specific label
	// If label doesn't exist, this is a no-op (idempotent)
	query, args, err := sq.Update("vinfo").
		Set(`"labels"`, sq.Expr("list_filter(CAST(\"labels\" AS VARCHAR[]), lambda x: x != ?)", label)).
		Where(sq.Eq{`"VM ID"`: vmID}).
		ToSql()
	if err != nil {
		return err
	}

	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return srvErrors.NewResourceNotFoundError("VM", vmID)
	}

	return nil
}

// RemoveLabelGlobally removes a label from all VMs that have it.
func (s *VMStore) RemoveLabelGlobally(ctx context.Context, label string) (int, error) {
	// Update all VMs that have the label
	// WHERE clause with list_contains optimizes to only update relevant VMs
	query, args, err := sq.Update("vinfo").
		Set(`"labels"`, sq.Expr("list_filter(CAST(\"labels\" AS VARCHAR[]), lambda x: x != ?)", label)).
		Where(sq.Expr("list_contains(CAST(\"labels\" AS VARCHAR[]), ?)", label)).
		ToSql()
	if err != nil {
		return 0, err
	}

	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}

	return int(rows), nil
}

// validateVMsExist checks if all provided VM IDs exist in the database.
// Returns the list of missing VM IDs. If all exist, returns an empty slice.
func (s *VMStore) validateVMsExist(ctx context.Context, vmIDs []string) ([]string, error) {
	if len(vmIDs) == 0 {
		return nil, nil
	}

	// Use unnest in a FROM clause to create a derived table
	query := `
		SELECT t.id
		FROM (SELECT unnest(?) AS id) AS t
		WHERE t.id NOT IN (SELECT "VM ID" FROM vinfo)
	`

	rows, err := s.db.QueryContext(ctx, query, vmIDs)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = rows.Close()
	}()

	var missing []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		missing = append(missing, id)
	}

	return missing, rows.Err()
}

// AddLabelBatch adds a label to multiple VMs in a single UPDATE statement.
// Validates all VMs exist only on failure (lazy validation for performance).
// Returns an error if any VM is not found.
func (s *VMStore) AddLabelBatch(ctx context.Context, vmIDs []string, label string) error {
	if len(vmIDs) == 0 {
		return nil
	}

	query, args, err := sq.Update("vinfo").
		Set(`"labels"`, sq.Expr("list_distinct(list_append(CAST(\"labels\" AS VARCHAR[]), ?))", label)).
		Where(sq.Expr(`"VM ID" IN (SELECT unnest(?))`, vmIDs)).
		ToSql()
	if err != nil {
		return err
	}

	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}

	// Verify all VMs were updated
	if int(rowsAffected) != len(vmIDs) {
		// Only query for missing VMs when we detect a mismatch
		missing, err := s.validateVMsExist(ctx, vmIDs)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			return srvErrors.NewResourceNotFoundError("VM", missing[0])
		}
		// Edge case: rows affected doesn't match but no VMs are missing
		// This could happen due to concurrent deletion or other race conditions
		return fmt.Errorf("expected to update %d VMs but only updated %d", len(vmIDs), rowsAffected)
	}

	return nil
}

// RemoveLabelBatch removes a label from multiple VMs in a single UPDATE statement.
// Validates all VMs exist only on failure (lazy validation for performance).
// Returns an error if any VM is not found.
func (s *VMStore) RemoveLabelBatch(ctx context.Context, vmIDs []string, label string) error {
	if len(vmIDs) == 0 {
		return nil
	}

	query, args, err := sq.Update("vinfo").
		Set(`"labels"`, sq.Expr("list_filter(CAST(\"labels\" AS VARCHAR[]), lambda x: x != ?)", label)).
		Where(sq.Expr(`"VM ID" IN (SELECT unnest(?))`, vmIDs)).
		ToSql()
	if err != nil {
		return err
	}

	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}

	// Verify all VMs were updated
	if int(rowsAffected) != len(vmIDs) {
		// Only query for missing VMs when we detect a mismatch
		missing, err := s.validateVMsExist(ctx, vmIDs)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			return srvErrors.NewResourceNotFoundError("VM", missing[0])
		}
		// Edge case: rows affected doesn't match but no VMs are missing
		// This could happen due to concurrent deletion or other race conditions
		return fmt.Errorf("expected to update %d VMs but only updated %d", len(vmIDs), rowsAffected)
	}

	return nil
}

// buildExclusionArray builds a DuckDB array literal from the keys of a string set.
// Used in list_filter lambda expressions to exclude system-managed labels.
// Values are single-quote-escaped for safe embedding in SQL.
func buildExclusionArray(labels map[string]bool) string {
	if len(labels) == 0 {
		return "[]"
	}
	parts := make([]string, 0, len(labels))
	for l := range labels {
		parts = append(parts, "'"+strings.ReplaceAll(l, "'", "''")+"'")
	}
	sort.Strings(parts) // deterministic order
	return "[" + strings.Join(parts, ", ") + "]"
}

// deduplicateVMIDs removes duplicate VM IDs from a slice while preserving order.
func deduplicateVMIDs(input []string) []string {
	seen := make(map[string]bool)
	result := make([]string, 0, len(input))

	for _, id := range input {
		if !seen[id] {
			seen[id] = true
			result = append(result, id)
		}
	}

	return result
}

const listForComparisonQuery = `
SELECT v."VM ID", COALESCE(crit.critical_count, 0) = 0 AS migratable
FROM vinfo v
LEFT JOIN (
    SELECT "VM_ID", COUNT(*) AS critical_count
    FROM concerns
    WHERE "Category" = 'Critical'
    GROUP BY "VM_ID"
) crit ON v."VM ID" = crit."VM_ID"
WHERE v."migration_excluded" IS NOT TRUE
ORDER BY v."VM ID"
`

const countDistinctClustersQuery = `
SELECT COUNT(DISTINCT "Cluster")
FROM vinfo
WHERE "Cluster" IS NOT NULL AND "Cluster" != ''
`

// ListForComparison returns all VM IDs with their migratable status.
// Used by ComparisonService to compute cross-collection set differences.
// A VM is migratable when it has zero Critical concerns.
func (s *VMStore) ListForComparison(ctx context.Context) ([]models.VMComparisonRow, error) {
	rows, err := s.db.QueryContext(ctx, listForComparisonQuery)
	if err != nil {
		return nil, fmt.Errorf("listing VMs for comparison: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var result []models.VMComparisonRow
	for rows.Next() {
		var row models.VMComparisonRow
		if err := rows.Scan(&row.VMID, &row.Migratable); err != nil {
			return nil, fmt.Errorf("scanning VM comparison row: %w", err)
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

// CountDistinctClusters returns the number of distinct non-empty cluster names in the collection.
func (s *VMStore) CountDistinctClusters(ctx context.Context) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, countDistinctClustersQuery).Scan(&count); err != nil {
		return 0, fmt.Errorf("counting distinct clusters: %w", err)
	}
	return count, nil
}
