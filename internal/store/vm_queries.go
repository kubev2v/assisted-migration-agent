package store

import (
	sq "github.com/Masterminds/squirrel"
	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"
)

// Host IDs can be reused across vCenters when RVTools workbooks are merged.
const singleSourceHostIDsQuery = `
SELECT "Object ID"
FROM vhost
GROUP BY "Object ID"
HAVING COUNT(*) = 1
    OR (COUNT("VI SDK UUID") = COUNT(*) AND COUNT(DISTINCT "VI SDK UUID") = 1)
`

const hostPhysicalNICsQuery = `
SELECT DISTINCT n."Host ID", n."Network Device", n."Speed", n."Make", n."Model", c.connections
FROM vnic n
JOIN (` + singleSourceHostIDsQuery + `) h ON h."Object ID" = n."Host ID"
LEFT JOIN (
    SELECT "Host ID", "NIC", LIST({
        'SwitchName': "Switch",
        'SwitchID': "Switch ID",
        'SwitchType': "Switch Type",
        'UplinkName': "Uplink",
        'UplinkPortKey': "Uplink Port Key",
        'UplinkPortGroupKey': "Uplink Port Group Key"
    } ORDER BY "Switch", "Switch ID", "Uplink", "Uplink Port Key") AS connections
    FROM network_physical_nic_connections
    GROUP BY "Host ID", "NIC"
) c ON c."Host ID" = n."Host ID" AND c."NIC" = n."Network Device"
`

const hostNetworkPolicyRowsQuery = `
SELECT p.*
FROM network_host_network_policies p
JOIN (` + singleSourceHostIDsQuery + `) h ON h."Object ID" = p."Host ID"
`

const hostNetworkPoliciesQuery = `
SELECT
    p."Host ID",
    LIST(
        {
            'SwitchName': p."Switch",
            'SwitchID': p."Switch ID",
            'SwitchType': p."Switch Type",
            'PortGroupName': p."Port Group",
            'PortGroupID': p."Port Group ID",
            'TeamingJSON': COALESCE(p."Teaming"::VARCHAR, 'null'),
            'LACPJSON': COALESCE(p."LACP"::VARCHAR, 'null')
        }
        ORDER BY p."Switch", p."Switch ID", p."Port Group", p."Port Group ID", p."Teaming", p."LACP"
    ) AS policies
FROM (` + hostNetworkPolicyRowsQuery + `) p
GROUP BY p."Host ID"
`

const hostVMkernelInterfacesQuery = `
SELECT host_id, interfaces
FROM network_host_interfaces
WHERE host_id IN (` + singleSourceHostIDsQuery + `)
`

const datastoreBackingInfoQuery = `
-- Resolve each datastore backing device's transport and vendor/model through datastore hosts, SCSI LUNs, and HBAs.
backing_paths AS (
    SELECT
        ds.datastore_row_id,
        CASE
            WHEN LOWER(TRIM(hba."Protocol")) IN ('fibrechannel', 'fibre channel', 'fc') THEN 'FibreChannel'
            ELSE NULLIF(TRIM(hba."Protocol"), '')
        END AS protocol,
        NULLIF(TRIM(scsi."LUN Vendor"), '') AS vendor,
        NULLIF(TRIM(scsi."LUN Model"), '') AS model
    FROM vm_datastores ds
    CROSS JOIN UNNEST(COALESCE(
        TRY(from_json(NULLIF(ds."Backing Devices", ''), '["VARCHAR"]')),
        []::VARCHAR[]
    )) AS backing(device)
    JOIN backing_datastore_hosts member_host
        ON member_host.datastore_row_id = ds.datastore_row_id
    LEFT JOIN backing_scsi scsi
        ON scsi."Host ID" = member_host.host_id
        AND NULLIF(LOWER(TRIM(scsi."Canonical Name")), '') =
            NULLIF(LOWER(TRIM(backing.device)), '')
    LEFT JOIN backing_hbas hba
        ON hba."Host ID" = scsi."Host ID"
        AND NULLIF(TRIM(hba."Device"), '') = NULLIF(TRIM(scsi."HBA Device"), '')
),
-- Aggregate distinct protocols, vendors, and models per datastore, excluding unknown protocols.
backing_info AS (
    SELECT
        datastore_row_id,
        string_agg(DISTINCT protocol, ', ' ORDER BY protocol)
            FILTER (WHERE protocol IS NOT NULL AND LOWER(TRIM(protocol)) != 'unknown') AS protocols,
        string_agg(
            DISTINCT vendor, ', ' ORDER BY vendor
        ) FILTER (WHERE vendor IS NOT NULL) AS vendor,
        string_agg(
            DISTINCT model, ', ' ORDER BY model
        ) FILTER (WHERE model IS NOT NULL) AS model
    FROM backing_paths
    GROUP BY datastore_row_id
)
`

