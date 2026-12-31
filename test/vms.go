package test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	sq "github.com/Masterminds/squirrel"
	"github.com/kubev2v/migration-planner/pkg/store"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

const VMWithDatastoreArrayIdentitySQL = `
	INSERT INTO vinfo ("VM ID", "VM", "Template") VALUES ('vm-1', 'storage-vm', false);
	INSERT INTO vdatastore ("Object ID", "Name", "Type", "Storage Arrays", "Storage Container ID") VALUES
		('ds-vvol', 'vvol', 'VVOL', '[{"uuid":"array-1","vendorId":"vendor","modelId":"model"},{"name":"partial"}]', 'container-1'),
		('ds-vmfs', 'vmfs', 'VMFS', '[]', NULL);
	INSERT INTO vdisk ("VM ID", "Disk Key", "Path") VALUES
		('vm-1', '2000', '[vvol] vm/first.vmdk'),
		('vm-1', '2001', '[vmfs] vm/second.vmdk');
`

func ExpectVMDetailDatastoreArrayIdentity(body []byte) {
	ginkgo.GinkgoHelper()

	var detail struct {
		Disks []struct {
			Datastore map[string]json.RawMessage
		}
	}
	gomega.Expect(json.Unmarshal(body, &detail)).To(gomega.Succeed())
	gomega.Expect(detail.Disks).To(gomega.HaveLen(2))

	datastores := make(map[string]map[string]json.RawMessage, len(detail.Disks))
	for _, disk := range detail.Disks {
		datastores[string(disk.Datastore["id"])] = disk.Datastore
	}
	vvol := datastores[`"ds-vvol"`]
	gomega.Expect(vvol["storageArrays"]).To(gomega.MatchJSON(`[{"uuid":"array-1","vendorId":"vendor","modelId":"model"},{"name":"partial"}]`))
	gomega.Expect(vvol["storageContainerId"]).To(gomega.MatchJSON(`"container-1"`))

	vmfs := datastores[`"ds-vmfs"`]
	gomega.Expect(vmfs).NotTo(gomega.BeNil())
	gomega.Expect(vmfs).NotTo(gomega.HaveKey("storageArrays"))
	gomega.Expect(vmfs).NotTo(gomega.HaveKey("storageContainerId"))
}

type VM struct {
	ID              string
	Name            string
	PowerState      string
	ConnectionState string
	Cluster         string
	Datacenter      string
	Host            string
	Folder          string
	Firmware        string
	UUID            string
	Memory          int32
	CPUs            int32
	GuestName       string
	DNSName         string
	IPAddress       string
	StorageUsed     int32
	IsTemplate      bool
	FTEnabled       bool
}

type Disk struct {
	VMID        string
	CapacityMiB int64
	Path        string
	DiskMode    string
	Shared      bool
	RDM         bool
	Controller  string
}

type NIC struct {
	VMID    string
	Network string
	MAC     string
}

type Concern struct {
	VMID       string
	ConcernID  string
	Label      string
	Category   string
	Assessment string
}

