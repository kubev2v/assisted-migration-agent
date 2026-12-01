# E2E Tests

## Running

CI waits for the Konflux-built `oma-appliance` image for the tested commit
(`on-pr-<head SHA>` for pull requests, `<commit SHA>` for pushes) and both
matching planner images in one step with a shared 60-minute timeout.
It selects planner images tagged with the pull request's target branch, or
the current branch for pushes and manual runs (`main` or `stable`), for
example `migration-planner-api:main` and `migration-planner-rhcos-iso:main`, from
`quay.io/redhat-user-workloads/assisted-migration-tenant`. It extracts
`/rhcos.iso` from the ISO image as `iso/rhcos-live-iso.x86_64.iso`, and passes
the images and ISO directory to the Podman test runner. The workflow builds
the test binary locally. Manual runs also wait for the selected commit's
Konflux image and must select `main` or `stable`. If any image remains
unavailable, the wait step times out rather than falling back to another tag.
Local commands below still accept locally built images.

```bash
# Build and run (container mode, default)
make e2e

# Or explicitly
make e2e.container

# VM mode (externally managed infra)
make e2e.vm

# Clean up leftover containers
make e2e.container.clean
```

Key flags passed to the binary:

| Flag | Default | Description |
|------|---------|-------------|
| `-infra-mode` | `container` | `container` (Podman) or `vm` (external) |
| `-agent-image` | `$(IMAGE_NAME):$(IMAGE_TAG)` | Agent container image |
| `-backend-image` | `quay.io/kubev2v/migration-planner-api:latest` | Backend container image |
| `-iso-path` | `.` | Directory containing `rhcos-live-iso.x86_64.iso` |
| `-agent-api-url` | `https://localhost:8000` | Agent local API URL |
| `-agent-proxy-url` | `http://localhost:8080` | Agent proxy URL |

To run only the image upload test after building the agent image and E2E binary:

```sh
./bin/e2e -infra-mode=container \
  -agent-image=assisted-migration-agent:latest \
  -backend-image=quay.io/kubev2v/migration-planner-api:latest \
  --ginkgo.focus='Image upgrade v2 e2e tests' --ginkgo.v
```

This test starts only the agent, uploads a small valid OCI archive to
`POST /api/v2/image-upgrades`, and checks for `202 Accepted` and exactly one
published `updates/*.tar` with the uploaded contents. It also verifies that no
staged files remain. It runs in container mode; VM mode skips it because the
host updater can consume the archive before the filesystem assertion.

## Test infrastructure

All infrastructure is managed via the `InfraManager` interface (`pkg/e2e/infra/infra.go`).
In container mode, Podman orchestrates all components.

| Component | Container name | Port | Purpose |
|-----------|---------------|------|---------|
| PostgreSQL | `test-planner-db` | 5432 | Agent-local database for collected VMs |
| vcsim | `test-vcsim` | 8989 | VMware vCenter simulator, XML model generated at startup |
| Agent | `test-planner-agent` | 8000 (HTTPS) | The agent under test |
| Backend | `test-planner` | 7443 (agent), 3443 (user) | Migration Planner API (connected mode tests) |
| OIDC server | (in-process) | 9090 | Token issuer for backend auth |
| Agent proxy | (in-process) | 8080 | Observable reverse proxy to intercept agent-to-backend traffic |
| OIDC proxy | (in-process) | 8082 | Proxy between backend and OIDC server |

vcsim credentials: username `core`, password `123456`, URL `https://localhost:8989/sdk`.

## vcsim model

`InfraManager.StartVcsim()` generates the vcsim XML model at startup via `pkg/e2e/vcsimenv`
(`vcsimenv.Env`, seeded with `vcsimenv.DefaultInventory()`), writes it to a temp directory, and
loads it into vcsim via the `-load` flag — there is no checked-in static model directory.
`AddVcsimVMs`/`RemoveVcsimVM` regenerate the model and restart vcsim to add or remove VMs from
the inventory at runtime, e.g. to produce a diff between two collector runs.

