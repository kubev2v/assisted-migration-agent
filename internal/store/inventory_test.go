package store_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"time"

	sq "github.com/Masterminds/squirrel"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"

	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
	"github.com/kubev2v/assisted-migration-agent/test"
)

var _ = Describe("InventoryStore", func() {
	var (
		ctx    context.Context
		s      *store.Store
		pool   *store.Pool
		tmpDir string
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		tmpDir, err = os.MkdirTemp("", "inventory-store-test-*")
		Expect(err).NotTo(HaveOccurred())
		pool = store.NewPool(5 * time.Minute)
		collDB, dbErr := pool.NewDatabase("coll", filepath.Join(tmpDir, "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(dbErr).NotTo(HaveOccurred())
		Expect(collDB.Migrate(ctx, func(mCtx context.Context, sqlDB *sql.DB) error {
			st, stErr := collDB.Store()
			if stErr != nil {
				return stErr
			}
			if pErr := duckdb_parser.New(st.Querier(), test.NewMockValidator()).Init(); pErr != nil {
				return pErr
			}
			return migrations.RunCollection(mCtx, sqlDB, "collection")
		})).To(Succeed())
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
			Expect(s.Inventory().SaveSubset(ctx, []byte(`{"vcenter_id":"vc-one"}`), "")).To(Succeed())
			Expect(s.Inventory().SaveSubset(ctx, []byte(`{"vcenter_id":"vc-two"}`), "")).To(Succeed())
		})

		It("deletes only the matching inventory", func() {
			Expect(s.Inventory().Delete(ctx, sq.Eq{"id": "vc-one"})).To(Succeed())

			var ids []string
			rows, err := s.Querier().QueryContext(ctx, `SELECT id FROM inventory`)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(rows.Close)
			for rows.Next() {
				var id string
				Expect(rows.Scan(&id)).To(Succeed())
				ids = append(ids, id)
			}
			Expect(rows.Err()).NotTo(HaveOccurred())
			Expect(ids).To(ConsistOf("vc-two"))
		})

		It("deletes all inventories when no filter is provided", func() {
			Expect(s.Inventory().Delete(ctx, nil)).To(Succeed())

			var count int
			err := s.Querier().QueryRowContext(ctx, `SELECT count(*) FROM inventory`).Scan(&count)
			Expect(err).NotTo(HaveOccurred())
			Expect(count).To(BeZero())
		})
	})

	Context("DeleteVCenterInfra", func() {
		BeforeEach(func() {
			_, err := s.Querier().ExecContext(ctx, `
				INSERT INTO vhost ("Object ID", "Host", "VI SDK UUID") VALUES
					('host-one', 'esx-one', 'vc-one'),
					('host-two', 'esx-two', 'vc-two'),
					('host-unknown', 'esx-unknown', NULL);
				INSERT INTO vnic ("Host ID") VALUES ('host-one'), ('host-two'), ('host-unknown');
				INSERT INTO vhba ("Host ID") VALUES ('host-one'), ('host-two'), ('host-unknown');
				INSERT INTO vhostscsi ("Host ID") VALUES ('host-one'), ('host-two'), ('host-unknown');
				INSERT INTO physical_nic_connections ("Host ID") VALUES ('host-one'), ('host-two'), ('host-unknown');
				INSERT INTO host_network_policies ("Host ID") VALUES ('host-one'), ('host-two'), ('host-unknown');
				INSERT INTO vport ("Host", "VI SDK UUID") VALUES
					('esx-one', 'vc-one'), ('esx-two', 'vc-two'), ('esx-unknown', NULL);
				INSERT INTO dvswitch ("Name", "VI SDK UUID") VALUES
					('switch-one', 'vc-one'), ('switch-two', 'vc-two'), ('switch-unknown', NULL);
				INSERT INTO dvport ("Switch", "VI SDK UUID") VALUES
					('switch-one', 'vc-one'), ('switch-two', 'vc-two'), ('switch-unknown', NULL);
				INSERT INTO vdatastore ("Object ID", "Name", "VI SDK UUID") VALUES
					('ds-one', 'shared-name', 'vc-one'),
					('ds-two', 'shared-name', 'vc-two'),
					('ds-unknown', 'shared-name', NULL);
				INSERT INTO vcluster ("Object ID", "Name", "VI SDK UUID") VALUES
					('cluster-one', 'shared-name', 'vc-one'),
					('cluster-two', 'shared-name', 'vc-two'),
					('cluster-unknown', 'shared-name', NULL);
				INSERT INTO about ("InstanceUuid") VALUES ('vc-one'), ('vc-two'), (NULL);
				INSERT INTO vinfo ("VM ID", "VI SDK UUID") VALUES ('vm-one', 'vc-one');
				INSERT INTO vnetwork ("VM ID") VALUES ('vm-one');
			`)
			Expect(err).NotTo(HaveOccurred())
			Expect(s.Inventory().SaveSubset(ctx, []byte(`{"vcenter_id":"vc-one"}`), "file")).To(Succeed())
		})

		It("deletes only owned infrastructure including resources without VMs", func() {
			Expect(s.Inventory().DeleteVCenterInfra(ctx, "vc-one")).To(Succeed())

			for _, target := range []struct {
				table    string
				column   string
				retained []string
			}{
				{table: "vhost", column: `"Object ID"`, retained: []string{"host-two", "host-unknown"}},
				{table: "vnic", column: `"Host ID"`, retained: []string{"host-two", "host-unknown"}},
				{table: "vhba", column: `"Host ID"`, retained: []string{"host-two", "host-unknown"}},
				{table: "vhostscsi", column: `"Host ID"`, retained: []string{"host-two", "host-unknown"}},
				{table: "physical_nic_connections", column: `"Host ID"`, retained: []string{"host-two", "host-unknown"}},
				{table: "host_network_policies", column: `"Host ID"`, retained: []string{"host-two", "host-unknown"}},
				{table: "vport", column: `"Host"`, retained: []string{"esx-two", "esx-unknown"}},
				{table: "dvswitch", column: `"Name"`, retained: []string{"switch-two", "switch-unknown"}},
				{table: "dvport", column: `"Switch"`, retained: []string{"switch-two", "switch-unknown"}},
				{table: "vdatastore", column: `"Object ID"`, retained: []string{"ds-two", "ds-unknown"}},
				{table: "vcluster", column: `"Object ID"`, retained: []string{"cluster-two", "cluster-unknown"}},
			} {
				rows, err := s.Querier().QueryContext(ctx, "SELECT "+target.column+" FROM "+target.table)
				Expect(err).NotTo(HaveOccurred(), target.table)
				var ids []string
				for rows.Next() {
					var id string
					Expect(rows.Scan(&id)).To(Succeed())
					ids = append(ids, id)
				}
				Expect(rows.Err()).NotTo(HaveOccurred())
				Expect(rows.Close()).To(Succeed())
				Expect(ids).To(ConsistOf(target.retained), target.table)
			}

			var count int
			Expect(s.Querier().QueryRowContext(ctx, `SELECT count(*) FROM about WHERE "InstanceUuid" = 'vc-two' OR "InstanceUuid" IS NULL`).Scan(&count)).To(Succeed())
			Expect(count).To(Equal(2))
			Expect(s.Querier().QueryRowContext(ctx, `SELECT count(*) FROM about`).Scan(&count)).To(Succeed())
			Expect(count).To(Equal(2))
			Expect(s.Querier().QueryRowContext(ctx, `SELECT count(*) FROM vinfo`).Scan(&count)).To(Succeed())
			Expect(count).To(Equal(1))
			Expect(s.Querier().QueryRowContext(ctx, `SELECT count(*) FROM vnetwork`).Scan(&count)).To(Succeed())
			Expect(count).To(Equal(1))
			_, err := s.Inventory().GetByID(ctx, "vc-one")
			Expect(err).NotTo(HaveOccurred())
		})

		It("is safe to retry and ignores unknown vCenters", func() {
			Expect(s.Inventory().DeleteVCenterInfra(ctx, "vc-one")).To(Succeed())
			Expect(s.Inventory().DeleteVCenterInfra(ctx, "vc-one")).To(Succeed())
			Expect(s.Inventory().DeleteVCenterInfra(ctx, "missing")).To(Succeed())

			var count int
			Expect(s.Querier().QueryRowContext(ctx, `SELECT count(*) FROM vhost`).Scan(&count)).To(Succeed())
			Expect(count).To(Equal(2))
		})

		It("participates in the caller's transaction", func() {
			rollback := errors.New("rollback inventory deletion")
			err := s.WithTx(ctx, func(txCtx context.Context) error {
				if err := s.Inventory().DeleteVCenterInfra(txCtx, "vc-one"); err != nil {
					return err
				}
				return rollback
			})
			Expect(err).To(MatchError(rollback))

			for _, table := range []string{
				"vhost", "vnic", "vhba", "vhostscsi", "physical_nic_connections", "host_network_policies",
				"vport", "dvswitch", "dvport", "vdatastore", "vcluster", "about",
			} {
				var count int
				Expect(s.Querier().QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count)).To(Succeed())
				Expect(count).To(Equal(3), table)
			}
		})
	})

	Context("Save", func() {
		// Given inventory data with a vCenter ID
		// When we save the main inventory
		// Then its database ID should be the vCenter ID
		It("should store the vCenter ID as the main inventory ID", func() {
			// Arrange
			data := []byte(`{
				"vcenter_id": "vc-main",
				"vcenter_version": "8.0.3",
				"vcenter": {
					"vms": {"total": 2},
					"infra": {"totalHosts": 1}
				},
				"clusters": {}
			}`)

			// Act
			err := s.Inventory().Save(ctx, data)
			Expect(err).NotTo(HaveOccurred())

			// Assert
			var id string
			err = s.Querier().QueryRowContext(ctx, `SELECT id FROM inventory WHERE is_subset = false`).Scan(&id)
			Expect(err).NotTo(HaveOccurred())
			Expect(id).To(Equal("vc-main"))
		})

		// Given valid inventory data
		// When we save the inventory
		// Then it should save successfully without error
		It("should save inventory successfully", func() {
			// Arrange
			data := []byte(`{"vms": [{"name": "vm1"}]}`)

			// Act
			err := s.Inventory().Save(ctx, data)

			// Assert
			Expect(err).NotTo(HaveOccurred())
		})

		// Given existing inventory in the store
		// When we save new inventory data
		// Then it should update the existing record (upsert)
		It("should update inventory on second save (upsert)", func() {
			// Arrange
			data1 := []byte(`{"vms": [{"name": "vm1"}]}`)
			err := s.Inventory().Save(ctx, data1)
			Expect(err).NotTo(HaveOccurred())

			// Act
			data2 := []byte(`{"vms": [{"name": "vm1"}, {"name": "vm2"}]}`)
			err = s.Inventory().Save(ctx, data2)
			Expect(err).NotTo(HaveOccurred())

			// Assert
			retrieved, err := s.Inventory().Get(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(retrieved.Data).To(Equal(data2))
		})
	})

	Context("SaveSubset", func() {
		// Given inventory data with a vCenter ID
		// When we save a subset inventory
		// Then its database ID should be the vCenter ID
		It("stores the subset filename and vCenter ID", func() {
			// Arrange
			data := []byte(`{
				"vcenter_id": "vc-subset",
				"vcenter_version": "8.0.2",
				"vcenter": {
					"vms": {"total": 3},
					"infra": {"totalHosts": 2}
				},
				"clusters": {}
			}`)

			// Act
			err := s.Inventory().SaveSubset(ctx, data, "inventory.xlsx")
			Expect(err).NotTo(HaveOccurred())

			// Assert
			var id, filename string
			err = s.Querier().QueryRowContext(ctx, `SELECT id, filename FROM inventory WHERE is_subset = true`).Scan(&id, &filename)
			Expect(err).NotTo(HaveOccurred())
			Expect(id).To(Equal("vc-subset"))
			Expect(filename).To(Equal("inventory.xlsx"))
		})
	})

	Context("Get", func() {
		// Given an empty inventory store
		// When we try to get the inventory
		// Then it should return ResourceNotFoundError
		It("should return ResourceNotFoundError when no inventory exists", func() {
			// Act
			_, err := s.Inventory().Get(ctx)

			// Assert
			Expect(srvErrors.IsResourceNotFoundError(err)).To(BeTrue())
		})

		// Given saved inventory in the store
		// When we retrieve the inventory
		// Then it should return the saved data
		It("should retrieve saved inventory", func() {
			// Arrange
			data := []byte(`{"vms": [{"name": "vm1"}]}`)
			err := s.Inventory().Save(ctx, data)
			Expect(err).NotTo(HaveOccurred())

			// Act
			retrieved, err := s.Inventory().Get(ctx)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(retrieved.Data).To(Equal(data))
		})

		// Given saved inventory in the store
		// When we retrieve the inventory
		// Then it should have timestamps set by the database
		It("should have timestamps set by database", func() {
			// Arrange
			data := []byte(`{"vms": []}`)
			err := s.Inventory().Save(ctx, data)
			Expect(err).NotTo(HaveOccurred())

			// Act
			retrieved, err := s.Inventory().Get(ctx)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(retrieved.CreatedAt).NotTo(BeZero())
			Expect(retrieved.UpdatedAt).NotTo(BeZero())
		})
	})
})