var VMs = []VM{
	{"vm-001", "web-server-1", "poweredOn", "connected", "production", "DC1", "esxi-01.local", "/vms/web", "bios", "uuid-001", 4096, 2, "Red Hat Enterprise Linux 8", "web1.local", "192.168.1.101", 50, false, false},
	{"vm-002", "web-server-2", "poweredOn", "connected", "production", "DC1", "esxi-01.local", "/vms/web", "bios", "uuid-002", 4096, 2, "Red Hat Enterprise Linux 8", "web2.local", "192.168.1.102", 55, false, false},
	{"vm-003", "db-server-1", "poweredOn", "connected", "production", "DC1", "esxi-02.local", "/vms/db", "efi", "uuid-003", 16384, 8, "Red Hat Enterprise Linux 9", "db1.local", "192.168.1.201", 800, false, false},
	{"vm-004", "db-server-2", "poweredOff", "connected", "production", "DC1", "esxi-02.local", "/vms/db", "efi", "uuid-004", 16384, 8, "Red Hat Enterprise Linux 9", "db2.local", "192.168.1.202", 750, false, true},
	{"vm-005", "app-server-1", "poweredOn", "connected", "staging", "DC1", "esxi-03.local", "/vms/app", "bios", "uuid-005", 8192, 4, "CentOS 8", "app1.local", "192.168.2.101", 120, false, false},
	{"vm-006", "app-server-2", "poweredOn", "connected", "staging", "DC1", "esxi-03.local", "/vms/app", "bios", "uuid-006", 8192, 4, "CentOS 8", "app2.local", "192.168.2.102", 115, false, false},
	{"vm-007", "cache-server-1", "suspended", "connected", "staging", "DC1", "esxi-03.local", "/vms/cache", "bios", "uuid-007", 2048, 2, "Ubuntu 22.04", "cache1.local", "192.168.2.201", 30, false, false},
	{"vm-008", "dev-server-1", "poweredOn", "connected", "development", "DC2", "esxi-04.local", "/vms/dev", "bios", "uuid-008", 4096, 2, "Fedora 38", "dev1.local", "192.168.3.101", 80, false, false},
	{"vm-009", "dev-server-2", "poweredOff", "connected", "development", "DC2", "esxi-04.local", "/vms/dev", "bios", "uuid-009", 4096, 2, "Fedora 38", "dev2.local", "192.168.3.102", 75, false, false},
	{"vm-010", "test-server-1", "poweredOn", "connected", "development", "DC2", "esxi-04.local", "/vms/test", "bios", "uuid-010", 2048, 1, "Alpine Linux", "test1.local", "192.168.3.201", 20, true, false},
}

var Disks = []Disk{
	{"vm-001", 100, "[datastore1] vm-001/disk1.vmdk", "persistent", false, false, "SCSI"},
	{"vm-002", 100, "[datastore1] vm-002/disk1.vmdk", "persistent", false, false, "SCSI"},
	{"vm-003", 500, "[datastore1] vm-003/disk1.vmdk", "persistent", false, false, "SCSI"},
	{"vm-003", 500, "[datastore1] vm-003/disk2.vmdk", "persistent", false, false, "SCSI"},
	{"vm-004", 1000, "[datastore1] vm-004/disk1.vmdk", "persistent", true, false, "SCSI"},
	{"vm-005", 200, "[datastore1] vm-005/disk1.vmdk", "persistent", false, false, "SCSI"},
	{"vm-006", 200, "[datastore1] vm-006/disk1.vmdk", "persistent", false, false, "SCSI"},
	{"vm-007", 50, "[datastore1] vm-007/disk1.vmdk", "independent_persistent", false, true, "SCSI"},
	{"vm-008", 150, "[datastore1] vm-008/disk1.vmdk", "persistent", false, false, "NVME"},
	{"vm-009", 150, "[datastore1] vm-009/disk1.vmdk", "persistent", false, false, "NVME"},
	{"vm-010", 80, "[datastore1] vm-010/disk1.vmdk", "persistent", false, false, "SCSI"},
}

var NICs = []NIC{
	{"vm-001", "VM Network", "00:50:56:01:01:01"},
	{"vm-002", "VM Network", "00:50:56:01:02:01"},
	{"vm-003", "Production", "00:50:56:01:03:01"},
	{"vm-003", "Management", "00:50:56:01:03:02"},
	{"vm-007", "Staging", "00:50:56:01:07:01"},
}

type Memory struct {
	VMID      string
	HotAdd    bool
	Ballooned int32
}

type Datastore struct {
	Name           string
	Hosts          string
	Address        string
	ObjectID       string
	FreeMiB        int64
	MHA            bool
	CapacityMiB    int64
	Type           string
	BackingDevices string // JSON array of NAA device IDs, e.g. '["naa.600a..."]'
}

