package store_test

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"

	v2 "github.com/kubev2v/assisted-migration-agent/agent/api/v2"
	analyzerapi "github.com/kubev2v/assisted-migration-agent/analyzer/api/v1"
	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
	"github.com/kubev2v/assisted-migration-agent/test"
)

var _ = Describe("VMStore", func() {
	var (
		ctx    context.Context
		s      *store.Store
		db     *sql.DB
		pool   *store.Pool
		tmpDir string
	)

	DescribeTableSubtree("VMkernel and adapter network context",
		func(switchType, sourceMTU, expectedMTU string) {
			var apiInterfacesJSON, exportedInterfacesJSON, exportedPortGroupJSON string

			BeforeEach(func() {
				_, err := db.Exec(`
					INSERT INTO vhost ("Object ID", "Host") VALUES ('host-101', 'host-1');

					INSERT INTO vinfo ("VM ID", "VM", "Host", "Host ID")
					VALUES ('net-vm', 'network-vm', 'host-1', 'host-101');

					INSERT INTO vsc_vmk ("Host", "Host ID", "Device", "Key", "Port Group", "Type", "MTU")
					VALUES
					    ('host-1', 'host-101', 'vmk0', 'vmk-key', 'management', 'standard', 9000),
					    ('host-1', 'host-101', 'vmk1', 'vmk-key1', 'missing', 'standard', NULL);

					INSERT INTO vnetwork ("VM ID", "Network", "Mac Address", "Switch", "Type")
					VALUES
					    ('net-vm', 'management', '01', 'vSwitch0', 'assigned'),
					    ('net-vm', 'management', '02', 'vSwitch0', 'manual');
				`)
				Expect(err).NotTo(HaveOccurred())

				if switchType == "standard" {
					_, err = db.Exec(fmt.Sprintf(`
						INSERT INTO vport ("Host", "Port Group", "Switch")
						VALUES ('host-1', 'management', 'vSwitch0');

						INSERT INTO vswitch ("Host","Switch","Key","MTU")
						VALUES ('host-1', 'vSwitch0', 'switch-key', %s);
					`, sourceMTU))
				} else {
					_, err = db.Exec(fmt.Sprintf(`
						INSERT INTO dvport ("Port", "Switch", "Key", "Switch ID")
						VALUES ('management', 'vSwitch0', 'management', 'switch-key');

						INSERT INTO dvswitch ("Name", "Switch", "Object ID", "Max MTU")
						VALUES ('vSwitch0', 'vSwitch0', 'switch-key', %s);

						UPDATE vsc_vmk SET "Type" = 'distributed';
					`, sourceMTU))
				}
				Expect(err).NotTo(HaveOccurred())

				portGroupFields := fmt.Sprintf(`
    "name": "management",
    "type": "%s",
    "switch": {
        "id": "switch-key",
        "name": "vSwitch0",
        "type": "%s",
        "mtu": %s
    }`, switchType, switchType, expectedMTU)
				apiPortGroupJSON := "{" + portGroupFields + "}"
				exportedPortGroupJSON = `{"id": null,` + portGroupFields + "}"

				const interfacesJSON = `[
    {
        "device": "vmk0",
        "mtu": 9000,
        "portGroupRef": "management",
        "portGroup": %s
    },
    {
        "device": "vmk1",
        "mtu": null,
        "portGroupRef": "missing"
    }
]`
				apiInterfacesJSON = fmt.Sprintf(interfacesJSON, apiPortGroupJSON)
				exportedInterfacesJSON = fmt.Sprintf(interfacesJSON, exportedPortGroupJSON)
			})

			It("retains both adapters and the host's interfaces", func() {
				vm, err := s.VM().Get(ctx, "net-vm")
				Expect(err).NotTo(HaveOccurred())

				Expect(vm.HostVMkernelInterfaces).To(HaveLen(2))
				Expect(vm.HostVMkernelInterfaces[0].MTU).NotTo(BeNil())
				Expect(*vm.HostVMkernelInterfaces[0].MTU).To(Equal(int32(9000)))
				Expect(vm.HostVMkernelInterfaces[1].MTU).To(BeNil())
				Expect(vm.HostVMkernelInterfaces[1].PortGroup).To(BeNil())
				Expect(vm.NICs).To(HaveLen(2))
				Expect(vm.NICs[0].PortGroup.Switch.Name).To(Equal("vSwitch0"))

				mtu, err := json.Marshal(vm.NICs[0].PortGroup.Switch.MTU)
				Expect(err).NotTo(HaveOccurred())
				Expect(mtu).To(MatchJSON(expectedMTU))
			})

			DescribeTable("returns the same network context in VM details",
				func(api string) {
					vm, err := s.VM().Get(ctx, "net-vm")
					Expect(err).NotTo(HaveOccurred())

					var detail any
					if api == "appliance" {
						detail = v2.NewVirtualMachineDetailFromModel(*vm)
					} else {
						detail = analyzerapi.NewVirtualMachineDetailFromModel(*vm)
					}
					encoded, err := json.Marshal(detail)
					Expect(err).NotTo(HaveOccurred())

					var response map[string]json.RawMessage
					Expect(json.Unmarshal(encoded, &response)).To(Succeed())
					Expect(response["hostVmkernelInterfaces"]).To(MatchJSON(apiInterfacesJSON))
					Expect(string(response["nics"])).To(ContainSubstring(`"portGroup"`))
					Expect(string(encoded)).NotTo(ContainSubstring(`"maxMtu"`))
				},
				Entry("appliance v2", "appliance"),

				Entry("analyzer v1", "analyzer"),
			)

			It("exports host interfaces in the VM CSV", func() {
				path := filepath.Join(tmpDir, "vms.csv")
				Expect(s.Export().CopyScope(ctx, "vms", path)).To(Succeed())

				file, err := os.Open(path)
				Expect(err).NotTo(HaveOccurred())
				rows, err := csv.NewReader(file).ReadAll()
				Expect(file.Close()).To(Succeed())
				Expect(err).NotTo(HaveOccurred())

				Expect(rows).To(HaveLen(2))
				column := slices.Index(rows[0], "host_vmkernel_interfaces")
				Expect(column).To(BeNumerically(">=", 0))
				Expect(rows[1][column]).To(MatchJSON(exportedInterfacesJSON))
			})

			It("exports each adapter's group without changing its assignment type", func() {
				path := filepath.Join(tmpDir, "network.csv")
				Expect(s.Export().CopyScope(ctx, "network", path)).To(Succeed())

				file, err := os.Open(path)
				Expect(err).NotTo(HaveOccurred())
				rows, err := csv.NewReader(file).ReadAll()
				Expect(file.Close()).To(Succeed())
				Expect(err).NotTo(HaveOccurred())

				Expect(rows).To(HaveLen(3))
				groupColumn := slices.Index(rows[0], "port_group")
				typeColumn := slices.Index(rows[0], "type")
				Expect(groupColumn).To(BeNumerically(">=", 0))
				Expect(typeColumn).To(BeNumerically(">=", 0))
				Expect(rows[1][groupColumn]).To(MatchJSON(exportedPortGroupJSON))
				Expect(rows[2][groupColumn]).To(MatchJSON(exportedPortGroupJSON))
				Expect([]string{rows[1][typeColumn], rows[2][typeColumn]}).To(ConsistOf("assigned", "manual"))
			})
		},
		Entry("standard switch with MTU", "standard", "1500", "1500"),

		Entry("distributed switch with MTU", "distributed", "9000", "9000"),

		Entry("standard switch with unknown MTU", "standard", "NULL", "null"),

		Entry("distributed switch with unknown MTU", "distributed", "NULL", "null"),
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		tmpDir, err = os.MkdirTemp("", "vm-store-test-*")
		Expect(err).NotTo(HaveOccurred())

		pool = store.NewPool(5 * time.Minute)
		collDB, err := pool.NewDatabase("coll", filepath.Join(tmpDir, "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		var rawDB *sql.DB
		Expect(collDB.Migrate(ctx, func(mCtx context.Context, sqlDB *sql.DB) error {
			rawDB = sqlDB
			st, stErr := collDB.Store()
			if stErr != nil {
				return stErr
			}
			if pErr := duckdb_parser.New(st.Querier(), test.NewMockValidator()).Init(); pErr != nil {
				return pErr
			}
			return migrations.RunCollection(mCtx, sqlDB, "collection")
		})).To(Succeed())
		db = rawDB
		pool.Add(collDB)
		s, err = collDB.Store()
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		if pool != nil {
			pool.Close()
		}
		if tmpDir != "" {
			_ = os.RemoveAll(tmpDir)
		}
	})

	Context("Delete", func() {
		BeforeEach(func() {
			_, err := s.Querier().ExecContext(ctx, `
				INSERT INTO vinfo ("VM ID", "VM") VALUES
					('vm-delete-1', 'first'),
					('vm-delete-2', 'second')
			`)
			Expect(err).NotTo(HaveOccurred())
		})

		It("deletes only the matching VM", func() {
			Expect(s.VM().Delete(ctx, store.ByFilter("id = 'vm-delete-1'"))).To(Succeed())

			var ids []string
			rows, err := s.Querier().QueryContext(ctx, `SELECT "VM ID" FROM vinfo`)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(rows.Close)
			for rows.Next() {
				var id string
				Expect(rows.Scan(&id)).To(Succeed())
				ids = append(ids, id)
			}
			Expect(rows.Err()).NotTo(HaveOccurred())
			Expect(ids).To(ConsistOf("vm-delete-2"))
		})

		It("deletes all VMs when no filter is provided", func() {
			Expect(s.VM().Delete(ctx, nil)).To(Succeed())

			var count int
			err := s.Querier().QueryRowContext(ctx, `SELECT count(*) FROM vinfo`).Scan(&count)
			Expect(err).NotTo(HaveOccurred())
			Expect(count).To(BeZero())
		})

		It("keeps the selected VM IDs when the filter uses rows being deleted", func() {
			_, err := s.Querier().ExecContext(ctx, `
				INSERT INTO vdisk ("VM ID", "Capacity MiB") VALUES
					('vm-delete-1', 200),
					('vm-delete-2', 50)
			`)
			Expect(err).NotTo(HaveOccurred())
			_, err = s.Querier().ExecContext(ctx, `
				INSERT INTO vnetwork ("VM ID") VALUES ('vm-delete-1'), ('vm-delete-2')
			`)
			Expect(err).NotTo(HaveOccurred())

			Expect(s.VM().Delete(ctx, store.ByFilter("disk.capacity >= 100"))).To(Succeed())

			var vmID string
			err = s.Querier().QueryRowContext(ctx, `SELECT "VM ID" FROM vinfo`).Scan(&vmID)
			Expect(err).NotTo(HaveOccurred())
			Expect(vmID).To(Equal("vm-delete-2"))

			var networkVMID string
			err = s.Querier().QueryRowContext(ctx, `SELECT "VM ID" FROM vnetwork`).Scan(&networkVMID)
			Expect(err).NotTo(HaveOccurred())
			Expect(networkVMID).To(Equal("vm-delete-2"))
		})

		It("deletes dependent rows only for the matching VM", func() {
			fixtures := []struct {
				table     string
				column    string
				insertSQL string
			}{
				{
					table: "vm_inspection_concerns", column: `"VM ID"`,
					insertSQL: `INSERT INTO vm_inspection_concerns ("VM ID", inspection_id) VALUES ('vm-delete-1', 1), ('vm-delete-2', 2)`,
				},
				{
					table: "vm_metadata", column: "vm_id",
					insertSQL: `INSERT INTO vm_metadata (vm_id, key, value) VALUES ('vm-delete-1', 'env', 'one'), ('vm-delete-2', 'env', 'two')`,
				},
				{
					table: "vcpu", column: `"VM ID"`,
					insertSQL: `INSERT INTO vcpu ("VM ID") VALUES ('vm-delete-1'), ('vm-delete-2')`,
				},
				{
					table: "vmemory", column: `"VM ID"`,
					insertSQL: `INSERT INTO vmemory ("VM ID") VALUES ('vm-delete-1'), ('vm-delete-2')`,
				},
				{
					table: "vpartition", column: `"VM ID"`,
					insertSQL: `INSERT INTO vpartition ("VM ID", "Disk Path") VALUES ('vm-delete-1','/'), ('vm-delete-2','/')`,
				},
				{
					table: "vdisk", column: `"VM ID"`,
					insertSQL: `INSERT INTO vdisk ("VM ID") VALUES ('vm-delete-1'), ('vm-delete-2')`,
				},
				{
					table: "vnetwork", column: `"VM ID"`,
					insertSQL: `INSERT INTO vnetwork ("VM ID") VALUES ('vm-delete-1'), ('vm-delete-2')`,
				},
				{
					table: "concerns", column: `"VM_ID"`,
					insertSQL: `INSERT INTO concerns ("VM_ID") VALUES ('vm-delete-1'), ('vm-delete-2')`,
				},
				{
					table: "vm_inspection_status", column: `"VM ID"`,
					insertSQL: `INSERT INTO vm_inspection_status ("VM ID", status) VALUES ('vm-delete-1', 'done'), ('vm-delete-2', 'done')`,
				},
				{
					table: "vm_applications", column: "vm_id",
					insertSQL: `INSERT INTO vm_applications (app_name, app_desc, vm_id, vm_name) VALUES ('app', 'test', 'vm-delete-1', 'first'), ('app', 'test', 'vm-delete-2', 'second')`,
				},
			}

			for _, fixture := range fixtures {
				_, err := s.Querier().ExecContext(ctx, fixture.insertSQL)
				Expect(err).NotTo(HaveOccurred(), fixture.table)
			}

			Expect(s.VM().Delete(ctx, store.ByFilter("id = 'vm-delete-1'"))).To(Succeed())

			for _, fixture := range fixtures {
				query := fmt.Sprintf("SELECT count(*) FROM %s WHERE %s = ?", fixture.table, fixture.column)

				var deletedCount int
				err := s.Querier().QueryRowContext(ctx, query, "vm-delete-1").Scan(&deletedCount)
				Expect(err).NotTo(HaveOccurred(), fixture.table)
				Expect(deletedCount).To(BeZero(), fixture.table)

				var remainingCount int
				err = s.Querier().QueryRowContext(ctx, query, "vm-delete-2").Scan(&remainingCount)
				Expect(err).NotTo(HaveOccurred(), fixture.table)
				Expect(remainingCount).To(Equal(1), fixture.table)
			}
		})
	})

	// Helper to insert test data into vinfo table
	insertVM := func(id, name, powerState, cluster string, memory int32) {
		_, err := s.Querier().ExecContext(ctx, `
			INSERT INTO vinfo ("VM ID", "VM", "Powerstate", "Cluster", "Memory", "Template")
			VALUES (?, ?, ?, ?, ?, false)
		`, id, name, powerState, cluster, memory)
		Expect(err).NotTo(HaveOccurred())
	}

	// Helper to insert VM with template flag
	insertVMWithTemplate := func(id, name, powerState, cluster string, memory int32, isTemplate bool) {
		_, err := s.Querier().ExecContext(ctx, `
			INSERT INTO vinfo ("VM ID", "VM", "Powerstate", "Cluster", "Memory", "Template")
			VALUES (?, ?, ?, ?, ?, ?)
		`, id, name, powerState, cluster, memory, isTemplate)
		Expect(err).NotTo(HaveOccurred())
	}

	// Helper to insert disk data into vdisk table
	insertDisk := func(vmID string, capacityMiB int64) {
		_, err := s.Querier().ExecContext(ctx, `
			INSERT INTO vdisk ("VM ID", "Capacity MiB")
			VALUES (?, ?)
		`, vmID, capacityMiB)
		Expect(err).NotTo(HaveOccurred())
	}

	// Helper to insert concerns for a VM
	insertConcern := func(vmID, concernID, label, category string) {
		_, err := s.Querier().ExecContext(ctx, `
			INSERT INTO concerns ("VM_ID", "Concern_ID", "Label", "Category", "Assessment")
			VALUES (?, ?, ?, ?, 'Needs attention')
		`, vmID, concernID, label, category)
		Expect(err).NotTo(HaveOccurred())
	}

	// Helper to insert VM with folder information
	insertVMWithFolder := func(id, name, folderID, folderName string) {
		_, err := s.Querier().ExecContext(ctx, `
			INSERT INTO vinfo ("VM ID", "VM", "Powerstate", "Cluster", "Memory", "Template", "Folder ID", "Folder")
			VALUES (?, ?, 'poweredOn', 'cluster-a', 4096, false, ?, ?)
		`, id, name, folderID, folderName)
		Expect(err).NotTo(HaveOccurred())
	}

	Context("List", func() {
		BeforeEach(func() {
			// Insert test VMs
			insertVM("vm-1", "web-server-1", "poweredOn", "cluster-a", 4096)
			insertVM("vm-2", "web-server-2", "poweredOn", "cluster-a", 8192)
			insertVM("vm-3", "db-server-1", "poweredOff", "cluster-b", 16384)
			insertVM("vm-4", "app-server-1", "poweredOn", "cluster-c", 8192)
			insertVM("vm-5", "app-server-2", "suspended", "cluster-c", 32768)

			// Insert disk data
			insertDisk("vm-1", 100)
			insertDisk("vm-2", 200)
			insertDisk("vm-3", 500)
			insertDisk("vm-4", 150)
			insertDisk("vm-5", 150)

			// Insert some concerns
			insertConcern("vm-3", "concern-1", "High CPU usage", "Warning")
			insertConcern("vm-3", "concern-2", "Outdated OS", "Warning")
			insertConcern("vm-5", "concern-3", "Network issue", "Warning")
		})

		// Given VMs in the database
		// When we list without filters
		// Then it should return all VMs
		It("should return all VMs without filters", func() {
			// Act
			vms, err := s.VM().List(ctx, nil)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vms).To(HaveLen(5))
		})

		Context("ByClusters", func() {
			// Given VMs in different clusters
			// When we filter by a single cluster
			// Then it should return only VMs in that cluster
			It("should filter by single cluster", func() {
				// Act
				vms, err := s.VM().List(ctx, store.ByFilter("cluster = 'cluster-a'"))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(HaveLen(2))
				for _, vm := range vms {
					Expect(vm.Cluster).To(Equal("cluster-a"))
				}
			})

			// Given VMs in different clusters
			// When we filter by multiple clusters
			// Then it should return VMs in any of those clusters (OR)
			It("should filter by multiple clusters (OR)", func() {
				// Act
				vms, err := s.VM().List(ctx, store.ByFilter("cluster in ['cluster-a', 'cluster-b']"))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(HaveLen(3))
			})

			// Given VMs whose cluster names differ from the inventory cluster ids
			// When we filter by cluster_id
			// Then it should return only VMs in the cluster with that object id
			It("should filter by inventory cluster id", func() {
				_, err := s.Querier().ExecContext(ctx, `
					INSERT INTO vcluster ("Name", "Object ID")
					VALUES ('cluster-a', 'cluster-fb55d09a08ee0c0f'),
					       ('cluster-b', 'domain-c2')
				`)
				Expect(err).NotTo(HaveOccurred())

				vms, err := s.VM().List(ctx, store.ByFilter("cluster_id = 'cluster-fb55d09a08ee0c0f'"))
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(HaveLen(2))
				for _, vm := range vms {
					Expect(vm.Cluster).To(Equal("cluster-a"))
				}

				count, err := s.VM().Count(ctx, store.ByFilter("cluster_id = 'domain-c2'"))
				Expect(err).NotTo(HaveOccurred())
				Expect(count).To(Equal(1))

				none, err := s.VM().List(ctx, store.ByFilter("cluster_id = 'domain-c999'"))
				Expect(err).NotTo(HaveOccurred())
				Expect(none).To(BeEmpty())
			})
		})

		Context("ByStatus", func() {
			// Given VMs with different power states
			// When we filter by a single status
			// Then it should return only VMs with that status
			It("should filter by single status", func() {
				// Act
				vms, err := s.VM().List(ctx, store.ByFilter("powerstate = 'poweredOn'"))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(HaveLen(3))
				for _, vm := range vms {
					Expect(vm.PowerState).To(Equal("poweredOn"))
				}
			})

			// Given VMs with different power states
			// When we filter by multiple statuses
			// Then it should return VMs with any of those statuses (OR)
			It("should filter by multiple statuses (OR)", func() {
				// Act
				vms, err := s.VM().List(ctx, store.ByFilter("powerstate in ['poweredOn', 'poweredOff']"))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(HaveLen(4))
			})
		})

		Context("ByIssues", func() {
			// Given VMs with different issue counts
			// When we filter by minimum issue count of 2
			// Then it should return only VMs with at least 2 issues
			It("should filter VMs with at least N issues", func() {
				// Act
				vms, err := s.VM().List(ctx, store.ByFilter("issues_count >= 2"))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(HaveLen(1))
				Expect(vms[0].ID).To(Equal("vm-3"))
				Expect(vms[0].IssueCount).To(Equal(2))
			})

			// Given VMs with different issue counts
			// When we filter by minimum issue count of 1
			// Then it should return VMs with at least 1 issue
			It("should filter VMs with at least 1 issue", func() {
				// Act
				vms, err := s.VM().List(ctx, store.ByFilter("issues_count >= 1"))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(HaveLen(2)) // vm-3 and vm-5
			})
		})

		Context("ByDiskSizeRange", func() {
			// Given VMs with different disk sizes
			// When we filter by disk size range
			// Then it should return only VMs within that range
			It("should filter by disk size range", func() {
				// Act
				vms, err := s.VM().List(ctx, store.ByFilter("total_disk_capacity >= 100 and total_disk_capacity < 200"))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(HaveLen(3))
				for _, vm := range vms {
					Expect(vm.DiskSize).To(BeNumerically(">=", 100))
					Expect(vm.DiskSize).To(BeNumerically("<", 200))
				}
			})

			// Given VMs with specific disk sizes
			// When we filter by a range that matches no VMs
			// Then it should return empty result
			It("should return empty when no VMs in range", func() {
				// Act
				vms, err := s.VM().List(ctx, store.ByFilter("total_disk_capacity >= 1000 and total_disk_capacity < 2000"))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(BeEmpty())
			})
		})

		Context("ByMemorySizeRange", func() {
			// Given VMs with different memory sizes
			// When we filter by memory size range
			// Then it should return only VMs within that range
			It("should filter by memory size range", func() {
				// Act
				vms, err := s.VM().List(ctx, store.ByFilter("memory >= 8000 and memory < 20000"))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(HaveLen(3))
				for _, vm := range vms {
					Expect(vm.Memory).To(BeNumerically(">=", 8000))
					Expect(vm.Memory).To(BeNumerically("<", 20000))
				}
			})
		})

		Context("WithLimit and WithOffset", func() {
			// Given multiple VMs in the database
			// When we list with a limit
			// Then it should return only that many results
			It("should limit results", func() {
				// Act
				vms, err := s.VM().List(ctx, nil, store.WithLimit(2))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(HaveLen(2))
			})

			// Given multiple VMs in the database
			// When we list with offset and limit
			// Then it should return paginated results
			It("should offset results", func() {
				// Arrange
				firstPage, err := s.VM().List(ctx, nil, store.WithDefaultSort(), store.WithLimit(2))
				Expect(err).NotTo(HaveOccurred())
				Expect(firstPage).To(HaveLen(2))

				// Act
				secondPage, err := s.VM().List(ctx, nil, store.WithDefaultSort(), store.WithOffset(2), store.WithLimit(2))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(secondPage).To(HaveLen(2))
				for _, vm := range secondPage {
					Expect(vm.ID).NotTo(Equal(firstPage[0].ID))
					Expect(vm.ID).NotTo(Equal(firstPage[1].ID))
				}
			})
		})

		Context("WithSort", func() {
			// Given VMs with different names
			// When we sort by name ascending
			// Then results should be ordered alphabetically
			It("should sort by name ascending", func() {
				// Act
				vms, err := s.VM().List(ctx, nil, store.WithSort([]store.SortParam{{Field: "name", Desc: false}}))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(HaveLen(5))
				Expect(vms[0].Name).To(Equal("app-server-1"))
				Expect(vms[1].Name).To(Equal("app-server-2"))
			})

			// Given VMs with different memory sizes
			// When we sort by memory descending
			// Then results should be ordered from highest to lowest memory
			It("should sort by memory descending", func() {
				// Act
				vms, err := s.VM().List(ctx, nil, store.WithSort([]store.SortParam{{Field: "memory", Desc: true}}))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(HaveLen(5))
				Expect(vms[0].Memory).To(Equal(int32(32768)))
			})

			// Given VMs with different issue counts
			// When we sort by issues descending
			// Then results should be ordered from most to least issues
			It("should sort by issues descending", func() {
				// Act
				vms, err := s.VM().List(ctx, nil, store.WithSort([]store.SortParam{{Field: "issues", Desc: true}}))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(HaveLen(5))
				Expect(vms[0].IssueCount).To(Equal(2)) // vm-3 has 2 issues
			})

			// Given VMs with mixed datacenter values that do not match id order
			// When we sort by datacenter ascending
			// Then the VM that owns DC-A moves as a whole row (id and other fields stay together)
			It("should sort by datacenter ascending", func() {
				_, err := s.Querier().ExecContext(ctx, `
					UPDATE vinfo SET "Datacenter" = CASE "VM ID"
						WHEN 'vm-1' THEN 'DC-C'
						WHEN 'vm-2' THEN 'DC-B'
						WHEN 'vm-3' THEN 'DC-A'
						ELSE 'DC-B'
					END
				`)
				Expect(err).NotTo(HaveOccurred())

				// Act
				vms, err := s.VM().List(ctx, nil, store.WithSort([]store.SortParam{{Field: "datacenter", Desc: false}}))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(HaveLen(5))
				Expect(vms[0].Datacenter).To(Equal("DC-A"))
				Expect(vms[0].ID).To(Equal("vm-3"))
				Expect(vms[0].Name).To(Equal("db-server-1"))
			})

			// Given VMs with known CPU utilization values
			// When we sort by cpuUsage descending
			// Then VMs with highest CPU come first and VMs without data come last
			It("should sort by cpuUsage descending (NULLs last)", func() {
				// IDs are chosen so alphabetical order conflicts with the expected utilization order,
				// ensuring the test fails without implementation (not just coincidentally passes).
				// Alphabetical: vm-cpu-a < vm-cpu-b < vm-cpu-c
				// Expected CPU DESC order: vm-cpu-c (80%) < vm-cpu-b (30%) < vm-cpu-a (NULL)
				insertVM("vm-cpu-a", "cpu-none", "poweredOn", "cluster-a", 2048)
				insertVM("vm-cpu-b", "cpu-low", "poweredOn", "cluster-a", 2048)
				insertVM("vm-cpu-c", "cpu-high", "poweredOn", "cluster-a", 2048)

				_, err := s.Querier().ExecContext(ctx, `
					INSERT INTO rightsizing_reports
						(id, vcenter, cluster_id, interval_id, window_start, window_end,
						 expected_sample_count, expected_batch_count, written_batch_count)
					VALUES ('r-sort-cpu', 'vc', '', 1,
						'2024-01-01 00:00:00+00', '2024-01-02 00:00:00+00', 288, 1, 1)
				`)
				Expect(err).NotTo(HaveOccurred())

				// vm-cpu-c: 80%, vm-cpu-b: 30%, vm-cpu-a: no data
				_, err = s.Querier().ExecContext(ctx, `
					INSERT INTO rightsizing_vm_utilization (report_id, moid, vm_name, cpu_max_pct)
					VALUES ('r-sort-cpu', 'vm-cpu-c', 'cpu-high', 80.0),
					       ('r-sort-cpu', 'vm-cpu-b', 'cpu-low', 30.0)
				`)
				Expect(err).NotTo(HaveOccurred())

				// Act
				vms, err := s.VM().List(ctx, nil, store.WithSort([]store.SortParam{{Field: "cpuUsage", Desc: true}}))
				Expect(err).NotTo(HaveOccurred())

				// Find positions of the three test VMs
				posHigh, posLow, posNone := -1, -1, -1
				for i, vm := range vms {
					switch vm.ID {
					case "vm-cpu-c":
						posHigh = i
					case "vm-cpu-b":
						posLow = i
					case "vm-cpu-a":
						posNone = i
					}
				}
				Expect(posHigh).NotTo(Equal(-1), "vm-cpu-c not found")
				Expect(posLow).NotTo(Equal(-1), "vm-cpu-b not found")
				Expect(posNone).NotTo(Equal(-1), "vm-cpu-a not found")

				// 80% before 30% before NULL
				Expect(posHigh).To(BeNumerically("<", posLow), "vm-cpu-c (80%%) should come before vm-cpu-b (30%%)")
				Expect(posLow).To(BeNumerically("<", posNone), "vm-cpu-b (30%%) should come before vm-cpu-a (NULL)")
			})

			// Given VMs with known disk utilization values
			// When we sort by diskUsage ascending
			// Then VMs are ordered from lowest to highest disk usage, NULLs last
			It("should sort by diskUsage ascending (NULLs last)", func() {
				// Alphabetical: vm-disk-a < vm-disk-b < vm-disk-c
				// Expected disk ASC order: vm-disk-c (10%) < vm-disk-b (90%) < vm-disk-a (NULL)
				// Conflicts with alphabetical, so test fails without implementation.
				insertVM("vm-disk-a", "disk-none", "poweredOn", "cluster-a", 2048)
				insertVM("vm-disk-b", "disk-high", "poweredOn", "cluster-a", 2048)
				insertVM("vm-disk-c", "disk-low", "poweredOn", "cluster-a", 2048)

				_, err := s.Querier().ExecContext(ctx, `
					INSERT INTO rightsizing_reports
						(id, vcenter, cluster_id, interval_id, window_start, window_end,
						 expected_sample_count, expected_batch_count, written_batch_count)
					VALUES ('r-sort-disk', 'vc', '', 1,
						'2024-01-01 00:00:00+00', '2024-01-02 00:00:00+00', 288, 1, 1)
				`)
				Expect(err).NotTo(HaveOccurred())

				// vm-disk-c: 10%, vm-disk-b: 90%, vm-disk-a: no data
				_, err = s.Querier().ExecContext(ctx, `
					INSERT INTO rightsizing_vm_utilization (report_id, moid, vm_name, disk_pct)
					VALUES ('r-sort-disk', 'vm-disk-c', 'disk-low', 10.0),
					       ('r-sort-disk', 'vm-disk-b', 'disk-high', 90.0)
				`)
				Expect(err).NotTo(HaveOccurred())

				// Act
				vms, err := s.VM().List(ctx, nil, store.WithSort([]store.SortParam{{Field: "diskUsage", Desc: false}}))
				Expect(err).NotTo(HaveOccurred())

				posLow, posHigh, posNone := -1, -1, -1
				for i, vm := range vms {
					switch vm.ID {
					case "vm-disk-c":
						posLow = i
					case "vm-disk-b":
						posHigh = i
					case "vm-disk-a":
						posNone = i
					}
				}
				Expect(posLow).NotTo(Equal(-1))
				Expect(posHigh).NotTo(Equal(-1))
				Expect(posNone).NotTo(Equal(-1))

				// 10% before 90% before NULL
				Expect(posLow).To(BeNumerically("<", posHigh), "low disk (10%%) should come before high disk (90%%)")
				Expect(posHigh).To(BeNumerically("<", posNone), "high disk (90%%) should come before NULL disk")
			})

			// Given VMs with known memory utilization values
			// When we sort by ramUsage descending
			// Then VMs are ordered from highest to lowest mem usage, NULLs last
			It("should sort by ramUsage descending (NULLs last)", func() {
				// Alphabetical: vm-ram-a < vm-ram-b < vm-ram-c
				// Expected RAM DESC order: vm-ram-c (85%) < vm-ram-b (25%) < vm-ram-a (NULL)
				// Conflicts with alphabetical, so test fails without implementation.
				insertVM("vm-ram-a", "ram-none", "poweredOn", "cluster-a", 2048)
				insertVM("vm-ram-b", "ram-low", "poweredOn", "cluster-a", 2048)
				insertVM("vm-ram-c", "ram-high", "poweredOn", "cluster-a", 2048)

				_, err := s.Querier().ExecContext(ctx, `
					INSERT INTO rightsizing_reports
						(id, vcenter, cluster_id, interval_id, window_start, window_end,
						 expected_sample_count, expected_batch_count, written_batch_count)
					VALUES ('r-sort-ram', 'vc', '', 1,
						'2024-01-01 00:00:00+00', '2024-01-02 00:00:00+00', 288, 1, 1)
				`)
				Expect(err).NotTo(HaveOccurred())

				// vm-ram-c: 85%, vm-ram-b: 25%, vm-ram-a: no data
				_, err = s.Querier().ExecContext(ctx, `
					INSERT INTO rightsizing_vm_utilization (report_id, moid, vm_name, mem_max_pct)
					VALUES ('r-sort-ram', 'vm-ram-c', 'ram-high', 85.0),
					       ('r-sort-ram', 'vm-ram-b', 'ram-low', 25.0)
				`)
				Expect(err).NotTo(HaveOccurred())

				// Act
				vms, err := s.VM().List(ctx, nil, store.WithSort([]store.SortParam{{Field: "ramUsage", Desc: true}}))
				Expect(err).NotTo(HaveOccurred())

				posHigh, posLow, posNone := -1, -1, -1
				for i, vm := range vms {
					switch vm.ID {
					case "vm-ram-c":
						posHigh = i
					case "vm-ram-b":
						posLow = i
					case "vm-ram-a":
						posNone = i
					}
				}
				Expect(posHigh).NotTo(Equal(-1))
				Expect(posLow).NotTo(Equal(-1))
				Expect(posNone).NotTo(Equal(-1))

				// 85% before 25% before NULL
				Expect(posHigh).To(BeNumerically("<", posLow), "vm-ram-c (85%%) should come before vm-ram-b (25%%)")
				Expect(posLow).To(BeNumerically("<", posNone), "vm-ram-b (25%%) should come before vm-ram-a (NULL)")
			})

			// Given VMs with known cpu_avg_pct values
			// When we sort by cpuAvg descending
			// Then VMs with highest average CPU come first and VMs without data come last
			It("should sort by cpuAvg descending (NULLs last)", func() {
				// Alphabetical: vm-cavg-a < vm-cavg-b < vm-cavg-c
				// Expected cpuAvg DESC: vm-cavg-c (75%) then vm-cavg-b (25%) then vm-cavg-a (NULL)
				// Conflicts with alphabetical — test cannot pass accidentally.
				insertVM("vm-cavg-a", "cavg-none", "poweredOn", "cluster-a", 2048)
				insertVM("vm-cavg-b", "cavg-low", "poweredOn", "cluster-a", 2048)
				insertVM("vm-cavg-c", "cavg-high", "poweredOn", "cluster-a", 2048)

				_, err := s.Querier().ExecContext(ctx, `
					INSERT INTO rightsizing_reports
						(id, vcenter, cluster_id, interval_id, window_start, window_end,
						 expected_sample_count, expected_batch_count, written_batch_count)
					VALUES ('r-sort-cavg', 'vc', '', 1,
						'2024-01-01 00:00:00+00', '2024-01-02 00:00:00+00', 288, 1, 1)
				`)
				Expect(err).NotTo(HaveOccurred())

				_, err = s.Querier().ExecContext(ctx, `
					INSERT INTO rightsizing_vm_utilization (report_id, moid, vm_name, cpu_avg_pct)
					VALUES ('r-sort-cavg', 'vm-cavg-c', 'cavg-high', 75.0),
					       ('r-sort-cavg', 'vm-cavg-b', 'cavg-low',  25.0)
				`)
				Expect(err).NotTo(HaveOccurred())

				vms, err := s.VM().List(ctx, nil, store.WithSort([]store.SortParam{{Field: "cpuAvg", Desc: true}}))
				Expect(err).NotTo(HaveOccurred())

				posHigh, posLow, posNone := -1, -1, -1
				for i, vm := range vms {
					switch vm.ID {
					case "vm-cavg-c":
						posHigh = i
					case "vm-cavg-b":
						posLow = i
					case "vm-cavg-a":
						posNone = i
					}
				}
				Expect(posHigh).NotTo(Equal(-1), "vm-cavg-c not found")
				Expect(posLow).NotTo(Equal(-1), "vm-cavg-b not found")
				Expect(posNone).NotTo(Equal(-1), "vm-cavg-a not found")

				Expect(posHigh).To(BeNumerically("<", posLow), "75%% should come before 25%%")
				Expect(posLow).To(BeNumerically("<", posNone), "25%% should come before NULL")
			})

			// Given VMs with known mem_avg_pct values
			// When we sort by memAvg ascending
			// Then VMs are ordered from lowest to highest average memory, NULLs last
			It("should sort by memAvg ascending (NULLs last)", func() {
				// Alphabetical: vm-mavg-a < vm-mavg-b < vm-mavg-c
				// Expected memAvg ASC: vm-mavg-c (8%) then vm-mavg-b (92%) then vm-mavg-a (NULL)
				// Conflicts with alphabetical — test cannot pass accidentally.
				insertVM("vm-mavg-a", "mavg-none", "poweredOn", "cluster-a", 2048)
				insertVM("vm-mavg-b", "mavg-high", "poweredOn", "cluster-a", 2048)
				insertVM("vm-mavg-c", "mavg-low", "poweredOn", "cluster-a", 2048)

				_, err := s.Querier().ExecContext(ctx, `
					INSERT INTO rightsizing_reports
						(id, vcenter, cluster_id, interval_id, window_start, window_end,
						 expected_sample_count, expected_batch_count, written_batch_count)
					VALUES ('r-sort-mavg', 'vc', '', 1,
						'2024-01-01 00:00:00+00', '2024-01-02 00:00:00+00', 288, 1, 1)
				`)
				Expect(err).NotTo(HaveOccurred())

				_, err = s.Querier().ExecContext(ctx, `
					INSERT INTO rightsizing_vm_utilization (report_id, moid, vm_name, mem_avg_pct)
					VALUES ('r-sort-mavg', 'vm-mavg-c', 'mavg-low',  8.0),
					       ('r-sort-mavg', 'vm-mavg-b', 'mavg-high', 92.0)
				`)
				Expect(err).NotTo(HaveOccurred())

				vms, err := s.VM().List(ctx, nil, store.WithSort([]store.SortParam{{Field: "memAvg", Desc: false}}))
				Expect(err).NotTo(HaveOccurred())

				posLow, posHigh, posNone := -1, -1, -1
				for i, vm := range vms {
					switch vm.ID {
					case "vm-mavg-c":
						posLow = i
					case "vm-mavg-b":
						posHigh = i
					case "vm-mavg-a":
						posNone = i
					}
				}
				Expect(posLow).NotTo(Equal(-1), "vm-mavg-c not found")
				Expect(posHigh).NotTo(Equal(-1), "vm-mavg-b not found")
				Expect(posNone).NotTo(Equal(-1), "vm-mavg-a not found")

				Expect(posLow).To(BeNumerically("<", posHigh), "8%% should come before 92%%")
				Expect(posHigh).To(BeNumerically("<", posNone), "92%% should come before NULL")
			})
		})

		Context("combined filters", func() {
			// Given VMs in different clusters with different statuses
			// When we combine cluster and status filters
			// Then it should return VMs matching both conditions (AND)
			It("should combine cluster and status filters (AND)", func() {
				// Act
				vms, err := s.VM().List(ctx,
					store.ByFilter("cluster = 'cluster-a' and powerstate = 'poweredOn'"),
				)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(HaveLen(2))
				for _, vm := range vms {
					Expect(vm.Cluster).To(Equal("cluster-a"))
					Expect(vm.PowerState).To(Equal("poweredOn"))
				}
			})

			// Given VMs in different clusters with different memory sizes
			// When we combine cluster and memory range filters
			// Then it should return VMs matching both conditions
			It("should combine cluster and memory range filters", func() {
				// Act
				vms, err := s.VM().List(ctx,
					store.ByFilter("cluster = 'cluster-a' and memory >= 4000 and memory < 10000"),
				)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(HaveLen(2))
			})

			// Given VMs with different statuses
			// When we combine status filter with pagination
			// Then it should return paginated filtered results
			It("should combine multiple filters with pagination", func() {
				// Act
				vms, err := s.VM().List(ctx,
					store.ByFilter("powerstate = 'poweredOn'"),
					store.WithLimit(1),
					store.WithOffset(1),
				)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(HaveLen(1))
			})
		})

		Context("IsMigratable", func() {
			BeforeEach(func() {
				// Add critical concern to vm-3, making it non-migratable
				insertConcern("vm-3", "concern-critical", "RDM disk detected", "Critical")
			})

			// Given VMs with different issue categories
			// When we list VMs
			// Then VMs with critical concerns should have IsMigratable=false
			It("should set IsMigratable=false for VMs with critical concerns", func() {
				// Act
				vms, err := s.VM().List(ctx, nil, store.WithDefaultSort())

				// Assert
				Expect(err).NotTo(HaveOccurred())

				// Find vm-3 which has a critical concern
				var vm3Found bool
				for _, vm := range vms {
					if vm.ID == "vm-3" {
						vm3Found = true
						Expect(vm.IsMigratable).To(BeFalse(), "vm-3 should not be migratable due to critical concern")
					}
				}
				Expect(vm3Found).To(BeTrue(), "vm-3 should be in the list")
			})

			// Given VMs with only warning concerns
			// When we list VMs
			// Then VMs with only warning concerns should have IsMigratable=true
			It("should set IsMigratable=true for VMs with only warning concerns", func() {
				// Act
				vms, err := s.VM().List(ctx, nil, store.WithDefaultSort())

				// Assert
				Expect(err).NotTo(HaveOccurred())

				// Find vm-5 which has only warning concerns
				var vm5Found bool
				for _, vm := range vms {
					if vm.ID == "vm-5" {
						vm5Found = true
						Expect(vm.IsMigratable).To(BeTrue(), "vm-5 should be migratable (only warning concerns)")
					}
				}
				Expect(vm5Found).To(BeTrue(), "vm-5 should be in the list")
			})

			// Given VMs with no concerns
			// When we list VMs
			// Then VMs with no concerns should have IsMigratable=true
			It("should set IsMigratable=true for VMs with no concerns", func() {
				// Act
				vms, err := s.VM().List(ctx, nil, store.WithDefaultSort())

				// Assert
				Expect(err).NotTo(HaveOccurred())

				// Find vm-1 which has no concerns
				var vm1Found bool
				for _, vm := range vms {
					if vm.ID == "vm-1" {
						vm1Found = true
						Expect(vm.IsMigratable).To(BeTrue(), "vm-1 should be migratable (no concerns)")
					}
				}
				Expect(vm1Found).To(BeTrue(), "vm-1 should be in the list")
			})
		})

		Context("IsTemplate", func() {
			BeforeEach(func() {
				// Insert a template VM
				insertVMWithTemplate("vm-template", "template-server", "poweredOff", "cluster-a", 2048, true)
			})

			// Given VMs including templates
			// When we list VMs
			// Then template VMs should have IsTemplate=true
			It("should set IsTemplate=true for template VMs", func() {
				// Act
				vms, err := s.VM().List(ctx, nil, store.WithDefaultSort())

				// Assert
				Expect(err).NotTo(HaveOccurred())

				// Find the template VM
				var templateFound bool
				for _, vm := range vms {
					if vm.ID == "vm-template" {
						templateFound = true
						Expect(vm.IsTemplate).To(BeTrue(), "vm-template should be marked as template")
					}
				}
				Expect(templateFound).To(BeTrue(), "vm-template should be in the list")
			})

			// Given regular VMs
			// When we list VMs
			// Then regular VMs should have IsTemplate=false
			It("should set IsTemplate=false for regular VMs", func() {
				// Act
				vms, err := s.VM().List(ctx, nil, store.WithDefaultSort())

				// Assert
				Expect(err).NotTo(HaveOccurred())

				// Check that regular VMs are not templates
				for _, vm := range vms {
					if vm.ID != "vm-template" {
						Expect(vm.IsTemplate).To(BeFalse(), "%s should not be marked as template", vm.ID)
					}
				}
			})

			It("should treat a missing RVTools Template value as false", func() {
				_, err := s.Querier().ExecContext(ctx, `
					INSERT INTO vinfo ("VM ID", "VM", "Powerstate", "Cluster", "Memory")
					VALUES ('vm-no-template', 'rvtools-vm', 'poweredOn', 'cluster-a', 4096)
				`)
				Expect(err).NotTo(HaveOccurred())

				vms, err := s.VM().List(ctx, nil, store.WithDefaultSort())
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(ContainElement(HaveField("ID", "vm-no-template")))
				for _, vm := range vms {
					if vm.ID == "vm-no-template" {
						Expect(vm.IsTemplate).To(BeFalse())
					}
				}
			})
		})
	})

	Context("Count", func() {
		BeforeEach(func() {
			insertVM("vm-1", "vm1", "poweredOn", "cluster-a", 4096)
			insertVM("vm-2", "vm2", "poweredOn", "cluster-a", 8192)
			insertVM("vm-3", "vm3", "poweredOff", "cluster-b", 16384)

			insertDisk("vm-1", 100)
			insertDisk("vm-2", 200)
			insertDisk("vm-3", 500)
		})

		// Given VMs in the database
		// When we count without filters
		// Then it should return the total count
		It("should count all VMs without filters", func() {
			// Act
			count, err := s.VM().Count(ctx, nil)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(count).To(Equal(3))
		})

		// Given VMs with different statuses
		// When we count with a status filter
		// Then it should return only the count of matching VMs
		It("should count VMs with filter", func() {
			// Act
			count, err := s.VM().Count(ctx, store.ByFilter("powerstate = 'poweredOn'"))

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(count).To(Equal(2))
		})
	})

	Context("Get", func() {
		BeforeEach(func() {
			err := test.InsertVMs(ctx, db)
			Expect(err).NotTo(HaveOccurred())
		})

		It("reads VM details with deprecated lambda syntax disabled", func() {
			db.SetMaxOpenConns(1)
			_, err := db.ExecContext(ctx, `SET lambda_syntax = 'DISABLE_SINGLE_ARROW'`)
			Expect(err).NotTo(HaveOccurred())

			vm, err := s.VM().Get(ctx, "vm-003")
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.ID).To(Equal("vm-003"))
		})

		DescribeTable("preserves annotation and VM identity fields in the API response", func(annotation sql.NullString, expected string) {
			insertVMWithFolder("vm-annotation", "annotation-vm-name", "folder-annotation", "annotation-folder-name")
			_, err := s.Querier().ExecContext(ctx, `
				UPDATE vinfo SET "Annotation" = ?, "Host" = ?, "SMBIOS UUID" = ? WHERE "VM ID" = ?
			`, annotation, "annotation-host", "annotation-uuid", "vm-annotation")
			Expect(err).NotTo(HaveOccurred())

			vm, err := s.VM().Get(ctx, "vm-annotation")
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.Annotation).To(Equal(expected))
			Expect(vm.ID).To(Equal("vm-annotation"))
			Expect(vm.Name).To(Equal("annotation-vm-name"))
			Expect(vm.Folder).To(Equal("folder-annotation"))
			Expect(vm.Host).To(Equal("annotation-host"))
			Expect(vm.UUID).To(Equal("annotation-uuid"))

			raw, err := json.Marshal(v2.NewVirtualMachineDetailFromModel(*vm))
			Expect(err).NotTo(HaveOccurred())
			var fields map[string]any
			Expect(json.Unmarshal(raw, &fields)).To(Succeed())
			Expect(fields).To(HaveKeyWithValue("id", "vm-annotation"))
			Expect(fields).To(HaveKeyWithValue("name", "annotation-vm-name"))
			Expect(fields).To(HaveKeyWithValue("folder", "folder-annotation"))
			Expect(fields).To(HaveKeyWithValue("host", "annotation-host"))
			Expect(fields).To(HaveKeyWithValue("uuid", "annotation-uuid"))
			Expect(fields).NotTo(HaveKey("annotations"))
			if expected == "" {
				Expect(fields).NotTo(HaveKey("annotation"))
			} else {
				Expect(fields).To(HaveKeyWithValue("annotation", expected))
			}
		},
			Entry("reported annotation", sql.NullString{String: "Database VM notes", Valid: true}, "Database VM notes"),
			Entry("empty annotation", sql.NullString{Valid: true}, ""),
			Entry("NULL annotation", sql.NullString{}, ""),
			Entry("literal VM annotation", sql.NullString{String: "VM", Valid: true}, "VM"),
		)

		Context("Metadata", func() {
			BeforeEach(func() {
				_, err := db.Exec(`CREATE TABLE IF NOT EXISTS vm_metadata (
                    vm_id VARCHAR NOT NULL, key VARCHAR NOT NULL, value VARCHAR NOT NULL,
                    PRIMARY KEY (vm_id, key, value), FOREIGN KEY (vm_id) REFERENCES vinfo("VM ID"))`)
				Expect(err).NotTo(HaveOccurred())
				insertVM("vm-metadata", "metadata-vm", "poweredOn", "cluster-a", 4096)
			})

			It("filters by a metadata key and value from the same entry", func() {
				_, err := db.Exec(`INSERT INTO vm_metadata VALUES ('vm-metadata', 'Environment', 'Production'), ('vm-metadata', 'Environment', 'QA'), ('vm-metadata', 'Owner', 'Finance')`)
				Expect(err).NotTo(HaveOccurred())
				insertVM("vm-options", "options-vm", "poweredOn", "cluster-a", 4096)
				_, err = db.Exec(`INSERT INTO vm_metadata VALUES ('vm-options', 'Owner', 'Finance'), ('vm-options', 'Owner', 'Payments')`)
				Expect(err).NotTo(HaveOccurred())
				for expression, expected := range map[string]int{
					"metadata.key = 'Environment' and metadata.value = 'Production'": 1,
					"metadata.key = 'Environment' and metadata.value = 'Finance'":    0,
					"metadata.key = 'Environment' and metadata.value = 'QA'":         1,
					"metadata.value = 'Finance'":                                     2,
					"metadata.value like 'Prod'":                                     1,
					"metadata.key = 'Environment'":                                   1,
					"name = 'metadata-vm'":                                           1,
					"metadata.key = 'Missing' or name = 'db-server-1'":               1,
				} {
					vms, err := s.VM().List(ctx, store.ByFilter(expression))
					Expect(err).NotTo(HaveOccurred())
					Expect(vms).To(HaveLen(expected), expression)
					count, err := s.VM().Count(ctx, store.ByFilter(expression))
					Expect(err).NotTo(HaveOccurred())
					Expect(count).To(BeNumerically("==", expected), expression)
				}
				opts, err := s.VM().GetFilterOptions(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(opts.Metadata).To(Equal(map[string][]string{"Environment": {"Production", "QA"}, "Owner": {"Finance", "Payments"}}))
				group, err := s.Group().Create(ctx, models.Group{Name: "metadata-group", Filter: "metadata.key = 'Environment' and metadata.value = 'Production'"})
				Expect(err).NotTo(HaveOccurred())
				Expect(s.Group().RefreshMatches(ctx, group.ID)).To(Succeed())
				groups, err := s.Group().GetGroupsContainingVM(ctx, "vm-metadata")
				Expect(err).NotTo(HaveOccurred())
				Expect(groups).To(ContainElement(group.ID))
			})

			It("returns all metadata for each VM on a filtered page", func() {
				insertVM("vm-metadata-2", "metadata-vm-2", "poweredOn", "cluster-a", 4096)
				_, err := db.Exec(`
					INSERT INTO vm_metadata VALUES
						('vm-metadata', 'Owner', 'Bob'),
						('vm-metadata', 'Owner', 'Alice'),
						('vm-metadata', 'Environment', 'Production'),
						('vm-metadata-2', 'Owner', 'Alice')
				`)
				Expect(err).NotTo(HaveOccurred())

				filter := store.ByFilter("metadata.key = 'Owner' and metadata.value = 'Alice'")
				first, err := s.VM().List(ctx, filter, store.WithDefaultSort(), store.WithLimit(1))
				Expect(err).NotTo(HaveOccurred())
				Expect(first).To(HaveLen(1))
				Expect(first[0].ID).To(Equal("vm-metadata"))
				Expect(first[0].Metadata).To(Equal(map[string][]string{
					"Environment": {"Production"},
					"Owner":       {"Alice", "Bob"},
				}))

				second, err := s.VM().List(ctx, filter, store.WithDefaultSort(), store.WithLimit(1), store.WithOffset(1))
				Expect(err).NotTo(HaveOccurred())
				Expect(second).To(HaveLen(1))
				Expect(second[0].ID).To(Equal("vm-metadata-2"))
				Expect(second[0].Metadata).To(Equal(map[string][]string{"Owner": {"Alice"}}))

				count, err := s.VM().Count(ctx, filter)
				Expect(err).NotTo(HaveOccurred())
				Expect(count).To(Equal(2))
			})

			DescribeTable("serializes VM summary metadata in both APIs", func(id, expected string) {
				_, err := db.Exec(`
					INSERT INTO vm_metadata VALUES
						('vm-metadata', 'Environment', 'Production'),
						('vm-metadata', 'Environment', 'QA'),
						('vm-metadata', 'Owner', 'Finance')
				`)
				Expect(err).NotTo(HaveOccurred())

				vms, err := s.VM().List(ctx, nil, store.WithVMIDs([]string{id}))
				Expect(err).NotTo(HaveOccurred())
				Expect(vms).To(HaveLen(1))

				responses := []any{
					v2.NewVirtualMachineFromSummary(vms[0]),
					analyzerapi.NewVirtualMachineFromSummary(vms[0]),
				}

				for _, response := range responses {
					raw, err := json.Marshal(response)
					Expect(err).NotTo(HaveOccurred())

					var fields map[string]json.RawMessage
					Expect(json.Unmarshal(raw, &fields)).To(Succeed())
					Expect(fields).To(HaveKey("metadata"))
					Expect(fields["metadata"]).To(MatchJSON(expected))
				}
			},
				Entry("tagged VM", "vm-metadata", `{"Environment":["Production","QA"],"Owner":["Finance"]}`),
				Entry("untagged VM", "vm-003", `{}`),
			)

			It("returns metadata separately from labels", func() {
				_, err := db.Exec(`UPDATE vinfo SET labels = '["editable"]' WHERE "VM ID" = 'vm-metadata'; INSERT INTO vm_metadata VALUES ('vm-metadata', 'Environment', 'Production'), ('vm-metadata', 'Environment', 'Finance')`)
				Expect(err).NotTo(HaveOccurred())
				vm, err := s.VM().Get(ctx, "vm-metadata")
				Expect(err).NotTo(HaveOccurred())
				Expect(vm.Metadata).To(Equal(map[string][]string{"Environment": {"Finance", "Production"}}))
				Expect(vm.Labels).To(Equal([]string{"editable"}))
			})

			It("keeps metadata while editing labels and exclusions on a referenced VM", func() {
				_, err := db.Exec(`INSERT INTO vm_metadata VALUES ('vm-metadata', 'Owner', 'Finance')`)
				Expect(err).NotTo(HaveOccurred())
				insertDisk("vm-metadata", 1024)
				Expect(s.VM().UpdateLabels(ctx, "vm-metadata", []string{"editable"})).To(Succeed())
				Expect(s.VM().UpdateMigrationExcluded(ctx, "vm-metadata", true)).To(Succeed())
				vm, err := s.VM().Get(ctx, "vm-metadata")
				Expect(err).NotTo(HaveOccurred())
				Expect(vm.Metadata).To(Equal(map[string][]string{"Owner": {"Finance"}}))
				Expect(vm.Labels).To(Equal([]string{"editable"}))
				Expect(vm.MigrationExcluded).To(BeTrue())
			})

			It("returns an empty object when there are no metadata rows", func() {
				vm, err := s.VM().Get(ctx, "vm-metadata")
				Expect(err).NotTo(HaveOccurred())
				Expect(vm.Metadata).NotTo(BeNil())
				Expect(vm.Metadata).To(BeEmpty())
				opts, err := s.VM().GetFilterOptions(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(opts.Metadata).NotTo(BeNil())
				Expect(opts.Metadata).To(BeEmpty())
			})

			It("rejects null values and duplicate metadata rows", func() {
				_, err := db.Exec(`INSERT INTO vm_metadata VALUES ('vm-metadata', 'Owner', NULL)`)
				Expect(err).To(HaveOccurred())
				_, err = db.Exec(`INSERT INTO vm_metadata VALUES ('vm-metadata', 'Owner', 'Finance')`)
				Expect(err).NotTo(HaveOccurred())
				_, err = db.Exec(`INSERT INTO vm_metadata VALUES ('vm-metadata', 'Owner', 'Finance')`)
				Expect(err).To(HaveOccurred())
				vm, err := s.VM().Get(ctx, "vm-metadata")
				Expect(err).NotTo(HaveOccurred())
				Expect(vm.Metadata).To(Equal(map[string][]string{"Owner": {"Finance"}}))
			})
		})

		// Given a VM exists in the database
		// When we get it by ID
		// Then it should return full VM details
		It("should return full VM details by ID", func() {
			// Act
			vm, err := s.VM().Get(ctx, "vm-003")

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vm).NotTo(BeNil())
			Expect(vm.ID).To(Equal("vm-003"))
			Expect(vm.Name).To(Equal("db-server-1"))
			Expect(vm.PowerState).To(Equal("poweredOn"))
			Expect(vm.Cluster).To(Equal("production"))
			Expect(vm.MemoryMB).To(Equal(int32(16384)))
			Expect(vm.Firmware).To(Equal("efi"))
		})

		// Given a VM ID that does not exist
		// When we get it by ID
		// Then it should return ResourceNotFoundError
		It("should return ResourceNotFoundError for non-existent ID", func() {
			// Act
			_, err := s.VM().Get(ctx, "non-existent")

			// Assert
			Expect(err).To(HaveOccurred())
			Expect(srvErrors.IsResourceNotFoundError(err)).To(BeTrue())
		})

		// Given a VM with disks, NICs, and concerns
		// When we get it by ID
		// Then it should return correct disks, NICs, and issues
		It("should return correct disks, NICs, and issues from parser", func() {
			// Act - vm-003 has 2 disks, 2 NICs, and 2 concerns
			vm, err := s.VM().Get(ctx, "vm-003")

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.Disks).To(HaveLen(2))
			Expect(vm.DiskSize).To(Equal(int64(500 + 500)))
			Expect(vm.NICs).To(HaveLen(2))
			Expect(vm.Issues).To(HaveLen(2))
			Expect(vm.Issues[0].Label).To(Equal("High memory usage"))
			Expect(vm.Issues[1].Label).To(Equal("Outdated VMware Tools"))
		})

		// Given a VM with only warning concerns
		// When we get it by ID
		// Then it should have IsMigratable=true
		It("should set IsMigratable=true for VMs with only warning concerns", func() {
			// Act - vm-003 has only warning concerns
			vm, err := s.VM().Get(ctx, "vm-003")

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.IsMigratable).To(BeTrue(), "vm-003 should be migratable (only warning concerns)")
		})

		// Given a VM with critical concerns
		// When we get it by ID
		// Then it should have IsMigratable=false
		It("should set IsMigratable=false for VMs with critical concerns", func() {
			// Act - vm-007 has a critical concern (RDM disk detected)
			vm, err := s.VM().Get(ctx, "vm-007")

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.IsMigratable).To(BeFalse(), "vm-007 should not be migratable (has critical concern)")
		})

		// Given a VM with no concerns
		// When we get it by ID
		// Then it should have IsMigratable=true
		It("should set IsMigratable=true for VMs with no concerns", func() {
			// Act - vm-001 has no concerns
			vm, err := s.VM().Get(ctx, "vm-001")

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.IsMigratable).To(BeTrue(), "vm-001 should be migratable (no concerns)")
		})

		// Given a template VM
		// When we get it by ID
		// Then it should have IsTemplate=true
		It("should return IsTemplate=true for template VMs", func() {
			// Act - vm-010 is a template
			vm, err := s.VM().Get(ctx, "vm-010")

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.IsTemplate).To(BeTrue(), "vm-010 should be marked as template")
		})

		// Given a VM with an unknown category
		// When we get it by ID
		// Then the category should be normalized to "Other"
		It("should normalize unknown categories to 'Other'", func() {
			// Arrange - Insert a concern with an unknown category
			_, err := s.Querier().ExecContext(ctx, `
				INSERT INTO concerns ("VM_ID", "Concern_ID", "Label", "Category", "Assessment")
				VALUES ('vm-001', 'test.unknown', 'Unknown Category Test', 'UnknownCategory', 'This is a test')
			`)
			Expect(err).NotTo(HaveOccurred())

			// Act
			vm, err := s.VM().Get(ctx, "vm-001")

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.Issues).To(HaveLen(1))
			Expect(vm.Issues[0].Category).To(Equal("Other"), "Unknown category should be normalized to 'Other'")
			Expect(vm.Issues[0].Label).To(Equal("Unknown Category Test"))
		})

		// Given a VM with case-variant category names
		// When we get it by ID
		// Then categories should be normalized to proper case
		It("should normalize category case variants", func() {
			// Arrange - Insert concerns with different case variants
			_, err := s.Querier().ExecContext(ctx, `
				INSERT INTO concerns ("VM_ID", "Concern_ID", "Label", "Category", "Assessment")
				VALUES
					('vm-002', 'test.lowercase', 'Lowercase Test', 'critical', 'Test'),
					('vm-002', 'test.uppercase', 'Uppercase Test', 'WARNING', 'Test'),
					('vm-002', 'test.mixedcase', 'Mixed Test', 'InFoRmAtIoN', 'Test')
			`)
			Expect(err).NotTo(HaveOccurred())

			// Act
			vm, err := s.VM().Get(ctx, "vm-002")

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.Issues).To(HaveLen(3))

			// Find each issue and check its normalized category
			for _, issue := range vm.Issues {
				switch issue.ID {
				case "test.lowercase":
					Expect(issue.Category).To(Equal("Critical"))
				case "test.uppercase":
					Expect(issue.Category).To(Equal("Warning"))
				case "test.mixedcase":
					Expect(issue.Category).To(Equal("Information"))
				}
			}
		})

		// Given a VM with an inspection status error row
		// When we get it by ID
		// Then InspectionStatus should be populated with state and error
		It("should populate InspectionStatus from vm_inspection_status", func() {
			// Arrange
			_, err := s.Querier().ExecContext(ctx, `
				INSERT INTO vm_inspection_status ("VM ID", status, details, error)
				VALUES ('vm-001', 'error', 'VDDK connection failed', 'nbdkit-vddk-plugin: Unknown error')
			`)
			Expect(err).NotTo(HaveOccurred())

			// Act
			vm, err := s.VM().Get(ctx, "vm-001")

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.InspectionStatus.State).To(Equal(models.InspectionStateError))
			Expect(vm.InspectionStatus.Details).To(Equal("VDDK connection failed"))
			Expect(vm.InspectionStatus.Error).To(MatchError("nbdkit-vddk-plugin: Unknown error"))
		})

		// Given a VM with no inspection status row
		// When we get it by ID
		// Then InspectionStatus should default to not_started with no error
		It("should default InspectionStatus to not_started when no row exists", func() {
			// Act - vm-001 has no vm_inspection_status row
			vm, err := s.VM().Get(ctx, "vm-001")

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.InspectionStatus.State).To(Equal(models.InspectionStateNotStarted))
			Expect(vm.InspectionStatus.Details).To(BeEmpty())
			Expect(vm.InspectionStatus.Error).To(BeNil())
		})

		// Given a VM that belongs to a group
		// When we get it by ID
		// Then it should return the correct groups
		It("should return groups for a VM that belongs to groups", func() {
			// Arrange — insert two VMs; only vm-grp-1 is in cluster-x
			insertVM("vm-grp-1", "grouped-vm", "poweredOn", "cluster-x", 4096)
			insertVM("vm-grp-2", "other-vm", "poweredOn", "cluster-y", 2048)

			g, err := s.Group().Create(ctx, models.Group{
				Name:   "cluster-x-group",
				Filter: "cluster = 'cluster-x'",
			})
			Expect(err).NotTo(HaveOccurred())

			err = s.Group().RefreshMatches(ctx, g.ID)
			Expect(err).NotTo(HaveOccurred())

			// Act
			vm, err := s.VM().Get(ctx, "vm-grp-1")

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.Groups).To(ConsistOf("cluster-x-group"), "vm-grp-1 should appear in cluster-x-group")

			// vm-grp-2 is in a different cluster and must not appear in the group
			vm2, err := s.VM().Get(ctx, "vm-grp-2")
			Expect(err).NotTo(HaveOccurred())
			Expect(vm2.Groups).To(BeEmpty(), "vm-grp-2 should not belong to any group")
		})
	})

	Context("GetFolders", func() {
		// Given VMs with different folders
		// When we call GetFolders
		// Then it should return distinct folders ordered by name
		It("should return distinct folders ordered by name", func() {
			// Arrange
			insertVMWithFolder("vm-1", "vm1", "folder-1", "Production")
			insertVMWithFolder("vm-2", "vm2", "folder-2", "Development")
			insertVMWithFolder("vm-3", "vm3", "folder-1", "Production") // duplicate folder
			insertVMWithFolder("vm-4", "vm4", "folder-3", "Testing")

			// Act
			folders, err := s.VM().GetFolders(ctx)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(folders).To(HaveLen(3))
			Expect(folders[0].Name).To(Equal("Development"))
			Expect(folders[0].ID).To(Equal("folder-2"))
			Expect(folders[1].Name).To(Equal("Production"))
			Expect(folders[1].ID).To(Equal("folder-1"))
			Expect(folders[2].Name).To(Equal("Testing"))
			Expect(folders[2].ID).To(Equal("folder-3"))
		})

		// Given no VMs in the database
		// When we call GetFolders
		// Then it should return an empty list
		It("should return empty list when no VMs exist", func() {
			// Act
			folders, err := s.VM().GetFolders(ctx)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(folders).To(BeEmpty())
		})

		// Given VMs with empty folder values
		// When we call GetFolders
		// Then it should exclude empty folders
		It("should exclude VMs with empty folders", func() {
			// Arrange
			insertVMWithFolder("vm-1", "vm1", "folder-1", "Production")
			insertVMWithFolder("vm-2", "vm2", "", "") // empty folder

			// Act
			folders, err := s.VM().GetFolders(ctx)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(folders).To(HaveLen(1))
			Expect(folders[0].Name).To(Equal("Production"))
		})

		// Given VMs with only Folder ID set (no Folder name)
		// When we call GetFolders
		// Then it should return the folder with ID and empty name
		It("should handle VMs with only Folder ID", func() {
			// Arrange
			insertVMWithFolder("vm-1", "vm1", "folder-123", "")

			// Act
			folders, err := s.VM().GetFolders(ctx)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(folders).To(HaveLen(1))
			Expect(folders[0].ID).To(Equal("folder-123"))
			Expect(folders[0].Name).To(Equal(""))
		})
	})

	Context("Tags in List output", func() {
		BeforeEach(func() {
			insertVM("vm-1", "web-server", "poweredOn", "cluster-a", 4096)
			insertVM("vm-2", "db-server", "poweredOn", "cluster-a", 8192)
			insertVM("vm-3", "app-server", "poweredOff", "cluster-b", 16384)
		})

		It("should return empty groups when no groups match", func() {
			vms, err := s.VM().List(ctx, nil)

			Expect(err).NotTo(HaveOccurred())
			Expect(vms).To(HaveLen(3))
			for _, vm := range vms {
				Expect(vm.Groups).To(BeEmpty())
			}
		})

		It("should derive groups from group_matches", func() {
			g, err := s.Group().Create(ctx, models.Group{
				Name:   "cluster-a-group",
				Filter: "cluster = 'cluster-a'",
			})
			Expect(err).NotTo(HaveOccurred())

			err = s.Group().RefreshMatches(ctx, g.ID)
			Expect(err).NotTo(HaveOccurred())

			vms, err := s.VM().List(ctx, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(vms).To(HaveLen(3))

			groupsByID := make(map[string][]string)
			for _, vm := range vms {
				groupsByID[vm.ID] = vm.Groups
			}

			Expect(groupsByID["vm-1"]).To(ConsistOf("cluster-a-group"))
			Expect(groupsByID["vm-2"]).To(ConsistOf("cluster-a-group"))
			Expect(groupsByID["vm-3"]).To(BeEmpty())
		})

		It("should include VM in multiple groups", func() {
			g1, err := s.Group().Create(ctx, models.Group{
				Name:   "cluster-a-group",
				Filter: "cluster = 'cluster-a'",
			})
			Expect(err).NotTo(HaveOccurred())

			g2, err := s.Group().Create(ctx, models.Group{
				Name:   "all-group",
				Filter: "memory > 0",
			})
			Expect(err).NotTo(HaveOccurred())

			err = s.Group().RefreshMatches(ctx, g1.ID, g2.ID)
			Expect(err).NotTo(HaveOccurred())

			vms, err := s.VM().List(ctx, nil)
			Expect(err).NotTo(HaveOccurred())

			groupsByID := make(map[string][]string)
			for _, vm := range vms {
				groupsByID[vm.ID] = vm.Groups
			}

			Expect(groupsByID["vm-1"]).To(ConsistOf("cluster-a-group", "all-group"))
			Expect(groupsByID["vm-2"]).To(ConsistOf("cluster-a-group", "all-group"))
			Expect(groupsByID["vm-3"]).To(ConsistOf("all-group"))
		})

		It("should return groups when filter is applied", func() {
			g, err := s.Group().Create(ctx, models.Group{
				Name:   "cluster-a-group",
				Filter: "cluster = 'cluster-a'",
			})
			Expect(err).NotTo(HaveOccurred())

			err = s.Group().RefreshMatches(ctx, g.ID)
			Expect(err).NotTo(HaveOccurred())

			vms, err := s.VM().List(ctx, store.ByFilter("cluster = 'cluster-a'"))
			Expect(err).NotTo(HaveOccurred())
			Expect(vms).To(HaveLen(2))

			for _, vm := range vms {
				Expect(vm.Groups).To(ConsistOf("cluster-a-group"))
			}
		})
	})

	Context("Inspection concerns in List output", func() {
		Context("single inspection result", func() {
			BeforeEach(func() {
				insertVM("vm-insp", "insp-vm", "poweredOn", "cluster-a", 4096)
				concerns := []models.VmInspectionConcern{
					{Category: "disk", Label: "Disk", Msg: "ok"},
					{Category: "network", Label: "Net", Msg: "review"},
				}
				err := s.WithTx(ctx, func(txCtx context.Context) error {
					return s.Inspection().InsertResult(txCtx, "vm-insp", concerns)
				})
				Expect(err).NotTo(HaveOccurred())
			})

			It("should return the concern count for the latest inspection result", func() {
				vms, err := s.VM().List(ctx, nil, store.WithDefaultSort())
				Expect(err).NotTo(HaveOccurred())

				var insp *models.VirtualMachineSummary
				for i := range vms {
					if vms[i].ID == "vm-insp" {
						insp = &vms[i]
						break
					}
				}
				Expect(insp).NotTo(BeNil())
				Expect(insp.InspectionConcernCount).To(Equal(2))
			})
		})

		Context("multiple inspection results", func() {
			It("should use concerns only from the newest result by max inspection_id", func() {
				insertVM("vm-multi", "multi-vm", "poweredOn", "cluster-a", 4096)
				const oldID, newID = 1, 2
				_, err := s.Querier().ExecContext(ctx, `
					INSERT INTO vm_inspection_concerns ("VM ID", inspection_id, category, label, msg) VALUES
						('vm-multi', ?, 'stale', 'x', 'from-old'),
						('vm-multi', ?, 'fresh', 'y', 'from-new')
				`, oldID, newID)
				Expect(err).NotTo(HaveOccurred())

				vms, err := s.VM().List(ctx, nil, store.WithDefaultSort())
				Expect(err).NotTo(HaveOccurred())

				var vm *models.VirtualMachineSummary
				for i := range vms {
					if vms[i].ID == "vm-multi" {
						vm = &vms[i]
						break
					}
				}
				Expect(vm).NotTo(BeNil())
				Expect(vm.InspectionConcernCount).To(Equal(1))
			})
		})
	})

	It("keeps adapter inventory consistent in VM details and CSV exports", func() {
		insertVM("vm-network", "network-vm", "poweredOn", "cluster-a", 4096)
		_, err := s.Querier().ExecContext(ctx, `UPDATE vinfo SET "NICs"=2 WHERE "VM ID"='vm-network'`)
		Expect(err).NotTo(HaveOccurred())
		_, err = s.Querier().ExecContext(ctx, `INSERT INTO vnetwork
			("VM ID", "Mac Address", "Network", "Adapter", "Switch", "IPv4 Addresses", "IPv6 Addresses", "NIC label") VALUES
			('vm-network', 'aa:00:00:00:00:01', 'Production', 'Vmxnet3', 'vSwitch0', ['10.0.0.5'], ['2001:db8::5'], 'Network adapter 1'),
			('vm-network', 'aa:00:00:00:00:02', 'Backup', 'E1000', '', [], [], 'Network adapter 2')`)
		Expect(err).NotTo(HaveOccurred())
		vm, err := s.VM().Get(ctx, "vm-network")
		Expect(err).NotTo(HaveOccurred())
		Expect(vm.NICCount).To(Equal(int32(2)))
		detail := v2.NewVirtualMachineDetailFromModel(*vm)
		Expect(detail.NicCount).To(Equal(vm.NICCount))
		Expect(detail.Nics).To(HaveLen(2))
		Expect(*detail.Nics[0].Adapter).To(Equal("Vmxnet3"))
		Expect(*detail.Nics[0].Network).To(Equal("Production"))
		Expect(*detail.Nics[0].Mac).To(Equal("aa:00:00:00:00:01"))
		Expect(*detail.Nics[1].Adapter).To(Equal("E1000"))
		Expect(*detail.Nics[1].Network).To(Equal("Backup"))
		Expect(vm.NICs[0].IPv4Addresses).To(Equal([]string{"10.0.0.5"}))
		Expect(vm.NICs[0].IPv6Addresses).To(Equal([]string{"2001:db8::5"}))

		exportPath := filepath.Join(tmpDir, "network.csv")
		Expect(s.Export().CopyScope(ctx, "network", exportPath)).To(Succeed())
		data, err := os.ReadFile(exportPath)
		Expect(err).NotTo(HaveOccurred())
		records, err := csv.NewReader(strings.NewReader(string(data))).ReadAll()
		Expect(err).NotTo(HaveOccurred())
		Expect(records).To(HaveLen(3))
		row := map[string]string{}
		for i, column := range records[0] {
			row[column] = records[1][i]
		}
		Expect(row["nic_count"]).To(Equal("2"))
		Expect(row["adapter"]).To(Equal(*detail.Nics[0].Adapter))
		Expect(row["network"]).To(Equal(*detail.Nics[0].Network))
		Expect(row["mac_address"]).To(Equal(*detail.Nics[0].Mac))
		Expect(row["switch"]).To(Equal("vSwitch0"))
		Expect(row["ipv4_address"]).To(Equal("10.0.0.5"))
		Expect(row["ipv6_address"]).To(Equal("2001:db8::5"))
		vmsPath := filepath.Join(tmpDir, "vms.csv")
		Expect(s.Export().CopyScope(ctx, "vms", vmsPath)).To(Succeed())
		data, err = os.ReadFile(vmsPath)
		Expect(err).NotTo(HaveOccurred())
		records, err = csv.NewReader(strings.NewReader(string(data))).ReadAll()
		Expect(err).NotTo(HaveOccurred())
		Expect(records).To(HaveLen(2))
		row = map[string]string{}
		for i, column := range records[0] {
			row[column] = records[1][i]
		}
		Expect(row["nic_count"]).To(Equal("2"))
	})

	It("preserves a source NIC count without adapter details", func() {
		insertVM("vm-count", "count-vm", "poweredOn", "cluster-a", 4096)
		for _, count := range []int32{3, 0} {
			_, err := s.Querier().ExecContext(ctx, `UPDATE vinfo SET "NICs"=? WHERE "VM ID"='vm-count'`, count)
			Expect(err).NotTo(HaveOccurred())
			vm, err := s.VM().Get(ctx, "vm-count")
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.NICCount).To(Equal(count))
			Expect(vm.NICs).To(BeEmpty())
		}
	})

	It("returns zero for missing NIC counts in VM details and exports", func() {
		insertVM("vm-unknown", "unknown-vm", "poweredOn", "cluster-a", 4096)
		_, err := s.Querier().ExecContext(ctx, `UPDATE vinfo SET "NICs"=NULL WHERE "VM ID"='vm-unknown'`)
		Expect(err).NotTo(HaveOccurred())
		_, err = s.Querier().ExecContext(ctx, `INSERT INTO vnetwork ("VM ID", "Network") VALUES ('vm-unknown', 'Production')`)
		Expect(err).NotTo(HaveOccurred())
		vm, err := s.VM().Get(ctx, "vm-unknown")
		Expect(err).NotTo(HaveOccurred())
		Expect(vm.NICCount).To(BeZero())
		data, err := json.Marshal(v2.NewVirtualMachineDetailFromModel(*vm))
		Expect(err).NotTo(HaveOccurred())
		var detail map[string]json.RawMessage
		Expect(json.Unmarshal(data, &detail)).To(Succeed())
		Expect(string(detail["nicCount"])).To(Equal("0"))

		for _, scope := range []string{"vms", "network"} {
			exportPath := filepath.Join(tmpDir, scope+".csv")
			Expect(s.Export().CopyScope(ctx, scope, exportPath)).To(Succeed())
			data, err := os.ReadFile(exportPath)
			Expect(err).NotTo(HaveOccurred())
			records, err := csv.NewReader(strings.NewReader(string(data))).ReadAll()
			Expect(err).NotTo(HaveOccurred())
			Expect(records).To(HaveLen(2))
			Expect(records[0]).To(ContainElement("nic_count"))
			for i, column := range records[0] {
				if column == "nic_count" {
					Expect(records[1][i]).To(Equal("0"))
				}
			}
		}
	})

	It("should retain VLAN and address prefixes consistently in the store and CSV", func() {
		insertVM("vm-network", "Network Test", "poweredOn", "cluster1", 4096)
		_, err := s.Querier().ExecContext(ctx, `
				INSERT INTO vnetwork ("VM ID", "Network", "Mac Address", "NIC label", "Switch", "VLAN", "IPv4 Addresses", "IPv6 Addresses")
				VALUES ('vm-network', 'standard', '00:01', 'Network adapter 1', 'vSwitch0', '0', ['10.0.0.1/0', '10.0.0.2/25'], ['2001:db8::1/64', 'fe80::1/64']),
				       ('vm-network', 'distributed', '00:02', 'Network adapter 2', 'dvs-1', '10-20,30-40', NULL, NULL),
				       ('vm-network', 'unknown', '00:03', 'Network adapter 3', NULL, NULL, ['192.0.2.3'], ['2001:db8::3'])
			`)
		Expect(err).NotTo(HaveOccurred())
		vm, err := s.VM().Get(ctx, "vm-network")
		Expect(err).NotTo(HaveOccurred())
		Expect(vm.NICs).To(HaveLen(3))
		byMAC := make(map[string]models.NIC)
		for _, nic := range vm.NICs {
			byMAC[nic.MAC] = nic
		}
		Expect(byMAC["00:01"].VlanID).To(Equal("0"))
		Expect(byMAC["00:01"].IPv4Addresses).To(Equal([]string{"10.0.0.1/0", "10.0.0.2/25"}))
		Expect(byMAC["00:01"].IPv6Addresses).To(Equal([]string{"2001:db8::1/64", "fe80::1/64"}))
		Expect(byMAC["00:02"].VlanID).To(Equal("10-20,30-40"))
		Expect(byMAC["00:03"].VlanID).To(BeEmpty())
		Expect(byMAC["00:03"].IPv4Addresses).To(Equal([]string{"192.0.2.3"}))
		Expect(byMAC["00:03"].IPv6Addresses).To(Equal([]string{"2001:db8::3"}))

		for _, expression := range []string{
			"net.ipv4 contains '10.0.0.2'",
			"net.ipv4 contains '10.0.0.2/25'",
			"net.ipv4 contains '192.0.2.3'",
			"net.ipv6 contains '2001:db8::1'",
			"net.ipv6 contains '2001:db8::1/64'",
			"net.ipv6 contains '2001:db8::3'",
		} {
			filter := store.ByFilter(expression)
			Expect(filter).NotTo(BeNil())
			count, err := s.VM().Count(ctx, filter)
			Expect(err).NotTo(HaveOccurred())
			Expect(count).To(Equal(1))
		}
		for _, expression := range []string{
			"net.ipv4 contains '10.0.0.20'",
			"net.ipv4 contains '10.0.0.2/99'",
		} {
			filter := store.ByFilter(expression)
			Expect(filter).NotTo(BeNil())
			count, err := s.VM().Count(ctx, filter)
			Expect(err).NotTo(HaveOccurred())
			Expect(count).To(BeZero())
		}

		path := filepath.Join(tmpDir, "networks.csv")
		Expect(s.Export().CopyScope(ctx, "network", path)).To(Succeed())
		file, err := os.Open(path)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = file.Close() }()
		records, err := csv.NewReader(file).ReadAll()
		Expect(err).NotTo(HaveOccurred())
		Expect(records).To(HaveLen(4))
		columns := make(map[string]int)
		for i, name := range records[0] {
			columns[name] = i
		}
		Expect(columns).To(HaveKey("vlan_id"))
		Expect(columns).To(HaveKey("ipv4_address"))
		Expect(columns).To(HaveKey("ipv6_address"))
		Expect(columns).NotTo(HaveKey("ipv4_cidr"))
		Expect(columns).NotTo(HaveKey("ipv6_cidr"))
		for i, record := range records[1:] {
			nic := byMAC[record[columns["mac_address"]]]
			Expect(record[columns["nic_index"]]).To(Equal([]string{"0", "1", "2"}[i]))
			Expect(record[columns["vlan_id"]]).To(Equal(nic.VlanID))
			Expect(record[columns["ipv4_address"]]).To(Equal(map[string]string{"00:01": "10.0.0.1/0,10.0.0.2/25", "00:03": "192.0.2.3"}[nic.MAC]))
			Expect(record[columns["ipv6_address"]]).To(Equal(map[string]string{"00:01": "2001:db8::1/64,fe80::1/64", "00:03": "2001:db8::3"}[nic.MAC]))
		}
	})

	Context("NIC IP addresses", func() {
		BeforeEach(func() {
			_, err := s.Querier().ExecContext(ctx, `
				INSERT INTO vinfo ("VM ID", "VM", "Powerstate", "Cluster", "Memory", "Template")
				VALUES ('vm-ips', 'IP Test VM', 'poweredOn', 'cluster1', 4096, false)
			`)
			Expect(err).NotTo(HaveOccurred())

			_, err = s.Querier().ExecContext(ctx, `
				INSERT INTO vnetwork ("VM ID", "Network", "Mac Address", "IPv4 Addresses", "IPv6 Addresses")
				VALUES ('vm-ips', 'VM Network', '00:50:56:aa:bb:cc', ['10.0.0.5'], ['fe80::1'])
			`)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return IPv4 and IPv6 addresses on each NIC", func() {
			vm, err := s.VM().Get(ctx, "vm-ips")

			Expect(err).NotTo(HaveOccurred())
			Expect(vm.NICs).To(HaveLen(1))
			Expect(vm.NICs[0].IPv4Addresses).To(Equal([]string{"10.0.0.5"}))
			Expect(vm.NICs[0].IPv6Addresses).To(Equal([]string{"fe80::1"}))
		})

		It("should return empty arrays for NICs with no IP", func() {
			_, err := s.Querier().ExecContext(ctx, `
				INSERT INTO vnetwork ("VM ID", "Network", "Mac Address")
				VALUES ('vm-ips', 'Management', '00:50:56:ff:ff:ff')
			`)
			Expect(err).NotTo(HaveOccurred())

			vm, err := s.VM().Get(ctx, "vm-ips")

			Expect(err).NotTo(HaveOccurred())
			Expect(vm.NICs).To(HaveLen(2))
			noIpNic := vm.NICs[1]
			Expect(noIpNic.IPv4Addresses).To(Equal([]string{}))
			Expect(noIpNic.IPv6Addresses).To(Equal([]string{}))
		})
	})

	Context("ListForComparison", func() {
		BeforeEach(func() {
			err := test.InsertVMs(ctx, db)
			Expect(err).NotTo(HaveOccurred())
		})

		// Given VMs in the database
		// When we call ListForComparison
		// Then it should return all VMs with non-empty IDs
		It("should return all VMs with non-empty VM IDs", func() {
			rows, err := s.VM().ListForComparison(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(rows).ToNot(BeEmpty())
			for _, r := range rows {
				Expect(r.VMID).ToNot(BeEmpty())
			}
		})

		// Given vm-007 has a Critical concern ("RDM disk detected") in the fixture
		// When we call ListForComparison
		// Then vm-007 should have Migratable=false and vm-001 (no concerns) should have Migratable=true
		It("should mark vm-007 (Critical concern) as non-migratable and vm-001 (no concerns) as migratable", func() {
			rows, err := s.VM().ListForComparison(ctx)
			Expect(err).ToNot(HaveOccurred())

			vmMap := make(map[string]bool)
			for _, r := range rows {
				vmMap[r.VMID] = r.Migratable
			}

			Expect(vmMap).To(HaveKey("vm-007"), "vm-007 should be present in the result")
			Expect(vmMap["vm-007"]).To(BeFalse(), "vm-007 should not be migratable (has Critical concern)")

			Expect(vmMap).To(HaveKey("vm-001"), "vm-001 should be present in the result")
			Expect(vmMap["vm-001"]).To(BeTrue(), "vm-001 should be migratable (no concerns)")
		})

		// Given vm-001 is marked as migration_excluded
		// When we call ListForComparison
		// Then vm-001 must not appear in the result
		It("should exclude VMs whose migration_excluded flag is true", func() {
			Expect(s.VM().UpdateMigrationExcluded(ctx, "vm-001", true)).To(Succeed())

			rows, err := s.VM().ListForComparison(ctx)
			Expect(err).ToNot(HaveOccurred())

			ids := make([]string, 0, len(rows))
			for _, r := range rows {
				ids = append(ids, r.VMID)
			}
			Expect(ids).NotTo(ContainElement("vm-001"))
		})
	})

	Context("CountDistinctClusters", func() {
		// Given no VMs in the database
		// When we call CountDistinctClusters
		// Then it should return zero
		It("should return zero when the database is empty", func() {
			count, err := s.VM().CountDistinctClusters(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(count).To(Equal(0))
		})

		// Given VMs across production, staging, and development clusters
		// When we call CountDistinctClusters
		// Then it should return 3
		It("should return 3 for the standard fixture (production, staging, development)", func() {
			err := test.InsertVMs(ctx, db)
			Expect(err).NotTo(HaveOccurred())

			count, err := s.VM().CountDistinctClusters(ctx)
			Expect(err).ToNot(HaveOccurred())
			// Fixture VMs span: production (vm-001..004), staging (vm-005..007), development (vm-008..010)
			Expect(count).To(Equal(3))
		})
	})

	Context("FaultToleranceEnabled predicate", func() {
		// Helper to insert VM with FT State
		insertVMWithFTState := func(id, name, ftState string) {
			_, err := s.Querier().ExecContext(ctx, `
				INSERT INTO vinfo ("VM ID", "VM", "Powerstate", "Cluster", "Memory", "Template", "FT State")
				VALUES (?, ?, 'poweredOn', 'cluster-test', 4096, false, ?)
			`, id, name, ftState)
			Expect(err).NotTo(HaveOccurred())
		}

		BeforeEach(func() {
			// Agent only writes two FT State values
			insertVMWithFTState("vm-enabled", "VM with FT enabled", "enabled")
			insertVMWithFTState("vm-notconfigured", "VM with FT not configured", "notConfigured")
		})

		// Given a VM with FT State = 'enabled'
		// When we query the VM
		// Then FaultToleranceEnabled should be true
		It("should return true for FT State 'enabled'", func() {
			vm, err := s.VM().Get(ctx, "vm-enabled")
			Expect(err).NotTo(HaveOccurred())
			Expect(vm).NotTo(BeNil())
			Expect(vm.FaultToleranceEnabled).To(BeTrue())
		})

		// Given a VM with FT State = 'notConfigured'
		// When we query the VM
		// Then FaultToleranceEnabled should be false
		It("should return false for FT State 'notConfigured'", func() {
			vm, err := s.VM().Get(ctx, "vm-notconfigured")
			Expect(err).NotTo(HaveOccurred())
			Expect(vm).NotTo(BeNil())
			Expect(vm.FaultToleranceEnabled).To(BeFalse())
		})
	})
})