### Infrastructure resources

| MoRef | Type | Name | Notes |
|-------|------|------|-------|
| `datacenter-1` | Datacenter | DC0 | Single datacenter |
| `group-2` | Folder | vm | Root VM folder under DC0, contains 3 subfolders |
| `group-60` | Folder | databases | VM subfolder under group-2, 17 VMs (index 0-16) |
| `group-61` | Folder | workload | VM subfolder under group-2, 17 VMs (index 17-33) |
| `group-62` | Folder | sap | VM subfolder under group-2, 16 VMs (index 34-49) |
| `group-3` | Folder | host | Host folder under DC0 |
| `group-4` | Folder | datastore | Datastore folder under DC0 |
| `group-5` | Folder | network | Network folder under DC0 |
| `domain-s24` | ComputeResource | DC0_H0 | Standalone compute resource |
| `host-21` | HostSystem | DC0_H0 | Standalone ESXi host, holds even-indexed VMs |
| `resgroup-23` | ResourcePool | Resources | Resource pool for host-21 |
| `domain-c28` | ClusterComputeResource | DC0_C0 | Cluster |
| `host-37` | HostSystem | DC0_C0_H0 | Cluster ESXi host, holds odd-indexed VMs |
| `resgroup-27` | ResourcePool | Resources | Resource pool for host-37 |
| `datastore-39` | Datastore | LocalDS_0 | ~10 TB local datastore, shared by all VMs |
| `network-6` | Network | VM Network | Standard virtual network |
| `dvs-8` | DistributedVirtualSwitch | DVS0 | Distributed virtual switch |
| `dvportgroup-10` | DistributedVirtualPortgroup | DVS0-DVUplinks-8 | DVS uplink portgroup |
| `dvportgroup-12` | DistributedVirtualPortgroup | DC0_DVPG0 | DVS portgroup |

### Virtual machines (50)

Generated by `vcsimenv.DefaultInventory()` (`pkg/e2e/vcsimenv/default_inventory.go`). All VMs are `poweredOn`
and reside in the DC0 datacenter on the LocalDS_0 datastore.

Specs cycle deterministically based on VM index:
- Memory: `[4096, 8192, 16384, 32768, 65536, 131072]` MB (index % 6)
- CPUs: `[1, 2, 4, 8, 16]` (index % 5)
- Disk count: `(index % 3) + 1`
- Host: even index = `host-21` (DC0_H0), odd index = `host-37` (DC0_C0_H0)
- Folder: index 0-16 = `databases`, 17-33 = `workload`, 34-49 = `sap`

