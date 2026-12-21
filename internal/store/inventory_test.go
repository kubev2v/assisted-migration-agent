package store_test

import (
	"context"
	"database/sql"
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