const vmDatastoreBackingInfoQuery = `
backing_datastore_hosts AS (SELECT * FROM storage_datastore_hosts),
backing_scsi AS (SELECT * FROM storage_scsi),
backing_hbas AS (SELECT * FROM storage_hbas),
` + datastoreBackingInfoQuery

// vmGetQuery fetches a single VM by ID with full details (disks, NICs, concerns)
// plus utilization data from the latest rightsizing report.
// filtered_vm is resolved first to scope all subsequent CTEs to one VM,
// preventing full-table aggregations.
const vmGetQuery = `
filtered_vm AS (
    SELECT * FROM vinfo WHERE "VM ID" = ?
),
metadata_values AS (
    SELECT metadata.key, list(metadata.value ORDER BY metadata.value) AS values
    FROM vm_metadata metadata
    JOIN filtered_vm fv ON metadata.vm_id = fv."VM ID"
    GROUP BY metadata.key
),
metadata_agg AS (
    SELECT map(list(key ORDER BY key), list(values ORDER BY key)) AS entries
    FROM metadata_values
),
-- Datastores referenced by this VM's disks.
vm_datastores AS (
    SELECT ds.*
    FROM storage_datastores ds
    WHERE EXISTS (
        SELECT 1
        FROM storage_disk_datastores resolved
        JOIN filtered_vm fv ON resolved."VM ID" = fv."VM ID"
        WHERE resolved.datastore_row_id = ds.datastore_row_id
    )
),
` + vmDatastoreBackingInfoQuery + `,
guest_disks AS (
    SELECT p."VM ID", LIST({
        'DiskPath': p."Disk Path",
        'FilesystemType': p."Filesystem Type",
        'Capacity': p."Capacity MiB",
        'FreeSpace': p."Free MiB"
    } ORDER BY p."Disk Path", p.rowid) AS guest_disks
    FROM vpartition p
    JOIN filtered_vm fv ON p."VM ID" = fv."VM ID"
    WHERE NULLIF(TRIM(p."Disk Path"), '') IS NOT NULL
    GROUP BY p."VM ID"
),
disks AS (
    SELECT
        dk."VM ID",
        LIST({
            'Key': dk."Disk Key",
            'UnitNumber': dk."Unit #",
            'File': COALESCE(dk."Path", dk."Disk Path"),
            'Capacity': COALESCE(dk."Capacity MiB", 0),
            'Shared': dk."Sharing mode",
            'RDM': dk."Raw",
            'RDMLunUUID': dk."RDM LUN UUID",
            'RDMDeviceName': dk."RDM Device Name",
            'RDMCompatibilityMode': dk."RDM Compatibility Mode",
            'RDMBackingUUID': dk."RDM Backing UUID",
            'RDMHostID': rdm_match.host_id,
            'RDMHostLunKey': rdm_match.lun_key,
            'RDMHostLunCanonicalName': rdm_match.canonical_name,
            'RDMHostLunUUID': rdm_match.lun_uuid,
            'ThinProvisioned': dk."Thin Provisioned",
            'EagerlyScrubbed': dk."Eagerly Scrubbed",
            'Bus': dk."Shared Bus",
            'Mode': dk."Disk Mode",
            'Serial': dk."Disk UUID",
            'Thin': dk."Thin",
            'Controller': dk."Controller",
            'Label': dk."Label",
            'SCSIUnit': dk."SCSI Unit #",
            'Datastore': COALESCE(ds."Object ID", ''),
            'DatastoreName': COALESCE(ds."Name", ''),
            'DatastoreType': COALESCE(ds."Type", ''),
            'DatastoreFilesystemType': COALESCE(to_json(ds)->>'Filesystem Type', ''),
            'DatastoreFilesystemMajorVersion': COALESCE(TRY_CAST(to_json(ds)->>'Filesystem Major Version' AS INTEGER), 0),
            'DatastoreStorageProtocol': COALESCE(
                NULLIF(backing_info.protocols, ''),
                CASE
                    WHEN LOWER(TRIM(to_json(ds)->>'Storage Protocol')) IN ('fibrechannel', 'fibre channel', 'fc') THEN 'FibreChannel'
                    ELSE NULLIF(TRIM(to_json(ds)->>'Storage Protocol'), '')
                END,
                ''
            ),
            'DatastoreBackingDeviceIDs': COALESCE(
                TRY(from_json(NULLIF(ds."Backing Devices", ''), '["VARCHAR"]')),
                []::VARCHAR[]
            ),
            'DatastoreVendor': COALESCE(backing_info.vendor, ''),
            'DatastoreModel': COALESCE(backing_info.model, ''),
            'DatastoreStorageArrays': ds."Storage Arrays",
            'DatastoreStorageContainerID': ds."Storage Container ID"
        }) AS disks
    FROM vdisk dk
    JOIN filtered_vm fv ON dk."VM ID" = fv."VM ID"
    LEFT JOIN storage_disk_datastores resolved
        ON resolved.disk_row_id = dk.rowid AND resolved."VM ID" = dk."VM ID"
    LEFT JOIN storage_rdm_lun_matches rdm_match ON rdm_match.disk_row_id = dk.rowid
    LEFT JOIN storage_datastores ds ON ds.datastore_row_id = resolved.datastore_row_id
    LEFT JOIN backing_info ON backing_info.datastore_row_id = ds.datastore_row_id
    GROUP BY dk."VM ID"
),
nics AS (
    SELECT
        vnetwork."VM ID",
        LIST({
            'Network': "Network",
            'PortGroup': ng.port_group,
            'MAC': "Mac Address",
            'Label': NULLIF("NIC label", ''),
            'Adapter': "Adapter",
            'Switch': "Switch",
            'Connected': "Connected",
            'StartsConnected': "Starts Connected",
            'Type': "Type",
            'VlanID': "VLAN",
            'IPv4Addresses': "IPv4 Addresses",
            'IPv6Addresses': "IPv6 Addresses"
        } ORDER BY "Mac Address" ASC) AS nics
    FROM vnetwork
    LEFT JOIN network_adapter_links ng ON ng.nic_row_id = vnetwork.rowid
    JOIN filtered_vm fv ON vnetwork."VM ID" = fv."VM ID"
    GROUP BY vnetwork."VM ID"
),
host_nics AS (
    SELECT n."Host ID",
        LIST({
            'ID': n."Network Device",
            'LinkSpeedMbps': n."Speed",
            'Make': n."Make",
            'Model': n."Model",
            'Connections': COALESCE(n.connections, [])
        }
            ORDER BY n."Network Device") AS nics
    FROM (` + hostPhysicalNICsQuery + `) n
    WHERE n."Host ID" IN (SELECT "Host ID" FROM filtered_vm)
      AND n."Host ID" != ''
    GROUP BY n."Host ID"
),
concerns_agg AS (
    SELECT
        "VM_ID",
        LIST({
            'Id': "Concern_ID",
            'Label': "Label",
            'Category': "Category",
            'Assessment': "Assessment"
        }) AS concerns
    FROM concerns
    JOIN filtered_vm fv ON concerns."VM_ID" = fv."VM ID"
    GROUP BY "VM_ID"
),
groups_agg AS (
    SELECT
        u.vm_id,
        ARRAY_AGG(DISTINCT grp.name) AS groups
    FROM group_matches gm
    JOIN groups grp ON gm.group_id = grp.id
    , UNNEST(gm.vm_ids) AS u(vm_id)
    JOIN filtered_vm fv ON u.vm_id = fv."VM ID"
    GROUP BY u.vm_id
),
products_agg AS (
	SELECT 
		"VM_ID",
		list({
				'key':"key",
				'classId':"class_id",
				'instanceId':"instance_id",
				'name':"name",
				'vendor':"vendor",
				'version':"version",
				'fullVersion':"full_version",
				'vendorUrl':"vendor_url",
				'productUrl':"product_url",
				'appUrl':"app_url"
			}) as products 
		FROM vm_vapp_products
		JOIN filtered_vm fv ON vm_vapp_products."VM_ID" = fv."VM ID"
		GROUP BY "VM_ID"
)
SELECT
    COALESCE(i."VM ID", '') AS "ID",
    COALESCE(i."VM", '') AS "Name",
    COALESCE(i."Annotation", '') AS "Annotation",
    COALESCE(i."Folder ID", i."Folder", '') AS "Folder",
    COALESCE(i."Host", '') AS "Host",
    COALESCE(i."SMBIOS UUID", i."VM UUID", '') AS "UUID",
    COALESCE(i."Firmware", '') AS "Firmware",
    COALESCE(i."Powerstate", '') AS "PowerState",
    COALESCE(i."Connection state", '') AS "ConnectionState",
    COALESCE(i."FT State" IN ('enabled', 'running', 'starting', 'needSecondary', 'primary', 'secondary'), false) AS "FaultToleranceEnabled",
    COALESCE(i."CPUs", 0) AS "CpuCount",
    COALESCE(i."Memory", 0) AS "MemoryMB",
    COALESCE(i."OS according to the configuration file", '') AS "GuestName",
    COALESCE(i."OS according to the VMware Tools", '') AS "GuestNameFromVmwareTools",
    COALESCE(i."DNS Name", '') AS "HostName",
    COALESCE(i."Primary IP Address", '') AS "IpAddress",
    CAST(COALESCE(i."In Use MiB", 0) AS BIGINT) * 1024 * 1024 AS "StorageUsed",
    COALESCE(i."Template", false) AS "IsTemplate",
    COALESCE(i."CBT", false) AS "ChangeTrackingEnabled",
    COALESCE(i."EnableUUID", false) AS "DiskEnableUuid",
    COALESCE(i."Datacenter", '') AS "Datacenter",
    COALESCE(i."Cluster", '') AS "Cluster",
    COALESCE(i."HW version", '') AS "HWVersion",
    COALESCE(i."Total disk capacity MiB", 0) AS "TotalDiskCapacityMiB",
    COALESCE(i."Provisioned MiB", 0) AS "ProvisionedMiB",
    COALESCE(i."Resource pool", '') AS "ResourcePool",
    COALESCE(i."OsDiskComplexity", 0) AS "OsDiskComplexity",
    COALESCE(i."migration_excluded", false) AS "MigrationExcluded",
    COALESCE(CAST(i."labels" AS VARCHAR[]), [])::VARCHAR[] AS "Labels",
    COALESCE(g.groups, [])::VARCHAR[] AS "Groups",
    COALESCE(c."Hot Add", false) AS "CpuHotAddEnabled",
    COALESCE(c."Hot Remove", false) AS "CpuHotRemoveEnabled",
    COALESCE(c."Sockets", 0) AS "CpuSockets",
    COALESCE(c."Cores p/s", 0) AS "CoresPerSocket",
    COALESCE(m."Hot Add", false) AS "MemoryHotAddEnabled",
    COALESCE(m."Ballooned", 0) AS "BalloonedMemory",
    COALESCE(gd.guest_disks, []) AS "GuestDisks",
    COALESCE(d.disks, []) AS "Disks",
    COALESCE(n.nics, []) AS "NICs",
    LIST_FILTER(
        LIST_VALUE(i."Network #1", i."Network #2", i."Network #3", i."Network #4",
                   i."Network #5", i."Network #6", i."Network #7", i."Network #8"),
        lambda x: x IS NOT NULL AND x != '' AND x != 'VM'
    ) AS "Networks",
    COALESCE(con.concerns, []) AS "Concerns",
    u.moid,
    u.vm_name,
    u.provisioned_cpus,
    u.provisioned_memory_mb,
    u.provisioned_disk_kb,
    u.cpu_avg_pct,
    u.cpu_p95_pct,
    u.cpu_max_pct,
    u.cpu_latest_pct,
    u.mem_avg_pct,
    u.mem_p95_pct,
    u.mem_max_pct,
    u.mem_latest_pct,
    u.disk_pct,
    u.confidence_pct,
    COALESCE(i."guest_apps", '[]') AS "GuestApps",
    COALESCE(metadata.entries, map()) AS "Metadata",
    COALESCE(ins.status, 'not_started') AS "InspectionState",
    COALESCE(ins.details, '') AS "InspectionDetails",
    COALESCE(ins.error, '') AS "InspectionError",
    COALESCE(i."NICs", 0) AS "NICCount",
    COALESCE(hn.nics, []) AS "HostPhysicalNICs",
    COALESCE(hp.policies, []) AS "HostNetworkPolicies",
    COALESCE(vapp.products, []) AS "products",
    COALESCE(hv.interfaces, '[]') AS "HostVMkernelInterfaces"
FROM filtered_vm i
CROSS JOIN metadata_agg metadata
LEFT JOIN host_nics hn ON hn."Host ID" = i."Host ID"
LEFT JOIN (` + hostVMkernelInterfacesQuery + `) hv ON hv.host_id = i."Host ID"
LEFT JOIN (` + hostNetworkPoliciesQuery + `) hp ON hp."Host ID" = i."Host ID"
LEFT JOIN vcpu c ON i."VM ID" = c."VM ID"
LEFT JOIN vmemory m ON i."VM ID" = m."VM ID"
LEFT JOIN guest_disks gd ON i."VM ID" = gd."VM ID"
LEFT JOIN disks d ON i."VM ID" = d."VM ID"
LEFT JOIN nics n ON i."VM ID" = n."VM ID"
LEFT JOIN concerns_agg con ON i."VM ID" = con."VM_ID"
LEFT JOIN groups_agg g ON i."VM ID" = g.vm_id
LEFT JOIN rightsizing_vm_utilization u
    ON u.moid = i."VM ID"
    AND u.report_id = (
        SELECT id FROM rightsizing_reports
        WHERE written_batch_count > 0
        ORDER BY created_at DESC LIMIT 1
    )
LEFT JOIN vm_inspection_status ins ON i."VM ID" = ins."VM ID"
LEFT JOIN products_agg vapp ON i."VM ID" = vapp.vm_id
`