| # | Name | MoRef | Memory (MB) | CPUs | Disks | Disk sizes (GB) | Total disk (GB) | Host | Folder |
|---|------|-------|-------------|------|-------|-----------------|-----------------|------|--------|
| 1 | test-vm-01 | vm-100 | 4,096 | 1 | 1 | 100 | 100 | DC0_H0 | databases |
| 2 | test-vm-02 | vm-101 | 8,192 | 2 | 2 | 200 + 100 | 300 | DC0_C0_H0 | databases |
| 3 | test-vm-03 | vm-102 | 16,384 | 4 | 3 | 300 + 150 + 50 | 500 | DC0_H0 | databases |
| 4 | test-vm-04 | vm-103 | 32,768 | 8 | 1 | 400 | 400 | DC0_C0_H0 | databases |
| 5 | test-vm-05 | vm-104 | 65,536 | 16 | 2 | 500 + 250 | 750 | DC0_H0 | databases |
| 6 | test-vm-06 | vm-105 | 131,072 | 1 | 3 | 100 + 50 + 25 | 175 | DC0_C0_H0 | databases |
| 7 | test-vm-07 | vm-106 | 4,096 | 2 | 1 | 200 | 200 | DC0_H0 | databases |
| 8 | test-vm-08 | vm-107 | 8,192 | 4 | 2 | 300 + 150 | 450 | DC0_C0_H0 | databases |
| 9 | test-vm-09 | vm-108 | 16,384 | 8 | 3 | 400 + 200 + 25 | 625 | DC0_H0 | databases |
| 10 | test-vm-10 | vm-109 | 32,768 | 16 | 1 | 500 | 500 | DC0_C0_H0 | databases |
| 11 | test-vm-11 | vm-110 | 65,536 | 1 | 2 | 100 + 50 | 150 | DC0_H0 | databases |
| 12 | test-vm-12 | vm-111 | 131,072 | 2 | 3 | 200 + 100 + 75 | 375 | DC0_C0_H0 | databases |
| 13 | test-vm-13 | vm-112 | 4,096 | 4 | 1 | 300 | 300 | DC0_H0 | databases |
| 14 | test-vm-14 | vm-113 | 8,192 | 8 | 2 | 400 + 200 | 600 | DC0_C0_H0 | databases |
| 15 | test-vm-15 | vm-114 | 16,384 | 16 | 3 | 500 + 250 + 50 | 800 | DC0_H0 | databases |
| 16 | test-vm-16 | vm-115 | 32,768 | 1 | 1 | 100 | 100 | DC0_C0_H0 | databases |
| 17 | test-vm-17 | vm-116 | 65,536 | 2 | 2 | 200 + 100 | 300 | DC0_H0 | databases |
| 18 | test-vm-18 | vm-117 | 131,072 | 4 | 3 | 300 + 150 + 25 | 475 | DC0_C0_H0 | workload |
| 19 | test-vm-19 | vm-118 | 4,096 | 8 | 1 | 400 | 400 | DC0_H0 | workload |
| 20 | test-vm-20 | vm-119 | 8,192 | 16 | 2 | 500 + 250 | 750 | DC0_C0_H0 | workload |
| 21 | test-vm-21 | vm-120 | 16,384 | 1 | 3 | 100 + 50 + 25 | 175 | DC0_H0 | workload |
| 22 | test-vm-22 | vm-121 | 32,768 | 2 | 1 | 200 | 200 | DC0_C0_H0 | workload |
| 23 | test-vm-23 | vm-122 | 65,536 | 4 | 2 | 300 + 150 | 450 | DC0_H0 | workload |
| 24 | test-vm-24 | vm-123 | 131,072 | 8 | 3 | 400 + 200 + 75 | 675 | DC0_C0_H0 | workload |
| 25 | test-vm-25 | vm-124 | 4,096 | 16 | 1 | 500 | 500 | DC0_H0 | workload |
| 26 | test-vm-26 | vm-125 | 8,192 | 1 | 2 | 100 + 50 | 150 | DC0_C0_H0 | workload |
| 27 | test-vm-27 | vm-126 | 16,384 | 2 | 3 | 200 + 100 + 50 | 350 | DC0_H0 | workload |
| 28 | test-vm-28 | vm-127 | 32,768 | 4 | 1 | 300 | 300 | DC0_C0_H0 | workload |
| 29 | test-vm-29 | vm-128 | 65,536 | 8 | 2 | 400 + 200 | 600 | DC0_H0 | workload |
| 30 | test-vm-30 | vm-129 | 131,072 | 16 | 3 | 500 + 250 + 25 | 775 | DC0_C0_H0 | workload |
| 31 | test-vm-31 | vm-130 | 4,096 | 1 | 1 | 100 | 100 | DC0_H0 | workload |
| 32 | test-vm-32 | vm-131 | 8,192 | 2 | 2 | 200 + 100 | 300 | DC0_C0_H0 | workload |
| 33 | test-vm-33 | vm-132 | 16,384 | 4 | 3 | 300 + 150 + 25 | 475 | DC0_H0 | workload |
| 34 | test-vm-34 | vm-133 | 32,768 | 8 | 1 | 400 | 400 | DC0_C0_H0 | workload |
| 35 | test-vm-35 | vm-134 | 65,536 | 16 | 2 | 500 + 250 | 750 | DC0_H0 | sap |
| 36 | test-vm-36 | vm-135 | 131,072 | 1 | 3 | 100 + 50 + 75 | 225 | DC0_C0_H0 | sap |
| 37 | test-vm-37 | vm-136 | 4,096 | 2 | 1 | 200 | 200 | DC0_H0 | sap |
| 38 | test-vm-38 | vm-137 | 8,192 | 4 | 2 | 300 + 150 | 450 | DC0_C0_H0 | sap |
| 39 | test-vm-39 | vm-138 | 16,384 | 8 | 3 | 400 + 200 + 50 | 650 | DC0_H0 | sap |
| 40 | test-vm-40 | vm-139 | 32,768 | 16 | 1 | 500 | 500 | DC0_C0_H0 | sap |
| 41 | test-vm-41 | vm-140 | 65,536 | 1 | 2 | 100 + 50 | 150 | DC0_H0 | sap |
| 42 | test-vm-42 | vm-141 | 131,072 | 2 | 3 | 200 + 100 + 25 | 325 | DC0_C0_H0 | sap |
| 43 | test-vm-43 | vm-142 | 4,096 | 4 | 1 | 300 | 300 | DC0_H0 | sap |
| 44 | test-vm-44 | vm-143 | 8,192 | 8 | 2 | 400 + 200 | 600 | DC0_C0_H0 | sap |
| 45 | test-vm-45 | vm-144 | 16,384 | 16 | 3 | 500 + 250 + 25 | 775 | DC0_H0 | sap |
| 46 | test-vm-46 | vm-145 | 32,768 | 1 | 1 | 100 | 100 | DC0_C0_H0 | sap |
| 47 | test-vm-47 | vm-146 | 65,536 | 2 | 2 | 200 + 100 | 300 | DC0_H0 | sap |
| 48 | test-vm-48 | vm-147 | 131,072 | 4 | 3 | 300 + 150 + 75 | 525 | DC0_C0_H0 | sap |
| 49 | test-vm-49 | vm-148 | 4,096 | 8 | 1 | 400 | 400 | DC0_H0 | sap |
| 50 | test-vm-50 | vm-149 | 8,192 | 16 | 2 | 500 + 250 | 750 | DC0_C0_H0 | sap |

