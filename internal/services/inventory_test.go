package services_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"uuid"

	api "github.com/kubev2v/migration-planner/api/v1alpha1"
	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	"github.com/kubev2v/assisted-migration-agent/pkg/converters"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
)

var _ = Describe("InventoryService", func() {
	var (
		ctx    context.Context
		pool   *store.Pool
		tmpDir string
		st     *store.Store
		srv    *services.InventoryService
	)

	BeforeEach(func() {
		ctx = context.Background()

		var err error
		tmpDir, err = os.MkdirTemp("", "inventory-test-*")
		Expect(err).NotTo(HaveOccurred())
		extension := os.Getenv("DUCKDB_TEST_EXTENSION")
		if extension != "" {
			Expect(os.Symlink(extension, filepath.Join(tmpDir, "sqlite_scanner.duckdb_extension"))).To(Succeed())
		}

		pool = store.NewPool(5 * time.Minute)
		database, err := pool.NewDatabase("test", filepath.Join(tmpDir, "test.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())

		st, err = database.Store()
		Expect(err).NotTo(HaveOccurred())
		Expect(duckdb_parser.New(st.Querier(), nil).Init()).To(Succeed())
		Expect(database.Migrate(ctx, func(ctx context.Context, db *sql.DB) error {
			return migrations.RunCollection(ctx, db, "test")
		})).To(Succeed())

		srv = services.NewInventoryService(st)
	})

	AfterEach(func() {
		if pool != nil {
			pool.Close()
		}
		if tmpDir != "" {
			_ = os.RemoveAll(tmpDir)
		}
	})

	DescribeTable("preserves host storage through cached and group inventory",
		func(lunUUID string) {
			// These are the normalized records produced by live and RVTools ingestion.
			_, err := st.Querier().ExecContext(ctx, `INSERT INTO vinfo ("VM ID", "VM", "VI SDK UUID", "Host", "Cluster", "Template", "Powerstate") VALUES
('vm-1', 'vm1', 'vc-1', 'esxi1', 'cluster1', false, 'poweredOn'),
('vm-2', 'vm2', 'vc-1', 'esxi2', 'cluster2', false, 'poweredOn');
INSERT INTO vcluster ("Object ID", "Name") VALUES ('domain-c1', 'cluster1'), ('domain-c2', 'cluster2');
INSERT INTO vhost ("Object ID", "Host", "Cluster") VALUES ('host-1', 'esxi1', 'cluster1'), ('host-2', 'esxi2', 'cluster2');
INSERT INTO vhba ("Host ID", "Device", "HBA Key", "Protocol", "Node WWN", "Port WWN") VALUES
('host-1', 'vmhba1', 'hba-1', 'FibreChannel', '000123', '000456'),
('host-2', 'vmhba1', 'hba-1', 'iSCSI', NULL, NULL);
INSERT INTO vhostscsi ("Host ID", "Canonical Name", "SCSI Disk Key", "HBA Device", "LUN UUID") VALUES
('host-1', 'naa.shared', 'lun-1', 'vmhba1', ?),
('host-2', 'naa.shared', 'lun-1', 'vmhba9', NULL);`, lunUUID)
			Expect(err).NotTo(HaveOccurred())
			parser := duckdb_parser.New(st.Querier(), nil)
			inv, err := parser.BuildInventory(ctx, nil)
			Expect(err).NotTo(HaveOccurred())
			raw, err := json.Marshal(converters.ToAPI(inv))
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Inventory().Save(ctx, raw)).To(Succeed())
			cached, err := srv.GetInventory(ctx)
			Expect(err).NotTo(HaveOccurred())
			var response api.Inventory
			Expect(json.Unmarshal(cached.Data, &response)).To(Succeed())

			assertHosts := func(hosts []api.Host, expectedIDs ...string) {
				Expect(hosts).To(HaveLen(len(expectedIDs)))
				ids := make([]string, 0, len(hosts))
				for _, host := range hosts {
					Expect(host.Id).NotTo(BeNil())
					ids = append(ids, *host.Id)
					data, err := json.Marshal(host)
					Expect(err).NotTo(HaveOccurred())
					var fields map[string]json.RawMessage
					Expect(json.Unmarshal(data, &fields)).To(Succeed())
					Expect(fields).To(HaveKey("storageAdapters"))
					Expect(fields).To(HaveKey("storageLuns"))
					if *host.Id == "host-1" {
						Expect(string(fields["storageAdapters"])).To(MatchJSON(`[{"device":"vmhba1","key":"hba-1","protocol":"FibreChannel","nodeWwn":"000123","portWwn":"000456"}]`))
						wantLun := `[{"canonicalName":"naa.shared","key":"lun-1","adapterDevices":["vmhba1"]}]`
						if lunUUID != "" {
							wantLun = `[{"canonicalName":"naa.shared","key":"lun-1","lunUuid":"000lun-uuid","adapterDevices":["vmhba1"]}]`
						}
						Expect(string(fields["storageLuns"])).To(MatchJSON(wantLun))
					} else {
						Expect(string(fields["storageAdapters"])).To(MatchJSON(`[{"device":"vmhba1","key":"hba-1","protocol":"iSCSI"}]`))
						Expect(string(fields["storageLuns"])).To(MatchJSON(`[{"canonicalName":"naa.shared","key":"lun-1","adapterDevices":["vmhba9"]}]`))
					}
				}
				Expect(ids).To(ConsistOf(expectedIDs))
			}
			Expect(response.Vcenter).NotTo(BeNil())
			Expect(response.Vcenter.Infra.Hosts).NotTo(BeNil())
			assertHosts(*response.Vcenter.Infra.Hosts, "host-1", "host-2")
			for name, cluster := range response.Clusters {
				Expect(cluster.Infra.Hosts).NotTo(BeNil())
				if name == "domain-c1" {
					assertHosts(*cluster.Infra.Hosts, "host-1")
				} else {
					assertHosts(*cluster.Infra.Hosts, "host-2")
				}
			}

			groups := services.NewGroupService(st, parser)
			created, err := groups.Create(ctx, models.Group{Name: "first-cluster", Filter: "cluster = 'cluster1'"})
			Expect(err).NotTo(HaveOccurred())
			stored, err := groups.Get(ctx, created.ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(stored.Inventory).NotTo(BeNil())
			groupInventory := converters.ToAPI(stored.Inventory)
			// Group host membership is unchanged: the vCenter view still includes all hosts.
			assertHosts(*groupInventory.Vcenter.Infra.Hosts, "host-1", "host-2")
			for name, cluster := range groupInventory.Clusters {
				if name == "domain-c1" {
					assertHosts(*cluster.Infra.Hosts, "host-1")
				} else {
					assertHosts(*cluster.Infra.Hosts, "host-2")
				}
			}
		},
		Entry("live facts without a host LUN UUID", ""),
		Entry("RVTools facts with a host LUN UUID", "000lun-uuid"),
	)

	Context("GetInventory", func() {
		// Given no inventory has been collected
		// When we request the inventory
		// Then it should return a not-found error
		It("should return not found when no inventory exists", func() {
			// Act
			inv, err := srv.GetInventory(ctx)

			// Assert
			Expect(err).To(HaveOccurred())
			Expect(srvErrors.IsResourceNotFoundError(err)).To(BeTrue())
			Expect(inv).To(BeNil())
		})

		// Given inventory data has been inserted via raw SQL
		// When we request the inventory through the service
		// Then it should return the stored inventory data
		It("should return inventory after raw SQL insert", func() {
			// Arrange
			inventoryJSON := `{"vcenter_id":"vc-123","clusters":{},"vcenter":{"infra":{"hosts":[{"id":"host-1","vendor":"vendor","model":"model"}]}}}`
			_, err := st.Querier().ExecContext(ctx,
				`INSERT INTO inventory (id, data) VALUES (1, ?)`, []byte(inventoryJSON))
			Expect(err).NotTo(HaveOccurred())

			// Act
			inv, err := srv.GetInventory(ctx)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(inv).NotTo(BeNil())
			Expect(string(inv.Data)).To(Equal(inventoryJSON))
			Expect(inv.CreatedAt).NotTo(BeZero())
			Expect(inv.UpdatedAt).NotTo(BeZero())
		})

		// Given inventory data was saved through the store
		// When we request the inventory through the service
		// Then it should return the same data
		It("should return inventory saved through store", func() {
			// Arrange
			data := []byte(`{"vcenter_id":"vc-456"}`)
			Expect(st.Inventory().Save(ctx, data)).To(Succeed())

			// Act
			inv, err := srv.GetInventory(ctx)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(inv).NotTo(BeNil())
			Expect(string(inv.Data)).To(Equal(`{"vcenter_id":"vc-456"}`))
		})
	})

	Context("DeleteVCenterInventory", func() {
		vcenterOne := uuid.MustParse("aaaaaaaa-1111-1111-1111-111111111111")
		vcenterTwo := uuid.MustParse("22222222-2222-2222-2222-222222222222")

		BeforeEach(func() {
			Expect(st.Inventory().SaveSubset(ctx, []byte(fmt.Sprintf(`{"vcenter_id":%q}`, vcenterOne)), "")).To(Succeed())
			Expect(st.Inventory().SaveSubset(ctx, []byte(fmt.Sprintf(`{"vcenter_id":%q}`, vcenterTwo)), "")).To(Succeed())

			_, err := st.Querier().ExecContext(ctx, fmt.Sprintf(`
				INSERT INTO vinfo ("VM ID", "VM", "VI SDK UUID") VALUES
					('vm-one', 'first', '%s'),
					('vm-two', 'second', '%s')
			`, vcenterOne, vcenterTwo))
			Expect(err).NotTo(HaveOccurred())
		})

		It("deletes only the specified vCenter inventory and its VMs", func() {
			Expect(srv.DeleteVCenterInventory(ctx, vcenterOne)).To(Succeed())

			_, err := st.Inventory().GetByID(ctx, vcenterOne.String())
			Expect(srvErrors.IsResourceNotFoundError(err)).To(BeTrue())
			_, err = st.Inventory().GetByID(ctx, vcenterTwo.String())
			Expect(err).NotTo(HaveOccurred())

			var vmID string
			err = st.Querier().QueryRowContext(ctx, `SELECT "VM ID" FROM vinfo`).Scan(&vmID)
			Expect(err).NotTo(HaveOccurred())
			Expect(vmID).To(Equal("vm-two"))
		})

		It("removes idle infrastructure before rebuilding the inventory", func() {
			for _, source := range []struct {
				id     uuid.UUID
				suffix string
			}{
				{id: vcenterOne, suffix: "one"},
				{id: vcenterTwo, suffix: "two"},
			} {
				_, err := st.Querier().ExecContext(ctx, fmt.Sprintf(`
					INSERT INTO vhost ("Object ID", "Host", "VI SDK UUID")
					VALUES ('host-%[2]s', 'esx-%[2]s', '%[1]s');
					INSERT INTO vdatastore ("Object ID", "Name", "VI SDK UUID")
					VALUES ('ds-%[2]s', 'datastore-%[2]s', '%[1]s');
					INSERT INTO vcluster ("Object ID", "Name", "VI SDK UUID")
					VALUES ('cluster-%[2]s', 'cluster-%[2]s', '%[1]s');
					INSERT INTO about ("InstanceUuid") VALUES ('%[1]s');
				`, source.id, source.suffix))
				Expect(err).NotTo(HaveOccurred())
			}

			Expect(srv.DeleteVCenterInventory(ctx, vcenterOne)).To(Succeed())

			for _, table := range []string{"vhost", "vdatastore", "vcluster"} {
				var owner string
				err := st.Querier().QueryRowContext(ctx, `SELECT "VI SDK UUID" FROM `+table).Scan(&owner)
				Expect(err).NotTo(HaveOccurred(), table)
				Expect(owner).To(Equal(vcenterTwo.String()), table)

				var count int
				Expect(st.Querier().QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&count)).To(Succeed())
				Expect(count).To(Equal(1), table)
			}

			var owner string
			Expect(st.Querier().QueryRowContext(ctx, `SELECT "InstanceUuid" FROM about`).Scan(&owner)).To(Succeed())
			Expect(owner).To(Equal(vcenterTwo.String()))

			stored, err := srv.GetInventory(ctx)
			Expect(err).NotTo(HaveOccurred())
			var rebuilt api.Inventory
			Expect(json.Unmarshal(stored.Data, &rebuilt)).To(Succeed())
			Expect(rebuilt.Vcenter).NotTo(BeNil())
			Expect(rebuilt.Vcenter.Infra.Hosts).NotTo(BeNil())
			Expect(*rebuilt.Vcenter.Infra.Hosts).To(HaveLen(1))
			Expect((*rebuilt.Vcenter.Infra.Hosts)[0].Id).To(HaveValue(Equal("host-two")))
		})

		It("rolls back infrastructure cleanup when a later infrastructure delete fails", func() {
			_, err := st.Querier().ExecContext(ctx, fmt.Sprintf(`
				INSERT INTO vhost ("Object ID", "Host", "VI SDK UUID")
				VALUES ('host-one', 'esx-one', '%s');
				INSERT INTO vnic ("Host ID") VALUES ('host-one');
				DROP TABLE dvswitch;
			`, vcenterOne))
			Expect(err).NotTo(HaveOccurred())

			err = srv.DeleteVCenterInventory(ctx, vcenterOne)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("dvswitch"))

			for _, table := range []string{"vhost", "vnic"} {
				var count int
				Expect(st.Querier().QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&count)).To(Succeed())
				Expect(count).To(Equal(1), table)
			}
			_, err = st.Inventory().GetByID(ctx, vcenterOne.String())
			Expect(err).NotTo(HaveOccurred())
		})

		It("removes only the selected vCenter's hosts and storage topology", func() {
			for _, source := range []struct{ id, name string }{
				{vcenterOne.String(), "removed"},
				{vcenterTwo.String(), "retained"},
			} {
				_, err := st.Querier().ExecContext(ctx, `INSERT INTO vhost ("Object ID", "Host", "VI SDK UUID") VALUES ('host-1', ?, ?)`, source.name, source.id)
				Expect(err).NotTo(HaveOccurred())
				_, err = st.Querier().ExecContext(ctx, `INSERT INTO vhostmultipath ("VI SDK UUID", "Host ID", "LUN ID", "Policy", "Paths Reported") VALUES (?, 'host-1', 'lun-1', ?, true)`, source.id, source.name+"-policy")
				Expect(err).NotTo(HaveOccurred())
				_, err = st.Querier().ExecContext(ctx, `INSERT INTO vhostpath ("VI SDK UUID", "Host ID", "LUN ID", "Path ID", "Path Source", "Path Key") VALUES (?, 'host-1', 'lun-1', 'path-1', 'vsphereMultipathInfo', ?)`, source.id, source.name+"-path")
				Expect(err).NotTo(HaveOccurred())
				_, err = st.Querier().ExecContext(ctx, `INSERT INTO vhostnvme ("VI SDK UUID", "Host ID", "Interface Key") VALUES (?, 'host-1', ?)`, source.id, source.name+"-nvme")
				Expect(err).NotTo(HaveOccurred())
			}

			Expect(srv.DeleteVCenterInventory(ctx, vcenterOne)).To(Succeed())

			for _, table := range []string{"vhostmultipath", "vhostpath", "vhostnvme"} {
				var count int
				var source string
				query := `SELECT COUNT(*), COALESCE(MIN("VI SDK UUID"), '') FROM ` + table
				Expect(st.Querier().QueryRowContext(ctx, query).Scan(&count, &source)).To(Succeed())
				Expect(count).To(Equal(1), table)
				Expect(source).To(Equal(vcenterTwo.String()), table)
			}

			var hostSources []any
			err := st.Querier().QueryRowContext(ctx, `SELECT list("VI SDK UUID") FROM vhost`).Scan(&hostSources)
			Expect(err).NotTo(HaveOccurred())
			Expect(hostSources).To(ConsistOf(vcenterTwo.String()))

			rebuilt, err := srv.GetInventory(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(rebuilt.Data)).To(ContainSubstring("retained-policy"))
			Expect(string(rebuilt.Data)).To(ContainSubstring("retained-path"))
			Expect(string(rebuilt.Data)).To(ContainSubstring("retained-nvme"))
			Expect(string(rebuilt.Data)).NotTo(ContainSubstring("removed-policy"))
			Expect(string(rebuilt.Data)).NotTo(ContainSubstring("removed-path"))
			Expect(string(rebuilt.Data)).NotTo(ContainSubstring("removed-nvme"))
		})

		It("rebuilds the main inventory from the remaining VMs", func() {
			Expect(srv.DeleteVCenterInventory(ctx, vcenterOne)).To(Succeed())

			stored, err := srv.GetAggregatedInventory(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(stored.Vcenters).To(Equal(map[string]*string{vcenterTwo.String(): nil}))

			var rebuilt api.Inventory
			Expect(json.Unmarshal(stored.Data, &rebuilt)).To(Succeed())
			Expect(rebuilt.VcenterId).To(Equal("aggregated"))
			Expect(rebuilt.VcenterVersion).NotTo(BeNil())
			Expect(*rebuilt.VcenterVersion).To(Equal("aggregated"))
			Expect(rebuilt.Vcenter).NotTo(BeNil())
			Expect(rebuilt.Vcenter.Vms.Total).To(Equal(1))
		})

		It("refreshes group matches and inventories", func() {
			groupSvc := services.NewGroupService(st, duckdb_parser.New(st.Querier(), nil))

			removedGroup, err := groupSvc.Create(ctx, models.Group{
				Name:   "removed-vms",
				Filter: "name = 'first'",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(removedGroup.Inventory).NotTo(BeNil())

			retainedGroup, err := groupSvc.Create(ctx, models.Group{
				Name:   "retained-vms",
				Filter: "name = 'second'",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(retainedGroup.Inventory).NotTo(BeNil())

			Expect(srv.DeleteVCenterInventory(ctx, vcenterOne)).To(Succeed())

			removedGroup, err = groupSvc.Get(ctx, removedGroup.ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(removedGroup.Inventory).To(BeNil())

			retainedGroup, err = groupSvc.Get(ctx, retainedGroup.ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(retainedGroup.Inventory).NotTo(BeNil())
			Expect(retainedGroup.Inventory.VCenter.VMs.Total).To(Equal(1))

			groups, _, err := groupSvc.List(ctx, services.GroupListParams{})
			Expect(err).NotTo(HaveOccurred())
			counts := make(map[string]int)
			for _, group := range groups {
				counts[group.ID.String()] = group.VmCount
			}
			Expect(counts[removedGroup.ID.String()]).To(BeZero())
			Expect(counts[retainedGroup.ID.String()]).To(Equal(1))
		})

		It("returns not found without deleting VMs for a missing inventory", func() {
			original := []byte(`{"vcenter_id":"aggregated","vcenter":{"vms":{"total":2}}}`)
			Expect(st.Inventory().Save(ctx, original)).To(Succeed())

			groupSvc := services.NewGroupService(st, duckdb_parser.New(st.Querier(), nil))
			group, err := groupSvc.Create(ctx, models.Group{
				Name:   "retained-vms",
				Filter: "name = 'second'",
			})
			Expect(err).NotTo(HaveOccurred())

			err = srv.DeleteVCenterInventory(ctx, uuid.MustParse("33333333-3333-3333-3333-333333333333"))
			Expect(srvErrors.IsResourceNotFoundError(err)).To(BeTrue())

			var count int
			err = st.Querier().QueryRowContext(ctx, `SELECT count(*) FROM vinfo`).Scan(&count)
			Expect(err).NotTo(HaveOccurred())
			Expect(count).To(Equal(2))

			stored, err := srv.GetInventory(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(stored.Data).To(Equal(original))

			unchanged, err := groupSvc.Get(ctx, group.ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(unchanged.Inventory).To(Equal(group.Inventory))
			groups, _, err := groupSvc.List(ctx, services.GroupListParams{})
			Expect(err).NotTo(HaveOccurred())
			Expect(groups).To(HaveLen(1))
			Expect(groups[0].VmCount).To(Equal(1))
		})

		It("deletes a VM with related disk data", func() {
			_, err := st.Querier().ExecContext(ctx, `
				INSERT INTO vdisk ("VM ID", "Capacity MiB") VALUES ('vm-one', 1024)
			`)
			Expect(err).NotTo(HaveOccurred())

			Expect(srv.DeleteVCenterInventory(ctx, vcenterOne)).To(Succeed())

			var count int
			err = st.Querier().QueryRowContext(ctx, `SELECT count(*) FROM vdisk WHERE "VM ID" = 'vm-one'`).Scan(&count)
			Expect(err).NotTo(HaveOccurred())
			Expect(count).To(BeZero())
		})
	})
})