// vmFilterOptionsQuery returns distinct values available for VM filters.
const vmFilterOptionsQuery = `
WITH metadata_values AS (
    SELECT key, list(DISTINCT value ORDER BY value) AS values
    FROM vm_metadata
    GROUP BY key
)
SELECT
    (SELECT COALESCE(list(DISTINCT "Cluster" ORDER BY "Cluster"), [])
     FROM vinfo WHERE "Cluster" IS NOT NULL AND "Cluster" != '') AS clusters,
    (SELECT COALESCE(list(DISTINCT "Datacenter" ORDER BY "Datacenter"), [])
     FROM vinfo WHERE "Datacenter" IS NOT NULL AND "Datacenter" != '') AS datacenters,
    (SELECT COALESCE(list(DISTINCT "Label" ORDER BY "Label"), [])
     FROM concerns WHERE "Label" IS NOT NULL AND "Label" != '') AS concern_labels,
    (SELECT COALESCE(list(DISTINCT "Category" ORDER BY "Category"), [])
     FROM concerns WHERE "Category" IS NOT NULL AND "Category" != '') AS concern_categories,
    (SELECT COALESCE(list(DISTINCT app_name ORDER BY app_name), [])
     FROM vm_applications) AS applications,
    (SELECT COALESCE(list(DISTINCT "OS according to the configuration file"
            ORDER BY "OS according to the configuration file"), [])
     FROM vinfo
     WHERE "OS according to the configuration file" IS NOT NULL
       AND "OS according to the configuration file" != '') AS os_configs,
    (SELECT COALESCE(list(DISTINCT "OS according to the VMware Tools"
            ORDER BY "OS according to the VMware Tools"), [])
     FROM vinfo
     WHERE "OS according to the VMware Tools" IS NOT NULL
       AND "OS according to the VMware Tools" != '') AS os_tools,
    (SELECT COALESCE(map(list(key ORDER BY key), list(values ORDER BY key)), map())
     FROM metadata_values) AS metadata
`