### Distribution summary

**By memory tier:**

| Memory | Count | VM indices (0-based) |
|--------|-------|----------------------|
| 4 GB (4,096 MB) | 9 | 0, 6, 12, 18, 24, 30, 36, 42, 48 |
| 8 GB (8,192 MB) | 9 | 1, 7, 13, 19, 25, 31, 37, 43, 49 |
| 16 GB (16,384 MB) | 8 | 2, 8, 14, 20, 26, 32, 38, 44 |
| 32 GB (32,768 MB) | 8 | 3, 9, 15, 21, 27, 33, 39, 45 |
| 64 GB (65,536 MB) | 8 | 4, 10, 16, 22, 28, 34, 40, 46 |
| 128 GB (131,072 MB) | 8 | 5, 11, 17, 23, 29, 35, 41, 47 |

**By host / cluster:**

| Host | Cluster | Count |
|------|---------|-------|
| DC0_H0 (host-21) | DC0_H0 | 25 (even indices) |
| DC0_C0_H0 (host-37) | DC0_C0 | 25 (odd indices) |

**By folder:**

| Folder | Count | VM indices (0-based) |
|--------|-------|----------------------|
| databases (group-60) | 17 | 0-16 |
| workload (group-61) | 17 | 17-33 |
| sap (group-62) | 16 | 34-49 |

**By disk count:**

| Disks | Count |
|-------|-------|
| 1 disk | 17 (indices where i%3 == 0) |
| 2 disks | 17 (indices where i%3 == 1) |
| 3 disks | 16 (indices where i%3 == 2) |

**API filter semantics:**

All VM filtering uses the `byExpression` query parameter with a DSL expression.
Size fields (memory, disk) require units (e.g., `8GB`, `500GB`). Without units, values are treated as MB.
Count fields (`cpus`, `issues_count`) don't require units.
Default page size is 20, max page size is 100.