type Inspection struct {
	VMID   string
	Status string
	Error  string
}

var Memories = []Memory{
	{"vm-003", true, 512},
	{"vm-005", true, 0},
	{"vm-008", false, 256},
}

var Datastores = []Datastore{
	{"datastore1", "esxi-01.local", "10.0.0.1", "datastore-001", 524288, false, 1048576, "VMFS", `["naa.600a098038313954492458313031344c"]`},
}

var Inspections = []Inspection{
	{"vm-001", "completed", ""},
	{"vm-003", "completed", ""},
	{"vm-007", "failed", "timeout connecting to VM"},
}

var Concerns = []Concern{
	{"vm-003", "concern-001", "High memory usage", "Warning", "The VM is using 95% of allocated memory. Consider increasing memory allocation or optimizing workload."},
	{"vm-003", "concern-002", "Outdated VMware Tools", "Warning", "VMware Tools version is outdated. Update to the latest version for better performance and compatibility."},
	{"vm-004", "concern-003", "No backup configured", "Warning", "No backup policy is configured for this VM. Configure regular backups to prevent data loss."},
	{"vm-007", "concern-004", "Suspended state", "Warning", "VM is in suspended state. Resume or power off the VM before migration."},
	{"vm-007", "concern-005", "RDM disk detected", "Critical", "Raw Device Mapping (RDM) disk is attached. RDM disks require special handling during migration and may not be supported."},
	{"vm-007", "concern-006", "Storage warning", "Information", "VM storage usage is at 75%. Monitor storage capacity and consider expansion if needed."},
}

// Utilization holds rightsizing utilization fixture data.
type Utilization struct {
	VMID      string
	CpuMaxPct float64
	MemMaxPct float64
	DiskPct   float64
}

// Utilizations provides three VMs with known utilization values for sort testing.
// vm-001: low CPU/mem/disk; vm-003: high CPU/mem/disk; vm-005: mid values; others have no data.
var Utilizations = []Utilization{
	{"vm-001", 10.0, 20.0, 15.0},
	{"vm-003", 80.0, 70.0, 60.0},
	{"vm-005", 45.0, 50.0, 40.0},
}

// SeedInventory inserts source rows into an initialized collection database.
func SeedInventory(ctx context.Context, db store.QueryInterceptor, inserts ...sq.InsertBuilder) error {
	for _, insert := range inserts {
		query, args, err := insert.ToSql()
		if err != nil {
			return fmt.Errorf("building inventory fixture insert: %w", err)
		}

		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("inserting inventory fixture: %w", err)
		}
	}

	return nil
}