// vmOutputQuery is the base aggregated output query that produces one row per VM.
// Filters should be applied via Where clauses on the VM ID.
var vmOutputQuery = sq.Select(
	`v."VM ID" AS id`,
	`v."VM" AS name`,
	`v."Powerstate" AS power_state`,
	`COALESCE(v."Cluster", '') AS cluster`,
	`COALESCE(v."Datacenter", '') AS datacenter`,
	`COALESCE(v."CPUs", 0) AS cpu_count`,
	`v."Memory" AS memory`,
	`COALESCE(d.total_disk, 0) AS disk_size`,
	`COALESCE(c.issues_count, 0) AS issue_count`,
	`COALESCE(i.status, 'not_started') AS status`,
	`COALESCE(i.details, '') AS details`,
	`COALESCE(v."Template", false) AS template`,
	`COALESCE(crit.critical_count, 0) = 0 AS migratable`,
	`COALESCE(i.error, '') AS error`,
	`COALESCE((SELECT COUNT(*)::BIGINT FROM vm_inspection_concerns ic WHERE ic."VM ID" = v."VM ID" AND ic.inspection_id = (SELECT MAX(inspection_id) FROM vm_inspection_concerns imx WHERE imx."VM ID" = v."VM ID")), 0) AS inspection_concern_count`,
	`COALESCE(g.groups, [])::VARCHAR[] AS groups`,
	`v."migration_excluded" AS migration_excluded`,
	`COALESCE(CAST(v."labels" AS VARCHAR[]), [])::VARCHAR[] AS labels`,
	`COALESCE(v."OS according to the configuration file", '') AS guest_name`,
	`COALESCE(v."OS according to the VMware Tools", '') AS guest_name_from_vmware_tools`,
	`COALESCE(NULLIF(TRIM(v."OS according to the VMware Tools"), ''), NULLIF(TRIM(v."OS according to the configuration file"), ''), '') AS guest_os`,
).From("vinfo v").
	LeftJoin(`(SELECT "VM_ID", COUNT(*) AS issues_count FROM concerns GROUP BY "VM_ID") c ON v."VM ID" = c."VM_ID"`).
	LeftJoin(`(SELECT "VM_ID", COUNT(*) AS critical_count FROM concerns WHERE "Category" = 'Critical' GROUP BY "VM_ID") crit ON v."VM ID" = crit."VM_ID"`).
	LeftJoin(`(SELECT "VM ID", SUM("Capacity MiB") AS total_disk FROM vdisk GROUP BY "VM ID") d ON v."VM ID" = d."VM ID"`).
	LeftJoin(`vm_inspection_status i ON v."VM ID" = i."VM ID"`).
	LeftJoin(`(
		SELECT u.vm_id, ARRAY_AGG(DISTINCT grp.name) AS groups
		FROM group_matches gm
		JOIN groups grp ON gm.group_id = grp.id
		, UNNEST(gm.vm_ids) AS u(vm_id)
		GROUP BY u.vm_id
	) g ON v."VM ID" = g.vm_id`)