## Test catalog

### `tests.go` -- Agent e2e tests

Top-level `Describe("Agent e2e tests", Ordered)`. Postgres starts in `BeforeAll` and stops in `AfterAll`.

#### Disconnected env

| Context | Test | Description |
|---------|------|-------------|
| mode at startup | should not make requests to console when starting in disconnected mode | Starts agent in disconnected mode, waits 5s, asserts zero requests via proxy |
| mode at startup | should make requests to console when starting in connected mode | Starts agent in connected mode, waits 5s, asserts requests were observed |
| mode switching | should stop making requests after switching from connected to disconnected mode | Starts connected, observes requests, switches to disconnected, asserts no new requests |
| mode switching | should start making requests after switching from disconnected to connected mode | Starts disconnected, asserts no requests, switches to connected, asserts requests appear |
| mode switching | should persist mode after agent restart | Starts connected, switches to disconnected, restarts agent, asserts mode is still disconnected |
| collector | should collect inventory successfully with valid credentials | Starts collector with valid vcsim creds, waits for `collected` status, asserts inventory is non-nil |
| collector | should report error with bad credentials | Starts collector with invalid creds, asserts status reaches `error` |
| collector | should report error with bad vCenter URL | Starts collector with unreachable URL, asserts status reaches `error` |
| collector | should recover from bad credentials to successful collection | Fails with bad creds, retries with valid creds, asserts `collected` status |
| collector | should persist collected state and inventory after agent restart | Collects, restarts agent, asserts status is still `collected` and inventory is available |

#### Connected env

| Context | Test | Description |
|---------|------|-------------|
| mode at startup | should register agent with backend when starting in connected mode | Starts connected agent, asserts source has agent attached with `waiting-for-credentials` status |
| mode switch | should register agent with backend after switching from disconnected to connected | Starts disconnected, switches to connected, asserts agent appears on source |
| mode switch | should communicate with backend without errors when no inventory is collected | Starts disconnected, switches to connected without collecting, asserts no error in agent status |
| collector | should push inventory to backend after successful collection | Collects in connected mode, asserts source has inventory with vcenter_id |
| collector | should manually upload inventory from disconnected agent to backend | Collects in disconnected mode, uploads via API, asserts source has matching vcenter_id |
| collector | should report error with statusInfo on backend for bad credentials | Sends bad creds in connected mode, asserts backend source shows `error` status with `invalid credentials` message |
| collector | should preserve inventory on backend after agent restart | Collects, restarts agent, asserts inventory persists on backend |

### `test_vms_endpoint.go` -- VM endpoint e2e tests

Top-level `Describe("VM endpoint e2e tests", Ordered)`. Manages its own postgres, vcsim, agent, and collector
lifecycle via `BeforeAll`/`AfterAll`. All 50 VMs are collected once before any test runs.

#### Basic tests

| Test | Description |
|------|-------------|
| should list all 50 VMs | Lists all VMs with pageSize=100, asserts total=50 and len(vms)=50 |
| should get VM details by ID | Fetches first VM by ID, asserts non-empty name, memory > 0, cpuCount > 0 |
| should return error for non-existent VM | GETs a non-existent VM ID, asserts "not found" error |

#### Memory filters (byExpression)

| Test | Expression | Expected |
|------|------------|----------|
| should filter by memory minimum | `memory >= 32GB` | 24 VMs (32+64+128 GB tiers: 8+8+8) |
| should filter by memory maximum | `memory <= 16GB` | 26 VMs (4+8+16 GB tiers: 9+9+8) |
| should filter by exact memory tier | `memory = 8GB` | 9 VMs (exactly 8 GB) |
| should filter by memory range spanning multiple tiers | `memory >= 16GB and memory <= 64GB` | 24 VMs (16+32+64 GB: 8+8+8) |

#### Disk filters (byExpression)