// InsertVMs inserts all test VM data into the database.
func InsertVMs(ctx context.Context, db *sql.DB) error {
	for _, vm := range VMs {
		_, err := db.ExecContext(ctx, `
			INSERT INTO vinfo (
				"VM ID", "VM", "Powerstate", "Connection state", "Cluster", "Datacenter",
				"Host", "Folder ID", "Firmware", "SMBIOS UUID", "Memory", "CPUs",
				"OS according to the configuration file", "DNS Name", "Primary IP Address",
				"In Use MiB", "Template", "FT State"
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, vm.ID, vm.Name, vm.PowerState, vm.ConnectionState, vm.Cluster, vm.Datacenter,
			vm.Host, vm.Folder, vm.Firmware, vm.UUID, vm.Memory, vm.CPUs,
			vm.GuestName, vm.DNSName, vm.IPAddress, vm.StorageUsed, vm.IsTemplate, vm.FTEnabled)
		if err != nil {
			return err
		}
	}

	for _, vm := range VMs {
		_, err := db.ExecContext(ctx, `
			INSERT INTO vcpu ("VM ID", "Sockets", "Cores p/s")
			VALUES (?, ?, ?)
		`, vm.ID, 1, vm.CPUs)
		if err != nil {
			return err
		}
	}

	for _, disk := range Disks {
		_, err := db.ExecContext(ctx, `
			INSERT INTO vdisk ("VM ID", "Capacity MiB", "Path", "Disk Mode", "Sharing mode", "Raw", "Controller")
			VALUES (?, ?, ?, ?, ?, ?, ?)
		`, disk.VMID, disk.CapacityMiB, disk.Path, disk.DiskMode, disk.Shared, disk.RDM, disk.Controller)
		if err != nil {
			return err
		}
	}

	for _, nic := range NICs {
		_, err := db.ExecContext(ctx, `
			INSERT INTO vnetwork ("VM ID", "Network", "Mac Address")
			VALUES (?, ?, ?)
		`, nic.VMID, nic.Network, nic.MAC)
		if err != nil {
			return err
		}
	}

	for _, concern := range Concerns {
		_, err := db.ExecContext(ctx, `
			INSERT INTO concerns ("VM_ID", "Concern_ID", "Label", "Category", "Assessment")
			VALUES (?, ?, ?, ?, ?)
		`, concern.VMID, concern.ConcernID, concern.Label, concern.Category, concern.Assessment)
		if err != nil {
			return err
		}
	}

	return nil
}

// InsertVMMemory inserts vmemory fixture data.
func InsertVMMemory(ctx context.Context, db *sql.DB) error {
	for _, m := range Memories {
		_, err := db.ExecContext(ctx, `
			INSERT INTO vmemory ("VM ID", "Hot Add", "Ballooned")
			VALUES (?, ?, ?)
		`, m.VMID, m.HotAdd, m.Ballooned)
		if err != nil {
			return err
		}
	}
	return nil
}

// InsertVMDatastores inserts vdatastore fixture data.
func InsertVMDatastores(ctx context.Context, db *sql.DB) error {
	for _, ds := range Datastores {
		_, err := db.ExecContext(ctx, `
			INSERT INTO vdatastore ("Name", "Hosts", "Address", "Object ID", "Free MiB", "MHA", "Capacity MiB", "Type", "Backing Devices")
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, ds.Name, ds.Hosts, ds.Address, ds.ObjectID, ds.FreeMiB, ds.MHA, ds.CapacityMiB, ds.Type, ds.BackingDevices)
		if err != nil {
			return err
		}
	}
	return nil
}

// InsertVMInspections inserts vm_inspection_status fixture data.
func InsertVMInspections(ctx context.Context, db *sql.DB) error {
	for _, ins := range Inspections {
		_, err := db.ExecContext(ctx, `
			INSERT INTO vm_inspection_status ("VM ID", status, error)
			VALUES (?, ?, ?)
		`, ins.VMID, ins.Status, ins.Error)
		if err != nil {
			return err
		}
	}
	return nil
}

// InsertVMUtilization inserts a completed rightsizing report and per-VM utilization rows.
// Only VMs in the Utilizations slice get data; the rest will have NULL utilization columns.
func InsertVMUtilization(ctx context.Context, db *sql.DB) error {
	reportID := "report-001"
	_, err := db.ExecContext(ctx, `
		INSERT INTO rightsizing_reports
			(id, vcenter, cluster_id, interval_id, window_start, window_end,
			 expected_sample_count, expected_batch_count, written_batch_count)
		VALUES (?, 'vcenter-test', '', 1,
			'2024-01-01 00:00:00+00', '2024-01-02 00:00:00+00',
			288, 1, 1)
	`, reportID)
	if err != nil {
		return err
	}

	for _, u := range Utilizations {
		_, err := db.ExecContext(ctx, `
			INSERT INTO rightsizing_vm_utilization
				(report_id, moid, vm_name, cpu_max_pct, mem_max_pct, disk_pct)
			VALUES (?, ?, ?, ?, ?, ?)
		`, reportID, u.VMID, u.VMID, u.CpuMaxPct, u.MemMaxPct, u.DiskPct)
		if err != nil {
			return err
		}
	}
	return nil
}