// vmFilterSubquery is the base flat JOIN query for filtering.
// Filters should be applied via Where clauses, then use the result to get DISTINCT VM IDs.
var vmFilterSubquery = sq.Select(`DISTINCT v."VM ID"`).
	From("vinfo v").
	LeftJoin(`vm_metadata metadata ON metadata.vm_id = v."VM ID"`).
	LeftJoin(`vcluster vc ON vc."Name" = v."Cluster"`).
	LeftJoin(`vdisk dk ON v."VM ID" = dk."VM ID"`).
	LeftJoin(`concerns c ON v."VM ID" = c."VM_ID"`).
	LeftJoin(`vm_inspection_status i ON v."VM ID" = i."VM ID"`).
	LeftJoin(`vcpu cpu ON v."VM ID" = cpu."VM ID"`).
	LeftJoin(`vmemory mem ON v."VM ID" = mem."VM ID"`).
	LeftJoin(`vnetwork net ON v."VM ID" = net."VM ID"`).
	LeftJoin(`(SELECT "VM_ID", COUNT(*) AS issues_count FROM concerns GROUP BY "VM_ID") cc ON v."VM ID" = cc."VM_ID"`).
	LeftJoin(`(SELECT "VM_ID", COUNT(*) AS critical_count FROM concerns WHERE "Category" = 'Critical' GROUP BY "VM_ID") crit ON v."VM ID" = crit."VM_ID"`).
	LeftJoin(`(SELECT "VM ID", SUM("Capacity MiB") AS total_disk FROM vdisk GROUP BY "VM ID") d ON v."VM ID" = d."VM ID"`).
	LeftJoin(`(WITH ` + duckdb_parser.DatastoreResolutionQuery() + `
		SELECT ds.*, resolved.disk_row_id, resolved."VM ID" AS resolved_vm_id
		FROM storage_disk_datastores resolved
		JOIN storage_datastores ds ON ds.datastore_row_id = resolved.datastore_row_id
	) ds ON ds.disk_row_id = dk.rowid AND ds.resolved_vm_id = v."VM ID"`).
	LeftJoin(`vm_inspection_concerns ic ON v."VM ID" = ic."VM ID" AND ic.inspection_id = (SELECT MAX(inspection_id) FROM vm_inspection_concerns imx WHERE imx."VM ID" = v."VM ID")`).
	LeftJoin(`(
SELECT moid, vm_name,
       provisioned_cpus, provisioned_memory_mb, provisioned_disk_kb,
       cpu_avg_pct, cpu_p95_pct, cpu_max_pct, cpu_latest_pct,
       mem_avg_pct, mem_p95_pct, mem_max_pct, mem_latest_pct,
       disk_pct, confidence_pct
FROM rightsizing_vm_utilization
WHERE report_id = (
      SELECT id FROM rightsizing_reports
      WHERE written_batch_count > 0
      ORDER BY created_at DESC LIMIT 1
  )) as utilization ON v."VM ID" = utilization.moid`).
	LeftJoin(`vm_applications va ON v."VM ID" = va.vm_id`).
	LeftJoin(`(
		SELECT u.vm_id, ARRAY_AGG(DISTINCT grp.name) AS groups
		FROM group_matches gm
		JOIN groups grp ON gm.group_id = grp.id
		, UNNEST(gm.vm_ids) AS u(vm_id)
		GROUP BY u.vm_id
	) g ON v."VM ID" = g.vm_id`).
	LeftJoin(`vm_vapp_products ON vm_vapp_products."VM_ID" = v."VM ID"`)