| Test | Expression | Expected |
|------|------------|----------|
| should filter by total disk minimum | `total_disk_capacity >= 500GB` | >= 10 VMs with total disk >= 500 GB |
| should filter by total disk maximum | `total_disk_capacity < 200GB` | >= 5 VMs with total disk < 200 GB |
| should filter by total disk range | `total_disk_capacity >= 200GB and total_disk_capacity < 500GB` | >= 5 VMs in range |

#### Individual disk capacity filters (byExpression)

| Test | Expression | Expected |
|------|------------|----------|
| should filter by individual disk minimum | `disk.capacity >= 100GB` | VMs with at least one disk >= 100GB |
| should filter by individual disk maximum | `disk.capacity < 150GB` | VMs with at least one disk < 150GB |
| should filter by individual disk range | `disk.capacity >= 100GB and disk.capacity <= 200GB` | VMs with disk in range |
| should combine individual disk with memory | `disk.capacity >= 100GB and memory >= 16GB` | VMs matching both |

#### Issues count filters (byExpression)

| Test | Expression | Expected |
|------|------------|----------|
| should filter by minimum issues count | `issues_count >= 1` | VMs with at least 1 issue |
| should filter by issues count greater than threshold | `issues_count > 2` | VMs with more than 2 issues |
| should filter by exact issues count | `issues_count = 0` | VMs with no issues |
| should combine issues count with memory filter | `issues_count >= 1 and memory >= 8GB` | VMs matching both |

#### Cluster and status filters (byExpression)

| Test | Expression | Expected |
|------|------------|----------|
| should filter by cluster | `cluster = '<cluster name>'` | 25 VMs (even/odd host split across 2 clusters) |
| should filter by status poweredOn | `powerstate = 'poweredOn'` | 50 VMs (all poweredOn) |
| should return empty for non-matching status | `powerstate = 'poweredOff'` | 0 VMs |

#### Combined filters (byExpression)

| Test | Expression | Expected |
|------|------------|----------|
| should combine memory min and total disk min | `memory >= 32GB and total_disk_capacity >= 300GB` | >= 5 VMs satisfying both |
| should combine memory range and total disk range | `memory >= 8GB and memory <= 32GB and total_disk_capacity >= 200GB and total_disk_capacity <= 600GB` | >= 1 VM in intersection |
| should combine memory filter with disk sort | `memory >= 8GB` + sort=diskSize:desc | 41 VMs, disk descending order |
| should combine filter, sort, and pagination | `memory >= 8GB and total_disk_capacity >= 200GB` + sort, page, pageSize | 5 VMs, correct totals, memory desc |
| should apply all filter dimensions together | `memory >= 16GB and total_disk_capacity >= 100GB and powerstate = 'poweredOn' and cluster = '<name>'` | >= 10 VMs matching all |

#### Sorting

| Test | Sort | Assertion |
|------|------|-----------|
| should sort by name ascending | name:asc | Alphabetical order |
| should sort by name descending | name:desc | Reverse alphabetical |
| should sort by memory descending | memory:desc | Decreasing memory, all 50 VMs |
| should sort by diskSize ascending | diskSize:asc | Increasing disk, all 50 VMs |
| should apply multi-sort memory desc then name asc | memory:desc, name:asc | Primary: memory desc, secondary: name asc within same tier |

#### Pagination

| Test | Params | Assertion |
|------|--------|-----------|
| should paginate with correct metadata | page=1, pageSize=3 | 3 VMs, total=50, pageCount=17 |
| should return different VMs on different pages | page 1 vs page 2, pageSize=3 | No overlapping VM IDs |
| should return correct remainder on last page | page=17, pageSize=3 | 2 VMs (50 - 16*3) |
| should use default page size when not specified | no params | 20 VMs, total=50, pageCount=3 |
| should paginate filtered results correctly | `memory = 128GB`, page=1, pageSize=3 | total=8, pageCount=3, 3 VMs returned |

#### Edge cases

| Test | Scenario | Assertion |
|------|----------|-----------|
| should return empty result for unreachable filter | `memory >= 200GB` (above max 128GB) | total=0, empty list |
