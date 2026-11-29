# API Reference

Base URL: `/api/v1`

## Endpoints

| Method | Path | Description |
|--------|------|-------------|
| GET | `/agent` | [Get agent status](#get-apiv1agent) |
| POST | `/agent` | [Change agent mode](#post-apiv1agent) |
| GET | `/collector` | [Get collector status](#get-apiv1collector) |
| POST | `/collector` | [Start inventory collection](#post-apiv1collector) |
| DELETE | `/collector` | [Stop collection](#delete-apiv1collector) |
| GET | `/inventory` | [Get collected inventory](#get-apiv1inventory) |
| GET | `/version` | [Get agent version](#get-apiv1version) |
| GET | `/vms` | [List VMs (filtered, sorted, paginated)](#get-apiv1vms) |
| GET | `/vms/{id}` | [Get VM details](#get-apiv1vmsid) |
| POST | `/vms/{id}/inspection` | [Add VM to inspection queue](#post-apiv1vmsidinspection) |
| DELETE | `/vms/{id}/inspection` | [Remove VM from inspection queue](#delete-apiv1vmsidinspection) |
| GET | `/inspector` | [Get inspector status](#get-apiv1inspector) |
| POST | `/inspector` | [Start inspection](#post-apiv1inspector) |
| DELETE | `/inspector` | [Stop inspector](#delete-apiv1inspector) |
| PUT | `/inspector/credentials` | [Set vCenter credentials](#put-apiv1inspectorcredentials) |
| GET | `/inspector/vddk` | [Get VDDK status](#get-apiv1inspectorvddk) |
| PUT | `/inspector/vddk` | [Upload VDDK tarball](#put-apiv1inspectorvddk) |
| GET | `/groups` | [List groups](#get-apiv1groups) |
| POST | `/groups` | [Create group](#post-apiv1groups) |
| GET | `/groups/{id}` | [Get group with VMs](#get-apiv1groupsid) |
| PATCH | `/groups/{id}` | [Update group](#patch-apiv1groupsid) |
| DELETE | `/groups/{id}` | [Delete group](#delete-apiv1groupsid) |

---

## Agent

### GET /api/v1/agent

Returns the current agent status including console connection state.

```bash
curl http://localhost:8000/api/v1/agent
```

#### Response

```json
{
  "mode": "connected",
  "console_connection": "connected"
}
```

| Field | Type | Description |
|-------|------|-------------|
| `mode` | string | Target mode: `connected` or `disconnected` |
| `console_connection` | string | Current console connection status: `connected` or `disconnected` |
| `error` | string | Connection error description (omitted when no error) |

### POST /api/v1/agent

Changes the agent mode.

```bash
curl -X POST http://localhost:8000/api/v1/agent \
  -H "Content-Type: application/json" \
  -d '{"mode": "connected"}'
```

#### Request Body

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `mode` | string | yes | `connected` or `disconnected` |

#### Response

**200 OK** — returns the updated `AgentStatus` object.

#### Errors

| Status | Condition |
|--------|-----------|
| 400 | Invalid request |
| 409 | Mode conflict |

---

## Collector

### GET /api/v1/collector

Returns the collector status.

```bash
curl http://localhost:8000/api/v1/collector
```

#### Response

```json
{
  "status": "collected"
}
```

| Field | Type | Description |
|-------|------|-------------|
| `status` | string | `ready`, `connecting`, `collecting`, `parsing`, `collected`, or `error` |
| `error` | string | Error message (present only when status is `error`) |

### POST /api/v1/collector

Starts inventory collection with vCenter credentials.

```bash
curl -X POST http://localhost:8000/api/v1/collector \
  -H "Content-Type: application/json" \
  -d '{"url": "https://vcenter.local", "username": "admin", "password": "secret"}'
```

#### Request Body

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `url` | string | yes | vCenter URL |
| `username` | string | yes | vCenter username |
| `password` | string | yes | vCenter password |

#### Response

**202 Accepted** — returns the `CollectorStatus` object.

#### Errors

| Status | Condition |
|--------|-----------|
| 400 | Invalid request |
| 409 | Collection already in progress |

### DELETE /api/v1/collector

Stops the current collection.

```bash
curl -X DELETE http://localhost:8000/api/v1/collector
```

#### Response

**200 OK** — returns the `CollectorStatus` object.

---

## Inventory

### GET /api/v1/inventory

Returns the collected inventory data.

Host records under `vcenter.infra.hosts` and `clusters[*].infra.hosts` can include:

- `storageAdapters`: device name, source key/type/protocol, model, driver, and node/port WWNs. WWNs are strings and retain leading zeros.
- `storageLuns`: canonical name, source SCSI key, source-provided LUN UUID, vendor/model, and distinct sorted `adapterDevices` associations. The optional `multipath` field describes a LUN on that host. It includes the source policy, the reported paths and their states, and working status when supplied. `reportedPathCount` counts explicit paths regardless of state. Zero represents a reported empty list. An omitted count represents unavailable path data. RVTools reports up to eight slots per LUN and can report the same adapter more than once.
- `nvmeTopology`: interfaces with adapter references, connected controllers and their transport types, and attached namespaces. Namespace IDs are scoped to their controller.

These optional fields also apply to v2 latest/collection inventory and group inventory responses. Missing or conflicting facts are omitted. An absent array does not establish that collection was complete or that the host has no storage. Existing cached inventories remain unchanged until rebuilt. Group host membership follows the existing inventory behavior.

LUN records describe storage visible to the host. Host LUN UUIDs, datastore backing IDs, and VM disk RDM LUN UUIDs are separate source facts. Published target transport can include FC WWNs and an FCoE VLAN ID. Raw network addresses, MACs, iSCSI names or aliases, NVMe subsystem NQNs, and NVMe controller serials stay in collection storage.

Datastore records under `vcenter.infra.datastores` and `clusters[*].infra.datastores` can also include `storageArrays`, a list of source VASA records with optional `uuid`, `name`, `vendorId`, and `modelId`, and a separate optional `storageContainerId`. These fields propagate through Agent v2 and Analyzer v1 inventory responses and existing JSON bundles. Array UUIDs and vendor/model IDs remain separate from device inquiry vendor/model, backing-device NAA values, host/RDM LUN UUIDs, containers, and protocol endpoints.

Current source coverage is Forklift vVol datastores when vCenter supplies VASA records. Equivalent RVTools identity and generic VMFS/NFS array discovery are not established. Missing facts remain omitted; no identity is inferred from NFS hostnames/exports or LUN inquiry data. Partial source records retain their supplied fields without inventing a UUID, and multiple records remain attached to their owning datastore. An absent list does not establish that the datastore has no backing array. Runtime VASA availability has not been verified in this local implementation and must be checked before closing OMA-2512.

The `datastores` CSV export (`datastores.csv`) and Excel `Datastores` sheet append `storage_arrays` and `storage_container_id` columns. `storage_arrays` contains the stored JSON array of source records, preserving each array's UUID/name/vendor ID/model ID association and partial records in one cell. The export keeps one row per datastore, including when arrays are shared between datastores. Missing arrays, empty array lists, and missing container IDs produce blank cells. Existing columns retain their order and meaning; the new fields use the existing CSV escaping and spreadsheet formula sanitization. Agent and Analyzer use the same export pipeline.

```bash
curl http://localhost:8000/api/v1/inventory
```

#### Query Parameters

| Parameter | Type | Default | Description |
|-----------|------|---------|-------------|
| `withAgentId` | boolean | `false` | If `true`, wraps the inventory with the agent ID (compatible with manual inventory upload) |
| `group_id` | string | | Filter inventory to VMs matching this group's filter expression |

#### Errors

| Status | Condition |
|--------|-----------|
| 404 | Inventory not available (collection hasn't run yet) |

---

## Collection storage exports

Use `GET /api/v2/collections/{id}/export` in Agent or `GET /api/v1/collections/{id}/export` in Analyzer. Pass the requested scopes as a comma-separated `scope` value. Use `format=zip` for CSV files in a ZIP archive or `format=xlsx` for an Excel workbook.

| Scope | CSV file | Excel sheet | Rows |
|-------|----------|-------------|------|
| `multipath-luns` | `multipath-luns.csv` | Multipath LUNs | One row per vCenter, host, and LUN with multipath observations, including policy-only observations. |
| `multipath-paths` | `multipath-paths.csv` | Multipath Paths | One row per reported path, including multiple paths through the same adapter. |
| `nvme-topology` | `nvme-topology.csv` | NVMe Topology | One row per namespace under its interface and controller. Interfaces without controllers and controllers without namespaces have their own rows. `record_type` identifies which object the row represents. |

Join the two multipath exports using `vcenter_id`, `host_id`, and `lun_id` together. `reported_path_count` includes all retained paths for that LUN. The `path_source` column identifies the source, including RVTools numbered slots where available. A blank means the source supplied no usable value. `0` denotes an explicitly empty path list, and `false` denotes a reported non-working path. Collections without storage observations return headers with no data rows. Workbook identifiers and WWNs are written as text.

The exported target fields are transport type, protocol, node/port WWNs, and VLAN ID. The NVMe export includes reported interface, adapter, controller, and namespace references plus transport, vendor, model, firmware, and namespace block metadata.

Collection migration 011 creates the host storage tables when they are missing. Rolling it back removes its migration history entry and preserves the tables and collected rows.

---

## Version

### GET /api/v1/version

Returns the agent version and git commit.

```bash
curl http://localhost:8000/api/v1/version
```

#### Response

```json
{
  "version": "v2.0.0",
  "gitCommit": "abc1234",
  "uiGitCommit": "def5678"
}
```

| Field | Type | Description |
|-------|------|-------------|
| `version` | string | Agent version (e.g. `v2.0.0`) |
| `gitCommit` | string | Git commit SHA used to build the agent |
| `uiGitCommit` | string | Git commit SHA of the UI used to build the agent |

---

## VMs

### GET /api/v1/vms

Returns a paginated list of VMs with filtering and sorting capabilities.

#### Query Parameters

| Parameter | Type | Description |
|-----------|------|-------------|
| `byExpression` | string | Filter by expression (DSL). See [Filter by Expression](filter-by-expression.md) for grammar and all supported fields. |
| `sort` | array | Sort fields with direction (e.g., `name:asc`, `cluster:desc`) |
| `page` | integer | Page number (default: 1) |
| `pageSize` | integer | Items per page (default: 20, max: 100) |

**Valid sort fields:** `name`, `vCenterState`, `cluster`, `diskSize`, `memory`, `issues`

#### Examples

Get all VMs:

```bash
curl http://localhost:8000/api/v1/vms
```

Filter by expression:

```bash
curl -G "http://localhost:8000/api/v1/vms" --data-urlencode "byExpression=cluster = 'production' and memory >= 8GB"
```

Filter by substring match:

```bash
curl -G "http://localhost:8000/api/v1/vms" --data-urlencode "byExpression=name like 'prod'"
```

Sort by cluster ascending, then by name descending:

```bash
curl "http://localhost:8000/api/v1/vms?sort=cluster:asc&sort=name:desc"
```

Paginate results:

```bash
curl "http://localhost:8000/api/v1/vms?page=2&pageSize=10"
```

#### Response

```json
{
  "vms": [
    {
      "id": "vm-001",
      "name": "web-server-1",
      "vCenterState": "poweredOn",
      "cluster": "production",
      "datacenter": "DC1",
      "diskSize": 104857600,
      "memory": 4096,
      "issueCount": 0,
      "migratable": true,
      "template": false,
      "tags": ["production", "critical"],
      "inspectionStatus": {
        "state": "completed"
      },
      "inspectionConcernCount": 2
    }
  ],
  "total": 42,
  "page": 1,
  "pageCount": 5
}
```

#### Response Fields

| Field | Type | Description |
|-------|------|-------------|
| `id` | string | VM identifier |
| `name` | string | VM name |
| `vCenterState` | string | Power state (`poweredOn`, `poweredOff`, `suspended`) |
| `cluster` | string | Cluster name |
| `datacenter` | string | Datacenter name |
| `diskSize` | integer | Total disk size in MB |
| `memory` | integer | Memory size in MB |
| `issueCount` | integer | Number of migration issues |
| `migratable` | boolean | `true` if VM has no critical issues |
| `template` | boolean | `true` if VM is a template |
| `tags` | array | Distinct tags from all groups whose filter matches this VM |
| `inspectionStatus` | object | Current inspection status (omitted if inspection was never started for this VM) |
| `inspectionConcernCount` | integer | Number of inspection concerns from the latest persisted result (omitted if zero) |

### GET /api/v1/vms/{id}

Returns detailed information about a specific VM including disks, NICs, devices, and issues.

```bash
curl http://localhost:8000/api/v1/vms/vm-001
```

#### Response

```json
{
  "id": "vm-001",
  "name": "web-server-1",
  "uuid": "550e8400-e29b-41d4-a716-446655440000",
  "firmware": "efi",
  "powerState": "poweredOn",
  "connectionState": "connected",
  "host": "esxi-01.local",
  "datacenter": "DC1",
  "cluster": "production",
  "folder": "/vms/web",
  "cpuCount": 4,
  "coresPerSocket": 2,
  "memoryMB": 8192,
  "guestName": "Red Hat Enterprise Linux 8",
  "guestId": "rhel8_64Guest",
  "hostName": "webserver1.local",
  "ipAddress": "192.168.1.100",
  "storageUsed": 107374182400,
  "template": false,
  "migratable": true,
  "faultToleranceEnabled": false,
  "nestedHVEnabled": false,
  "toolsStatus": "toolsOk",
  "toolsRunningStatus": "guestToolsRunning",
  "disks": [
    {
      "key": 2000,
      "file": "[datastore1] vm-001/disk1.vmdk",
      "capacity": 107374182400,
      "shared": false,
      "rdm": false,
      "thinProvisioned": true,
      "bus": "scsi",
      "mode": "persistent"
    },
    {
      "key": 2001,
      "file": "[datastore1] vm-001/rdm1.vmdk",
      "capacity": 107374182400,
      "shared": false,
      "rdm": true,
      "rdmBacking": {
        "lunUuid": "lun-uuid-A",
        "deviceName": "/vmfs/devices/disks/naa.001",
        "compatibilityMode": "physical",
        "backingUuid": "backing-uuid-A",
        "hostLun": {
          "hostId": "host-12",
          "key": "key-vmlun-1",
          "canonicalName": "naa.001",
          "lunUuid": "lun-uuid-A"
        }
      },
      "eagerlyScrubbed": false,
      "bus": "scsi",
      "mode": "persistent"
    }
  ],
  "nics": [
    {
      "mac": "00:50:56:01:02:03",
      "network": "VM Network",
      "index": 0
    }
  ],
  "devices": [
    { "kind": "cdrom" }
  ],
  "issues": [
    {
      "label": "SharedDisk",
      "category": "Critical",
      "description": "VM has shared disks which are not supported for migration"
    }
  ],
  "inspection": {
    "concerns": [
      {
        "label": "UnsupportedDriver",
        "category": "Warning",
        "message": "VM uses a driver that may not be available on the target platform"
      }
    ]
  }
}
```

#### Response Fields

| Field | Type | Description |
|-------|------|-------------|
| `id` | string | Unique identifier for the VM in vCenter |
| `name` | string | Display name of the VM |
| `uuid` | string | Universally unique identifier assigned by vCenter |
| `firmware` | string | Firmware type (`bios` or `efi`) |
| `powerState` | string | Current power state (`poweredOn`, `poweredOff`, `suspended`) |
| `connectionState` | string | Connection state (`connected`, `disconnected`, `orphaned`, `inaccessible`) |
| `host` | string | ESXi host where the VM is running |
| `datacenter` | string | Name of the datacenter containing the VM |
| `cluster` | string | Name of the cluster containing the VM |
| `folder` | string | Inventory folder path containing the VM |
| `cpuCount` | integer | Total number of virtual CPUs |
| `coresPerSocket` | integer | Number of CPU cores per virtual socket |
| `cpuAffinity` | array | List of physical CPU IDs the VM is pinned to (omitted if not set) |
| `memoryMB` | integer | Memory allocated in megabytes |
| `guestName` | string | Guest OS name as reported by VMware Tools |
| `guestId` | string | VMware identifier for the guest OS type |
| `hostName` | string | Hostname of the guest OS |
| `ipAddress` | string | Primary IP address of the guest OS |
| `storageUsed` | integer | Total storage consumed in bytes |
| `template` | boolean | `true` if VM is a template |
| `migratable` | boolean | `true` if VM has no critical issues |
| `faultToleranceEnabled` | boolean | Whether VMware Fault Tolerance is enabled |
| `nestedHVEnabled` | boolean | Whether nested virtualization is enabled |
| `toolsStatus` | string | VMware Tools status (`toolsNotInstalled`, `toolsNotRunning`, `toolsOld`, `toolsOk`) |
| `toolsRunningStatus` | string | Whether VMware Tools is currently running |
| `disks` | array | List of virtual disks (see Disk Object) |
| `nics` | array | List of virtual NICs (see NIC Object) |
| `devices` | array | List of other virtual devices (see Device Object) |
| `issues` | array | List of issues affecting this VM (see Issue Object) |
| `inspection` | object | Inspection results with `concerns` array (omitted if no inspection results) |

#### Disk Object

| Field | Type | Description |
|-------|------|-------------|
| `key` | integer | Unique key identifying this disk within the VM |
| `file` | string | Path to the VMDK file in the datastore |
| `capacity` | integer | Disk capacity in bytes |
| `shared` | boolean | Whether disk is shared between multiple VMs |
| `rdm` | boolean | Whether this is a Raw Device Mapping |
| `rdmBacking` | object | Optional RDM backing identity (see RDM Backing Object) |
| `thinProvisioned` | boolean | Source-reported thin provisioning; omitted when unavailable |
| `eagerlyScrubbed` | boolean | Source-reported eager scrubbing; omitted when unavailable |
| `bus` | string | Bus type (`scsi`, `ide`, `sata`, `nvme`) |
| `mode` | string | Disk mode (`persistent`, `independent_persistent`, `independent_nonpersistent`) |
| `datastore` | object | Datastore backing this disk (see Virtual Machine Datastore Object) |

`thinProvisioned` and `eagerlyScrubbed` come from Forklift `thinProvisioned`/`eagerlyScrub` or RVTools `vDisk.Thin`/`vDisk.Eagerly Scrub`. A reported false is preserved as `false`; only unavailable values are omitted. The flags apply to ordinary disks as well as RDM disks.

#### RDM Backing Object

| Field | Type | Description |
|-------|------|-------------|
| `lunUuid` | string | LUN UUID supplied directly by an RDM disk backing, when available |
| `deviceName` | string | Device name supplied directly by an RDM disk backing, when available |
| `compatibilityMode` | string | Source-normalized RDM compatibility mode: `physical`, `virtual`, or `unknown` |
| `backingUuid` | string | UUID explicitly identifying the RDM backing, when available |
| `hostLun` | object | Optional host LUN matched to this backing (see RDM Host LUN Object) |

Each identifier comes from its own source field; none is a fallback for another. `lunUuid` is populated from Forklift `lunUuid` or RVTools `vDisk.Raw LUN ID`, `deviceName` from Forklift `deviceName`, and `backingUuid` from Forklift `backingUuid`. RVTools has no established device-name or RDM backing-UUID columns, so those stay omitted for RVTools sources; the generic `Disk UUID` is never substituted for an RDM identifier. `compatibilityMode` is normalized across sources: an explicit Forklift or RVTools mode wins, a legacy `physicalMode = true` proves `physical`, and anything else — including a historical `physicalMode` that was omitted because it was false — stays `unknown`. The object appears only on `rdm` disks with at least one reported backing value (an identifier, a physical or virtual mode, or a matched host LUN); a mode of `unknown` alone never creates it. Ordinary disks never expose `rdmBacking`, and sources without any backing values keep `rdm: true` with the object omitted.

#### RDM Host LUN Object

| Field | Type | Description |
|-------|------|-------------|
| `hostId` | string | Object ID of the uniquely resolved running host that owns the matched LUN |
| `key` | string | SCSI disk key of the matched host LUN, when available |
| `canonicalName` | string | Canonical name (e.g. NAA) of the matched host LUN, when available |
| `lunUuid` | string | LUN UUID of the matched host LUN, when available |

`hostLun` references an already collected host LUN and is populated only when the disk's RDM LUN UUID matches a LUN of the VM's uniquely resolved running host through a verified identifier relationship (Forklift v1 `lunUuid` to host SCSI `uuid`). Matches stay within one collection and one host: shared datastore membership, cluster membership, or an inventory-wide UUID lookup never establishes the association, and a duplicate host ID across vCenters suppresses the match. RVTools linkage stays absent until its identifier relationship is verified. A failed or ambiguous match only omits `hostLun`; the disk and its source backing values are unaffected.

#### Virtual Machine Datastore Object

| Field | Type | Description |
|-------|------|-------------|
| `id` | string | Datastore object ID |
| `name` | string | Datastore name |
| `type` | string | Datastore type (VMFS, NFS, vSAN, vVol) |
| `filesystemType` | string | Datastore filesystem type |
| `filesystemMajorVersion` | integer | Filesystem major version, when reported |
| `protocolType` | string | Backing storage transport protocol, when reported |
| `storageProtocol` | string | Datastore access category (Block, File, or Object) |
| `backingDeviceIds` | array of strings | Canonical identifiers for devices backing the datastore, such as an NAA identifier for a SCSI LUN; may be unavailable for some datastore types |
| `vendor` | string | Vendor reported by matching backing devices, when available |
| `model` | string | Model reported by matching backing devices, when available |
| `storageArrays` | array of objects | Source-reported VASA arrays for the matched datastore. Each entry can include `uuid`, `name`, `vendorId`, and `modelId` |
| `storageContainerId` | string | Source-reported storage container identifier for the matched datastore, when available |

#### NIC Object

| Field | Type | Description |
|-------|------|-------------|
| `mac` | string | MAC address of the virtual NIC |
| `network` | string | Network this NIC is connected to |
| `index` | integer | Index of the NIC within the VM |

#### Device Object

| Field | Type | Description |
|-------|------|-------------|
| `kind` | string | Type of virtual device (`cdrom`, `floppy`, `usb`, `serial`, `parallel`) |

#### Issue Object

| Field | Type | Description |
|-------|------|-------------|
| `label` | string | Short label describing the issue |
| `description` | string | Detailed description with context and recommendations |
| `category` | string | Severity: `Critical`, `Warning`, `Information`, `Advisory`, `Error`, or `Other` |

#### Inspection Results Object

| Field | Type | Description |
|-------|------|-------------|
| `concerns` | array | List of inspection concerns (see Inspection Concern) |

#### Inspection Concern

| Field | Type | Description |
|-------|------|-------------|
| `label` | string | Short label identifying the concern |
| `category` | string | Concern category |
| `message` | string | Detailed concern message |

### POST /api/v1/vms/{id}/inspection

Adds a VM to the inspection queue. The inspector must already be running.

```bash
curl -X POST http://localhost:8000/api/v1/vms/vm-001/inspection
```

#### Response

**202 Accepted** — returns the `InspectorStatus` object.

#### Errors

| Status | Condition |
|--------|-----------|
| 400 | Inspector not running, or inspection limit reached |

### DELETE /api/v1/vms/{id}/inspection

Removes a VM from the inspection queue (cancels its inspection).

```bash
curl -X DELETE http://localhost:8000/api/v1/vms/vm-001/inspection
```

#### Response

**200 OK** — returns the `VmInspectionStatus` for the canceled VM.

#### Errors

| Status | Condition |
|--------|-----------|
| 400 | Inspector not running or VM cannot be canceled |

---

## Inspector

The inspector performs deep inspection of VMs via VDDK. Before starting an inspection you must:
1. Upload a VDDK tarball (`PUT /inspector/vddk`)
2. Set vCenter credentials (`PUT /inspector/credentials`)

### GET /api/v1/inspector

Returns the current inspector status. Optionally includes VDDK metadata.

#### Query Parameters

| Parameter | Type | Default | Description |
|-----------|------|---------|-------------|
| `includeVddk` | boolean | `false` | Include uploaded VDDK metadata (`version`, `md5`). Omitted from response if VDDK was never uploaded. |

#### Examples

Basic status:

```bash
curl http://localhost:8000/api/v1/inspector
```

With VDDK:

```bash
curl "http://localhost:8000/api/v1/inspector?includeVddk=true"
```

#### Response

```json
{
  "state": "running",
  "vddk": {
    "version": "8.0.2",
    "md5": "d41d8cd98f00b204e9800998ecf8427e"
  }
}
```

#### InspectorStatus Object

| Field | Type | Description |
|-------|------|-------------|
| `state` | string | `ready` or `running` |
| `vddk` | object | VDDK properties (only when `includeVddk=true` and VDDK was uploaded) |

#### Inspector States

| State | Description |
|-------|-------------|
| `ready` | Inspector is idle, ready to start |
| `running` | Inspection is in progress |

### POST /api/v1/inspector

Starts inspection for a list of VMs. Requires VDDK to be uploaded beforehand. Credentials are provided in the request body.

```bash
curl -X POST http://localhost:8000/api/v1/inspector \
  -H "Content-Type: application/json" \
  -d '{
    "vmIds": ["vm-001", "vm-002", "vm-003"],
    "credentials": {
      "url": "https://vcenter.local/sdk",
      "username": "admin",
      "password": "secret"
    }
  }'
```

#### Request Body

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `vmIds` | array | yes | List of VM identifiers to inspect |
| `credentials` | object | yes | vCenter credentials (`url`, `username`, `password`) |

#### Response

**202 Accepted** — returns `InspectorStatus` with state `running`.

```json
{
  "state": "running"
}
```

#### Errors

| Status | Condition |
|--------|-----------|
| 400 | Empty `vmIds`, VDDK not uploaded, invalid credentials, or inspection limit reached |
| 409 | Inspector already running |

### DELETE /api/v1/inspector

Stops the inspector entirely, canceling all queued and in-progress inspections.

```bash
curl -X DELETE http://localhost:8000/api/v1/inspector
```

#### Response

**202 Accepted** — returns the current `InspectorStatus`.

#### Errors

| Status | Condition |
|--------|-----------|
| 400 | Already in canceling state |
| 404 | Inspector not running |

---

## Inspector Credentials

### PUT /api/v1/inspector/credentials

Sets or replaces the vCenter credentials used by the inspector. The agent validates the credentials by attempting a connection to vCenter.

```bash
curl -X PUT http://localhost:8000/api/v1/inspector/credentials \
  -H "Content-Type: application/json" \
  -d '{"url": "https://vcenter.local", "username": "admin", "password": "secret"}'
```

#### Request Body

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `url` | string | yes | vCenter URL (must be a valid URL) |
| `username` | string | yes | vCenter username |
| `password` | string | yes | vCenter password |

#### Response

**200 OK** — empty body on success.

#### Errors

| Status | Condition |
|--------|-----------|
| 400 | Invalid credentials (validation failed) or cannot connect to vCenter |

---

## Inspector VDDK

### GET /api/v1/inspector/vddk

Returns the properties of the uploaded VDDK tarball.

```bash
curl http://localhost:8000/api/v1/inspector/vddk
```

#### Response

```json
{
  "version": "8.0.2",
  "md5": "d41d8cd98f00b204e9800998ecf8427e"
}
```

#### VddkProperties Object

| Field | Type | Description |
|-------|------|-------------|
| `version` | string | The matching vSphere Client version |
| `md5` | string | MD5 checksum of the uploaded tarball |
| `bytes` | integer | Size of the uploaded tarball in bytes (included on upload response) |

#### Errors

| Status | Condition |
|--------|-----------|
| 404 | VDDK has not been uploaded |

### PUT /api/v1/inspector/vddk

Uploads a VDDK tarball. Cannot be called while the inspector is running. Maximum file size is 64 MB.

```bash
curl -X PUT http://localhost:8000/api/v1/inspector/vddk \
  -F "file=@VMware-vix-disklib-8.0.2.tar.gz"
```

#### Request Body

`multipart/form-data` with a single `file` field containing the VDDK tarball.

#### Response

**200 OK** — returns `VddkProperties` including the `bytes` field.

```json
{
  "version": "8.0.2",
  "md5": "d41d8cd98f00b204e9800998ecf8427e",
  "bytes": 52428800
}
```

#### Errors

| Status | Condition |
|--------|-----------|
| 400 | Bad request or inspector is currently running |
| 409 | Upload already in progress |
| 413 | File exceeds 64 MB limit |

---

## VmInspectionStatus Object

Returned on per-VM inspection endpoints and embedded in VM list responses.

| Field | Type | Description |
|-------|------|-------------|
| `state` | string | `pending`, `running`, `completed`, `canceled`, or `error` |
| `error` | string | Error message (present only when state is `error`) |
| `results` | object | Inspection results (present only when state is `completed`) |

---

## Groups

Groups are named filter expressions (with optional tags) that dynamically match VMs. When a group is created or updated, its filter is evaluated against the VM inventory and matching VM IDs are stored in a pre-computed `group_matches` table. This avoids re-evaluating filters on every read. Tags assigned to groups are surfaced on matching VMs in the `GET /vms` response.

### GET /api/v1/groups

Returns a paginated list of groups with optional name filtering.

#### Query Parameters

| Parameter | Type | Description |
|-----------|------|-------------|
| `byName` | string | Filter groups by name (case-insensitive substring match) |
| `page` | integer | Page number (default: 1) |
| `pageSize` | integer | Items per page (default: 20, max: 100) |

#### Examples

List all groups:

```bash
curl http://localhost:8000/api/v1/groups
```

Filter by name:

```bash
curl "http://localhost:8000/api/v1/groups?byName=production"
```

Paginate:

```bash
curl "http://localhost:8000/api/v1/groups?page=2&pageSize=10"
```

#### Response

```json
{
  "groups": [
    {
      "id": "1",
      "name": "Production VMs",
      "description": "All production workloads",
      "filter": "cluster = 'prod'",
      "tags": ["production"],
      "createdAt": "2025-01-01T00:00:00Z",
      "updatedAt": "2025-01-01T00:00:00Z"
    }
  ],
  "total": 5,
  "page": 1,
  "pageCount": 1
}
```

#### Response Fields

| Field | Type | Description |
|-------|------|-------------|
| `groups` | array | List of group objects |
| `total` | integer | Total number of groups matching the filter |
| `page` | integer | Current page number |
| `pageCount` | integer | Total number of pages |

#### Group Object

| Field | Type | Description |
|-------|------|-------------|
| `id` | string | Group identifier |
| `name` | string | Group name (unique, 1-100 characters) |
| `description` | string | Optional description (max 500 characters) |
| `filter` | string | Filter DSL expression evaluated against VMs |
| `tags` | array | Optional list of tags (each matching `[a-zA-Z0-9_.]+`) |
| `createdAt` | string | ISO 8601 creation timestamp |
| `updatedAt` | string | ISO 8601 last update timestamp |

### POST /api/v1/groups

Creates a new group.

#### Request Body

```json
{
  "name": "Production VMs",
  "filter": "cluster = 'prod' and memory >= 8GB",
  "description": "All production workloads",
  "tags": ["production", "critical"]
}
```

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | yes | Group name, 1-100 characters (trimmed of whitespace) |
| `filter` | string | yes | Valid filter DSL expression (see [Filter by Expression](filter-by-expression.md)) |
| `description` | string | no | Optional description, max 500 characters |
| `tags` | array | no | List of tags, each matching `[a-zA-Z0-9_.]+` |

#### Examples

```bash
curl -X POST http://localhost:8000/api/v1/groups \
  -H "Content-Type: application/json" \
  -d '{"name": "Large VMs", "filter": "memory >= 32GB and total_disk_capacity >= 500GB"}'
```

#### Response

**201 Created** — returns the created group object.

#### Errors

| Status | Condition |
|--------|-----------|
| 400 | Missing or empty name/filter, name > 100 chars, description > 500 chars, invalid filter expression, invalid tag format, duplicate name |

### GET /api/v1/groups/{id}

Returns a group and its matching VMs with pagination and sorting. VMs are looked up from pre-computed matches (no filter re-evaluation at read time).

#### Query Parameters

| Parameter | Type | Description |
|-----------|------|-------------|
| `sort` | array | Sort fields with direction (e.g., `name:asc`, `memory:desc`) |
| `page` | integer | Page number (default: 1) |
| `pageSize` | integer | Items per page (default: 20, max: 100) |

**Valid sort fields:** `name`, `vCenterState`, `cluster`, `diskSize`, `memory`, `issues`

#### Examples

```bash
curl http://localhost:8000/api/v1/groups/1
```

With sorting and pagination:

```bash
curl "http://localhost:8000/api/v1/groups/1?sort=memory:desc&page=1&pageSize=10"
```

#### Response

```json
{
  "group": {
    "id": "1",
    "name": "Production VMs",
    "description": "All production workloads",
    "filter": "cluster = 'prod'",
    "tags": ["production"],
    "createdAt": "2025-01-01T00:00:00Z",
    "updatedAt": "2025-01-01T00:00:00Z"
  },
  "vms": [
    {
      "id": "vm-001",
      "name": "web-server-1",
      "vCenterState": "poweredOn",
      "cluster": "production",
      "datacenter": "DC1",
      "diskSize": 104857600,
      "memory": 4096,
      "issueCount": 0,
      "migratable": true,
      "template": false,
      "tags": ["production"]
    }
  ],
  "total": 42,
  "page": 1,
  "pageCount": 3
}
```

#### Response Fields

| Field | Type | Description |
|-------|------|-------------|
| `group` | object | The group object (see [Group Object](#group-object) above) |
| `vms` | array | VMs matching the group's filter (same schema as GET /vms) |
| `total` | integer | Total VMs matching the filter |
| `page` | integer | Current page number |
| `pageCount` | integer | Total number of pages |

#### Errors

| Status | Condition |
|--------|-----------|
| 404 | Group not found |

### PATCH /api/v1/groups/{id}

Partially updates an existing group. Only provided fields are updated.

#### Request Body

```json
{
  "name": "Updated Name",
  "filter": "memory >= 16GB",
  "description": "updated description",
  "tags": ["staging"]
}
```

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | no | New name, 1-100 characters (trimmed of whitespace) |
| `filter` | string | no | New filter DSL expression |
| `description` | string | no | New description, max 500 characters |
| `tags` | array | no | New tags, each matching `[a-zA-Z0-9_.]+` |

#### Examples

Update only the filter:

```bash
curl -X PATCH http://localhost:8000/api/v1/groups/1 \
  -H "Content-Type: application/json" \
  -d '{"filter": "memory >= 32GB"}'
```

#### Response

**200 OK** — returns the updated group object.

#### Errors

| Status | Condition |
|--------|-----------|
| 400 | Name > 100 chars, description > 500 chars, invalid filter expression, invalid tag format, duplicate name |
| 404 | Group not found |

### DELETE /api/v1/groups/{id}

Deletes a group and its pre-computed matches. Idempotent — returns 204 even if the group does not exist.

#### Examples

```bash
curl -X DELETE http://localhost:8000/api/v1/groups/1
```

#### Response

**204 No Content**


### Guest disk usage (OMA-2506)

Agent v2 and Analyzer v1 VM detail optionally include `guestDisks`, one record per collected guest filesystem. Each record reports `diskPath` and, when available, `filesystemType`, `capacity`, `freeSpace`, and `usedSpace`. API numeric values are bytes. Unknown fields are omitted; reported zero remains zero. Used space is capacity minus free space, clamped to zero, and is absent unless both operands were collected.

Forklift supplies VMware Tools guest filesystem records, independently of virtual disks. Missing guest records (including unavailable VMware Tools data) produce no guest disks and do not change virtual disk counts or capacities. RVTools supports the verified `vPartition` `Disk`, `Capacity MiB`, and `Free MiB` columns; missing sheets or optional fields remain unavailable. Filesystem type is absent when the source does not report it. Guest records are never inferred from virtual disks.

The `guest_disks` export scope produces `guest_disks.csv` or the **Guest Disks** Excel tab. Its capacity/free/used columns use MiB, with unknown numbers blank. Collection migration 010 creates an empty `vpartition` table if the collection lacks one. Rolling back migration 010 removes its entry from the collection migration history and preserves the `vpartition` table and its rows.

Live vSphere validation with VMware Tools running/stopped and representative RVTools workbook provenance remain outstanding; synthetic fixtures establish parsing and propagation behavior only. This feature must not be marked runtime-validated until that evidence is recorded.