// vmApplianceDetectionQuery builds the flat VM rows appliance rules are
// evaluated against. It reads vinfo plus the per-VM disk capacity total and
// skips the nested collections built by vmGetQuery.
var vmApplianceDetectionQuery = sq.Select(
	`v."VM ID" AS id`,
	`COALESCE(v."VM", '') AS name`,
	`COALESCE(v."Annotation", '') AS annotation`,
	`COALESCE(v."Folder", '') AS folder`,
	`COALESCE(v."Host", '') AS host`,
	`COALESCE(v."SMBIOS UUID", v."VM UUID", '') AS uuid`,
	`COALESCE(v."Firmware", '') AS firmware`,
	`COALESCE(v."Powerstate", '') AS power_state`,
	`COALESCE(v."Connection state", '') AS connection_state`,
	`COALESCE(v."CPUs", 0) AS cpu_count`,
	`COALESCE(c."Cores p/s", 0) AS cores_per_socket`,
	`COALESCE(v."Memory", 0) AS memory_mb`,
	`COALESCE(d.total, 0)::BIGINT AS disk_size`,
	`COALESCE(v."NICs", 0) AS nic_count`,
	`COALESCE(v."Datacenter", '') AS datacenter`,
	`COALESCE(v."Cluster", '') AS cluster`,
	`COALESCE(v."DNS Name", '') AS host_name`,
	`COALESCE(v."Primary IP Address", '') AS ip_address`,
	`COALESCE((SELECT list("Capacity MiB" ORDER BY "Disk Key") FROM vdisk vd WHERE vd."VM ID" = v."VM ID"), []) AS disk_sizes`,
).From("vinfo v").
	LeftJoin(`vcpu c ON c."VM ID" = v."VM ID"`).
	LeftJoin(`(
		SELECT "VM ID", SUM("Capacity MiB") AS total
		FROM vdisk
		GROUP BY 1
	) d ON d."VM ID" = v."VM ID"`)
