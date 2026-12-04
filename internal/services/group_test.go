package services_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/kubev2v/migration-planner/pkg/inventory"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"

	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	"github.com/kubev2v/assisted-migration-agent/pkg/converters"
	"github.com/kubev2v/assisted-migration-agent/test"
)

// mockInventoryBuilder is a mock implementation of InventoryBuilder for testing
type mockInventoryBuilder struct{}

func (m *mockInventoryBuilder) BuildInventory(ctx context.Context, vmIDs []string) (*inventory.Inventory, error) {
	if len(vmIDs) == 0 {
		return nil, nil
	}
	// Return a simple mock inventory
	return &inventory.Inventory{
		VCenterID:      "test-vcenter",
		VCenterVersion: "7.0.0",
	}, nil
}

var _ = Describe("GroupService", func() {
	var (
		ctx      context.Context
		pool     *store.Pool
		tmpDir   string
		database *store.Database
		st       *store.Store
		srv      *services.GroupService
	)

	BeforeEach(func() {
		ctx = context.Background()

		var err error
		tmpDir, err = os.MkdirTemp("", "group-test-*")
		Expect(err).NotTo(HaveOccurred())

		pool = store.NewPool(5 * time.Minute)
		database, err = pool.NewDatabase("test", filepath.Join(tmpDir, "test.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())

		st, err = database.Store()
		Expect(err).NotTo(HaveOccurred())
		Expect(duckdb_parser.New(st.Querier(), nil).Init()).To(Succeed())
		Expect(database.Migrate(ctx, func(ctx context.Context, db *sql.DB) error {
			return migrations.RunCollection(ctx, db, "test")
		})).To(Succeed())

		srv = services.NewGroupService(st, &mockInventoryBuilder{})
	})

	AfterEach(func() {
		if pool != nil {
			pool.Close()
		}
		if tmpDir != "" {
			_ = os.RemoveAll(tmpDir)
		}
	})

	Context("Create", func() {
		// Given a valid group definition
		// When we create the group through the service
		// Then it should persist the group and return it with a generated ID
		It("should create a group and return it with generated ID", func() {
			// Arrange
			group := models.Group{
				Name:        "production-vms",
				Filter:      "cluster = 'production'",
				Description: "All production VMs",
			}

			// Act
			created, err := srv.Create(ctx, group)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(created).NotTo(BeNil())
			Expect(created.ID).NotTo(BeEmpty())
			Expect(created.Name).To(Equal("production-vms"))
			Expect(created.Filter).To(Equal("cluster = 'production'"))
			Expect(created.Description).To(Equal("All production VMs"))
			Expect(created.CreatedAt).NotTo(BeZero())
			Expect(created.UpdatedAt).NotTo(BeZero())
		})

		// Given a group with the same name already exists
		// When we try to create another group with the same name
		// Then it should return a DuplicateResourceError
		It("should return duplicate error for existing name", func() {
			// Arrange
			group := models.Group{Name: "unique-group", Filter: "name = 'a'"}
			_, err := srv.Create(ctx, group)
			Expect(err).NotTo(HaveOccurred())

			// Act
			_, err = srv.Create(ctx, group)

			// Assert
			Expect(err).To(HaveOccurred())
			Expect(srvErrors.IsDuplicateResourceError(err)).To(BeTrue())
		})

		// Given a group was created through the service
		// When we read it back from the database using raw SQL
		// Then the database row should match the created group
		It("should persist data readable by raw SQL", func() {
			// Arrange
			group := models.Group{
				Name:        "sql-check",
				Filter:      "memory >= 8GB",
				Description: "Verify raw SQL",
			}

			// Act
			created, err := srv.Create(ctx, group)
			Expect(err).NotTo(HaveOccurred())

			// Assert
			var name, filter, description string
			err = st.Querier().QueryRowContext(ctx,
				"SELECT name, filter, description FROM groups WHERE id = ?",
				created.ID).Scan(&name, &filter, &description)
			Expect(err).NotTo(HaveOccurred())
			Expect(name).To(Equal("sql-check"))
			Expect(filter).To(Equal("memory >= 8GB"))
			Expect(description).To(Equal("Verify raw SQL"))
		})
	})

	Context("Get", func() {
		// Given a group was inserted via raw SQL
		// When we retrieve it through the service
		// Then it should return the group with all fields
		It("should return a group inserted via raw SQL", func() {
			// Arrange
			testID := uuid.New()
			_, err := st.Querier().ExecContext(ctx,
				`INSERT INTO groups (id, name, filter, description) VALUES (?, 'raw-group', 'name = ''test''', 'inserted via SQL')`, testID)
			Expect(err).NotTo(HaveOccurred())

			// Act
			group, err := srv.Get(ctx, testID)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(group).NotTo(BeNil())
			Expect(group.ID).To(Equal(testID))
			Expect(group.Name).To(Equal("raw-group"))
			Expect(group.Filter).To(Equal("name = 'test'"))
			Expect(group.Description).To(Equal("inserted via SQL"))
		})

		// Given no group exists with the requested ID
		// When we retrieve it through the service
		// Then it should return a ResourceNotFoundError
		It("should return not found for non-existent group", func() {
			// Act
			group, err := srv.Get(ctx, uuid.New())

			// Assert
			Expect(err).To(HaveOccurred())
			Expect(srvErrors.IsResourceNotFoundError(err)).To(BeTrue())
			Expect(group).To(BeNil())
		})
	})

	Context("List", func() {
		BeforeEach(func() {
			for _, g := range []models.Group{
				{Name: "alpha", Filter: "name = 'a'", Description: "first"},
				{Name: "beta", Filter: "name = 'b'", Description: "second"},
				{Name: "gamma", Filter: "name = 'c'", Description: "third"},
			} {
				_, err := srv.Create(ctx, g)
				Expect(err).NotTo(HaveOccurred())
			}
		})

		// Given 3 groups exist in the database
		// When we list without filters
		// Then it should return all groups with the correct total
		It("should return all groups with total count", func() {
			// Act
			groups, total, err := srv.List(ctx, services.GroupListParams{})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(total).To(Equal(3))
			Expect(groups).To(HaveLen(3))
		})

		// Given 3 groups exist in the database
		// When we list with limit 2
		// Then it should return 2 groups but total should still be 3
		It("should apply pagination", func() {
			// Arrange
			params := services.GroupListParams{Limit: 2, Offset: 0}

			// Act
			groups, total, err := srv.List(ctx, params)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(total).To(Equal(3))
			Expect(groups).To(HaveLen(2))
		})

		// Given 3 groups exist with names alpha, beta, gamma
		// When we list filtered by name "beta"
		// Then it should return only the beta group
		It("should filter by exact name", func() {
			// Arrange
			params := services.GroupListParams{ByName: "beta"}

			// Act
			groups, total, err := srv.List(ctx, params)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(total).To(Equal(1))
			Expect(groups).To(HaveLen(1))
			Expect(groups[0].Name).To(Equal("beta"))
		})

		// Given groups named "test-vm", "test-db", "prod-vm"
		// When we list filtered by name "vm"
		// Then it should return "test-vm" and "prod-vm" (LIKE matches substring)
		It("should match groups containing the search term", func() {
			// Arrange
			for _, g := range []models.Group{
				{Name: "test-vm", Filter: "name = 'a'"},
				{Name: "test-db", Filter: "name = 'b'"},
				{Name: "prod-vm", Filter: "name = 'c'"},
			} {
				_, err := srv.Create(ctx, g)
				Expect(err).NotTo(HaveOccurred())
			}

			params := services.GroupListParams{ByName: "vm"}

			// Act
			groups, total, err := srv.List(ctx, params)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(total).To(Equal(2))
			Expect(groups).To(HaveLen(2))
			names := []string{groups[0].Name, groups[1].Name}
			Expect(names).To(ContainElements("test-vm", "prod-vm"))
		})

		// Given 3 groups exist in the database
		// When we list filtered by a name that doesn't match any group
		// Then it should return an empty list with total 0
		It("should return empty for non-matching name filter", func() {
			// Arrange
			params := services.GroupListParams{ByName: "nonexistent"}

			// Act
			groups, total, err := srv.List(ctx, params)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(total).To(Equal(0))
			Expect(groups).To(BeEmpty())
		})
	})

	Context("Update", func() {
		// Given a group exists in the database
		// When we update its name through the service
		// Then the returned group should have the new name
		It("should update group fields", func() {
			// Arrange
			created, err := srv.Create(ctx, models.Group{
				Name: "original", Filter: "name = 'old'", Description: "old desc",
			})
			Expect(err).NotTo(HaveOccurred())

			updated := *created
			updated.Name = "renamed"
			updated.Description = "new desc"

			// Act
			result, err := srv.Update(ctx, created.ID, updated)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Name).To(Equal("renamed"))
			Expect(result.Description).To(Equal("new desc"))
			Expect(result.Filter).To(Equal("name = 'old'"))
			Expect(result.UpdatedAt.After(created.UpdatedAt) || result.UpdatedAt.Equal(created.UpdatedAt)).To(BeTrue())
		})

		// Given a group exists and we update it through the service
		// When we read the row back using raw SQL
		// Then the database should reflect the update
		It("should persist update readable by raw SQL", func() {
			// Arrange
			created, err := srv.Create(ctx, models.Group{
				Name: "before", Filter: "name = 'x'",
			})
			Expect(err).NotTo(HaveOccurred())

			updated := *created
			updated.Name = "after"

			// Act
			_, err = srv.Update(ctx, created.ID, updated)
			Expect(err).NotTo(HaveOccurred())

			// Assert
			var name string
			err = st.Querier().QueryRowContext(ctx, "SELECT name FROM groups WHERE id = ?", created.ID).Scan(&name)
			Expect(err).NotTo(HaveOccurred())
			Expect(name).To(Equal("after"))
		})

		// Given two groups exist with different names
		// When we update one to have the same name as the other
		// Then it should return a DuplicateResourceError
		It("should return duplicate error on name conflict", func() {
			// Arrange
			_, err := srv.Create(ctx, models.Group{Name: "taken", Filter: "name = 'a'"})
			Expect(err).NotTo(HaveOccurred())
			second, err := srv.Create(ctx, models.Group{Name: "free", Filter: "name = 'b'"})
			Expect(err).NotTo(HaveOccurred())

			conflict := *second
			conflict.Name = "taken"

			// Act
			_, err = srv.Update(ctx, second.ID, conflict)

			// Assert
			Expect(err).To(HaveOccurred())
			Expect(srvErrors.IsDuplicateResourceError(err)).To(BeTrue())
		})

		// Given no group exists with the requested ID
		// When we try to update it
		// Then it should return a ResourceNotFoundError
		It("should return not found for non-existent group", func() {
			// Act
			_, err := srv.Update(ctx, uuid.New(), models.Group{Name: "x", Filter: "name = 'x'"})

			// Assert
			Expect(err).To(HaveOccurred())
			Expect(srvErrors.IsResourceNotFoundError(err)).To(BeTrue())
		})
	})

	Context("Delete", func() {
		// Given a group exists in the database
		// When we delete it through the service
		// Then it should be removed from the database
		It("should delete an existing group", func() {
			// Arrange
			created, err := srv.Create(ctx, models.Group{Name: "doomed", Filter: "name = 'x'"})
			Expect(err).NotTo(HaveOccurred())

			// Act
			err = srv.Delete(ctx, created.ID)

			// Assert
			Expect(err).NotTo(HaveOccurred())

			var count int
			err = st.Querier().QueryRowContext(ctx, "SELECT COUNT(*) FROM groups WHERE id = ?", created.ID).Scan(&count)
			Expect(err).NotTo(HaveOccurred())
			Expect(count).To(Equal(0))
		})

		// Given no group exists with the requested ID
		// When we try to delete it
		// Then it should return a ResourceNotFoundError
		It("should return not found for non-existent group", func() {
			// Act
			err := srv.Delete(ctx, uuid.New())

			// Assert
			Expect(err).To(HaveOccurred())
			Expect(srvErrors.IsResourceNotFoundError(err)).To(BeTrue())
		})
	})

	Context("ListVirtualMachines", func() {
		BeforeEach(func() {
			Expect(database.Migrate(ctx, test.InsertVMs)).To(Succeed())
		})

		// Given a group with filter "cluster = 'production'" and VMs in production
		// When we list the group's virtual machines
		// Then it should return only VMs matching the filter
		It("should return VMs matching the group filter", func() {
			// Arrange
			created, err := srv.Create(ctx, models.Group{
				Name: "prod-vms", Filter: "cluster = 'production'",
			})
			Expect(err).NotTo(HaveOccurred())

			// Act
			vms, total, err := srv.ListVirtualMachines(ctx, created.ID, services.GroupGetParams{})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(total).To(Equal(4))
			Expect(vms).To(HaveLen(4))
			for _, vm := range vms {
				Expect(vm.Cluster).To(Equal("production"))
			}
		})

		// Given a group with filter and pagination params
		// When we list the group's virtual machines with limit 2
		// Then it should return 2 VMs but total should reflect all matches
		It("should apply pagination to group VMs", func() {
			// Arrange
			created, err := srv.Create(ctx, models.Group{
				Name: "paged", Filter: "cluster = 'production'",
			})
			Expect(err).NotTo(HaveOccurred())

			params := services.GroupGetParams{Limit: 2, Offset: 0}

			// Act
			vms, total, err := srv.ListVirtualMachines(ctx, created.ID, params)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(total).To(Equal(4))
			Expect(vms).To(HaveLen(2))
		})

		// Given a group with a filter and sort params
		// When we list the group's virtual machines sorted by name ascending
		// Then the results should be in alphabetical order
		It("should sort group VMs", func() {
			// Arrange
			created, err := srv.Create(ctx, models.Group{
				Name: "sorted", Filter: "cluster = 'production'",
			})
			Expect(err).NotTo(HaveOccurred())

			params := services.GroupGetParams{
				Sort: []services.SortField{{Field: "name", Desc: false}},
			}

			// Act
			vms, _, err := srv.ListVirtualMachines(ctx, created.ID, params)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(len(vms)).To(BeNumerically(">", 1))
			for i := 1; i < len(vms); i++ {
				Expect(vms[i].Name >= vms[i-1].Name).To(BeTrue(),
					"expected %s >= %s", vms[i].Name, vms[i-1].Name)
			}
		})

		// Given a group with a filter that matches no VMs
		// When we list the group's virtual machines
		// Then it should return an empty list with total 0
		It("should return empty list when filter matches no VMs", func() {
			// Arrange
			created, err := srv.Create(ctx, models.Group{
				Name: "empty", Filter: "cluster = 'nonexistent'",
			})
			Expect(err).NotTo(HaveOccurred())

			// Act
			vms, total, err := srv.ListVirtualMachines(ctx, created.ID, services.GroupGetParams{})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(total).To(Equal(0))
			Expect(vms).To(BeEmpty())
		})

		// Given no group exists with the requested ID
		// When we try to list its virtual machines
		// Then it should return a ResourceNotFoundError
		It("should return not found for non-existent group", func() {
			// Act
			vms, total, err := srv.ListVirtualMachines(ctx, uuid.New(), services.GroupGetParams{})

			// Assert
			Expect(err).To(HaveOccurred())
			Expect(srvErrors.IsResourceNotFoundError(err)).To(BeTrue())
			Expect(vms).To(BeEmpty())
			Expect(total).To(Equal(0))
		})
	})

	Context("ListAppliances", func() {
		BeforeEach(func() {
			Expect(database.Migrate(ctx, test.InsertVMs)).To(Succeed())

			_, err := st.Querier().ExecContext(ctx, `
				INSERT INTO appliance_rule_results (
					vm_id, vm_name, rule_id, rule_name, rule_vendor, rule_category, rule_kind,
					rule_min_matched, rule_confidence, rule_osv_verdict, result,
					computed_confidence, matched_conditions, total_conditions
				)
				VALUES
					('vm-001', 'web-server-1', 1, 'DataSync', 'AWS', 'backup', 1, 1, 3, 1, 1, 3, 1, 1),
					('vm-002', 'web-server-2', 1, 'DataSync', 'AWS', 'backup', 1, 1, 3, 1, 1, 3, 1, 1),
					('vm-005', 'app-server-1', 2, 'BIG-IP', 'F5', 'load_balancer', 1, 1, 3, 1, 1, 3, 1, 1)
			`)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return appliances running on the group's VMs", func() {
			// Arrange
			created, err := srv.Create(ctx, models.Group{
				Name: "prod-appliances", Filter: "cluster = 'production'",
			})
			Expect(err).NotTo(HaveOccurred())

			// Act
			appliances, _, err := srv.ListAppliances(ctx, created.ID, services.ApplianceListParams{})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(appliances).To(HaveLen(1))
			Expect(appliances[0].Name).To(Equal("DataSync"))
			Expect(appliances[0].VirtualMachines).To(HaveLen(2))
			Expect(appliances[0].VirtualMachines[0].ID).To(Equal("vm-001"))
			Expect(appliances[0].VirtualMachines[0].Name).To(Equal("web-server-1"))
			Expect(appliances[0].VirtualMachines[0].Confidence).To(Equal(models.ConfidenceHighLevel))
			Expect(appliances[0].VirtualMachines[1].ID).To(Equal("vm-002"))
			Expect(appliances[0].VirtualMachines[1].Name).To(Equal("web-server-2"))
		})

		It("should return appliance metadata and the matching VM", func() {
			// Arrange
			created, err := srv.Create(ctx, models.Group{
				Name: "staging-appliances", Filter: "cluster = 'staging'",
			})
			Expect(err).NotTo(HaveOccurred())

			// Act
			appliances, _, err := srv.ListAppliances(ctx, created.ID, services.ApplianceListParams{})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(appliances).To(HaveLen(1))
			Expect(appliances[0].Name).To(Equal("BIG-IP"))
			Expect(appliances[0].Vendor).To(Equal("F5"))
			Expect(appliances[0].Category).To(Equal("load_balancer"))
			Expect(appliances[0].RuleID).To(Equal(int64(2)))
			Expect(appliances[0].Confidence).To(Equal(models.ConfidenceHighLevel))
			Expect(appliances[0].VirtualMachines).To(HaveLen(1))
			Expect(appliances[0].VirtualMachines[0].ID).To(Equal("vm-005"))
			Expect(appliances[0].VirtualMachines[0].Name).To(Equal("app-server-1"))
		})

		It("should return all appliances across the group's VMs", func() {
			// Arrange
			created, err := srv.Create(ctx, models.Group{
				Name: "all-appliances", Filter: "memory > 0",
			})
			Expect(err).NotTo(HaveOccurred())

			// Act
			appliances, _, err := srv.ListAppliances(ctx, created.ID, services.ApplianceListParams{})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(appliances).To(HaveLen(2))
			Expect(appliances[0].Name).To(Equal("BIG-IP"))
			Expect(appliances[1].Name).To(Equal("DataSync"))
		})

		It("should sort the group's appliances and report the total", func() {
			// Arrange
			created, err := srv.Create(ctx, models.Group{
				Name: "sorted-appliances", Filter: "memory > 0",
			})
			Expect(err).NotTo(HaveOccurred())

			// Act: the appliance with more VMs first
			appliances, total, err := srv.ListAppliances(ctx, created.ID, services.ApplianceListParams{
				Sort: []services.SortField{{Field: "vmCount", Desc: true}},
			})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(total).To(Equal(2))
			Expect(appliances).To(HaveLen(2))
			Expect(appliances[0].Name).To(Equal("DataSync"))
			Expect(appliances[0].VirtualMachines).To(HaveLen(2))
			Expect(appliances[1].Name).To(Equal("BIG-IP"))
		})

		It("should return empty list when the group matches no VMs", func() {
			// Arrange
			created, err := srv.Create(ctx, models.Group{
				Name: "no-vms-appliances", Filter: "cluster = 'nonexistent'",
			})
			Expect(err).NotTo(HaveOccurred())

			// Act
			appliances, _, err := srv.ListAppliances(ctx, created.ID, services.ApplianceListParams{})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(appliances).To(BeEmpty())
		})

		It("should return empty list when the group has no appliances", func() {
			// Arrange
			created, err := srv.Create(ctx, models.Group{
				Name: "dev-appliances", Filter: "cluster = 'development'",
			})
			Expect(err).NotTo(HaveOccurred())

			// Act
			appliances, _, err := srv.ListAppliances(ctx, created.ID, services.ApplianceListParams{})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(appliances).To(BeEmpty())
		})

		It("should return not found for non-existent group", func() {
			// Act
			appliances, _, err := srv.ListAppliances(ctx, uuid.New(), services.ApplianceListParams{})

			// Assert
			Expect(err).To(HaveOccurred())
			Expect(srvErrors.IsResourceNotFoundError(err)).To(BeTrue())
			Expect(appliances).To(BeEmpty())
		})
	})

	Context("Atomic Transactions", func() {
		var (
			realService *services.GroupService
		)

		BeforeEach(func() {
			// Insert minimal DuckDB data required for Parser.BuildInventory
			_, err := st.Querier().ExecContext(ctx, `
				INSERT INTO about ("InstanceUuid", "APIVersion")
				VALUES ('test-vcenter-id', '8.0.0')
			`)
			Expect(err).NotTo(HaveOccurred())

			_, err = st.Querier().ExecContext(ctx, `
				INSERT INTO vcluster ("Name", "Object ID")
				VALUES ('production', 'cluster-1')
			`)
			Expect(err).NotTo(HaveOccurred())

			// Insert VMs for BuildInventory to process
			Expect(database.Migrate(ctx, test.InsertVMs)).To(Succeed())

			realService = services.NewGroupService(st, duckdb_parser.New(st.Querier(), nil))
		})

		// This test demonstrates the deadlock issue when BuildInventory is inside transaction.
		// BEFORE Stage 4 fix: This test will FAIL with timeout error
		//   - WithTx holds the only DB connection (SetMaxOpenConns(1))
		//   - Parser.BuildInventory tries to acquire a connection via p.db
		//   - No connections available -> DEADLOCK -> timeout
		// AFTER Stage 4 fix: This test will PASS
		//   - Parser uses QueryInterceptor -> reuses transaction connection
		//   - All operations complete atomically
		It("should handle group creation atomically with real Parser", func() {
			// Arrange
			group := models.Group{
				Name:        "atomic-test-group",
				Description: "Test atomic transaction behavior",
				Filter:      "cluster = 'production'",
			}

			// Act - This will timeout/fail before Stage 4 fix, succeed after
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()

			created, err := realService.Create(ctx, group)

			// Assert - Expect success (will FAIL before fix, PASS after fix)
			Expect(err).NotTo(HaveOccurred(), "Group creation should succeed atomically")
			Expect(created).NotTo(BeNil())
			Expect(created.ID).NotTo(BeEmpty())
			Expect(created.Inventory).NotTo(BeNil(), "Inventory should be built atomically")

			// Verify all data was committed atomically
			var groupCount, matchCount int
			err = st.Querier().QueryRowContext(context.Background(),
				"SELECT COUNT(*) FROM groups WHERE id = ?", created.ID).Scan(&groupCount)
			Expect(err).NotTo(HaveOccurred())
			Expect(groupCount).To(Equal(1))

			err = st.Querier().QueryRowContext(context.Background(),
				"SELECT COUNT(*) FROM group_matches WHERE group_id = ?", created.ID).Scan(&matchCount)
			Expect(err).NotTo(HaveOccurred())
			Expect(matchCount).To(BeNumerically(">", 0))
		})
	})

	Context("Inventory Converter", func() {
		It("should use converter when marshaling inventory", func() {
			// Test the converter directly to ensure it produces correct field names
			domainInv := &inventory.Inventory{
				VCenterID:      "test-vcenter-123",
				VCenterVersion: "7.0.3",
			}

			// Convert to API type
			apiInv := converters.ToAPI(domainInv)

			// Marshal to JSON
			jsonBytes, err := json.Marshal(apiInv)
			Expect(err).NotTo(HaveOccurred())

			// Parse back to map to verify field names
			var invMap map[string]interface{}
			err = json.Unmarshal(jsonBytes, &invMap)
			Expect(err).NotTo(HaveOccurred())

			// Verify API field names (snake_case with json tags)
			_, hasVcenterID := invMap["vcenter_id"]
			_, hasWrongField := invMap["VCenterID"]

			Expect(hasVcenterID).To(BeTrue(), "Should have 'vcenter_id' (API field)")
			Expect(hasWrongField).To(BeFalse(), "Should NOT have 'VCenterID' (domain field)")

			// Verify values are correct
			Expect(invMap["vcenter_id"]).To(Equal("test-vcenter-123"))
		})

		It("should convert vcenter_version field correctly", func() {
			// Test VCenterVersion mapping
			domainInv := &inventory.Inventory{
				VCenterVersion: "8.0.0",
			}

			apiInv := converters.ToAPI(domainInv)
			jsonBytes, err := json.Marshal(apiInv)
			Expect(err).NotTo(HaveOccurred())

			var invMap map[string]interface{}
			err = json.Unmarshal(jsonBytes, &invMap)
			Expect(err).NotTo(HaveOccurred())

			// Check the pointer is handled correctly
			if vcenterVersion, ok := invMap["vcenter_version"].(string); ok {
				Expect(vcenterVersion).To(Equal("8.0.0"))
			} else {
				Fail("vcenter_version should be present as string")
			}

			_, hasWrongField := invMap["VCenterVersion"]
			Expect(hasWrongField).To(BeFalse(), "Should NOT have 'VCenterVersion' (domain field)")
		})
	})

	Describe("Outbox Event Generation", Ordered, func() {
		var (
			ctx          context.Context
			outboxPool   *store.Pool
			outboxTmpDir string
			st           *store.Store
			srv          *services.GroupService
		)

		BeforeAll(func() {
			ctx = context.Background()

			var err error
			outboxTmpDir, err = os.MkdirTemp("", "group-outbox-test-*")
			Expect(err).NotTo(HaveOccurred())

			outboxPool = store.NewPool(5 * time.Minute)
			outboxDB, err := outboxPool.NewDatabase("test", filepath.Join(outboxTmpDir, "test.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
			Expect(err).NotTo(HaveOccurred())

			st, err = outboxDB.Store()
			Expect(err).NotTo(HaveOccurred())
			Expect(duckdb_parser.New(st.Querier(), nil).Init()).To(Succeed())
			Expect(outboxDB.Migrate(ctx, func(ctx context.Context, db *sql.DB) error {
				if err := migrations.RunCollection(ctx, db, "test"); err != nil {
					return err
				}
				return test.InsertVMs(ctx, db)
			})).To(Succeed())

			srv = services.NewGroupService(st, &mockInventoryBuilder{})
		})

		AfterAll(func() {
			if outboxPool != nil {
				outboxPool.Close()
			}
			if outboxTmpDir != "" {
				_ = os.RemoveAll(outboxTmpDir)
			}
		})

		Context("Create", func() {
			It("should add outbox event when creating group", func() {
				group := models.Group{
					Name:        "test-outbox-create",
					Description: "Test group for outbox events",
					Filter:      "name like 'web%'", // Match web-server VMs from test data
				}

				created, err := srv.Create(ctx, group)
				Expect(err).NotTo(HaveOccurred())
				Expect(created.ID).NotTo(BeZero())

				// Verify outbox event was created
				events, err := st.Outbox().Get(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(events).To(HaveLen(1))
				Expect(events[0].Kind).To(Equal(models.GroupInventoryUpsertEvent))

				// Verify payload structure
				var payload map[string]interface{}
				err = json.Unmarshal(events[0].Data, &payload)
				Expect(err).NotTo(HaveOccurred())
				Expect(payload["groupID"]).To(Equal(created.ID.String()))
				Expect(payload["groupName"]).To(Equal("test-outbox-create"))
				Expect(payload).To(HaveKey("inventory"))
				Expect(payload).NotTo(HaveKey("vmsCount"), "vmsCount should be extracted from inventory")
				Expect(payload).NotTo(HaveKey("vCenterID"), "vCenterID should be extracted from inventory")
			})

			It("should not have outbox events for created empty groups", func() {
				// Clear previous events
				events, _ := st.Outbox().Get(ctx)
				for _, e := range events {
					_ = st.Outbox().Delete(ctx, e.ID)
				}

				// Create a group with filter that matches no VMs
				group := models.Group{
					Name:        "test-empty-group",
					Description: "Group with no matching VMs",
					Filter:      "name = 'nonexistent-vm-12345'", // Will match no VMs
				}

				created, err := srv.Create(ctx, group)
				Expect(err).NotTo(HaveOccurred())
				Expect(created.ID).NotTo(BeEmpty())

				// Verify outbox event was created even though group is empty
				events, err = st.Outbox().Get(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(events).To(HaveLen(0), "Empty groups should emit outbox events")
			})

			It("should rollback outbox event on group creation failure", func() {
				// Get current event count
				eventsBefore, err := st.Outbox().Get(ctx)
				Expect(err).NotTo(HaveOccurred())
				countBefore := len(eventsBefore)

				// Try to create group with duplicate name (should fail)
				group := models.Group{
					Name:   "test-outbox-create", // Same name as previous test
					Filter: "invalid syntax",     // This will cause validation failure
				}

				_, err = srv.Create(ctx, group)
				Expect(err).To(HaveOccurred())

				// Verify no new outbox event was created
				eventsAfter, err := st.Outbox().Get(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(eventsAfter).To(HaveLen(countBefore), "Event should be rolled back on failure")
			})
		})

		Context("Update", func() {
			It("should add outbox event when updating group", func() {
				// First create a group
				group := models.Group{
					Name:   "test-outbox-update",
					Filter: "name like 'web%'",
				}
				created, err := srv.Create(ctx, group)
				Expect(err).NotTo(HaveOccurred())

				// Clear all outbox events to ensure clean state
				events, _ := st.Outbox().Get(ctx)
				for _, e := range events {
					_ = st.Outbox().Delete(ctx, e.ID)
				}

				// Update the group
				updated := models.Group{
					Name:   "test-outbox-updated",
					Filter: "name like 'db%'",
				}
				_, err = srv.Update(ctx, created.ID, updated)
				Expect(err).NotTo(HaveOccurred())

				// Verify update event
				events, err = st.Outbox().Get(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(events).To(HaveLen(1))
				Expect(events[0].Kind).To(Equal(models.GroupInventoryUpsertEvent))

				// Verify payload has updated name
				var payload map[string]interface{}
				err = json.Unmarshal(events[0].Data, &payload)
				Expect(err).NotTo(HaveOccurred())
				Expect(payload["groupName"]).To(Equal("test-outbox-updated"))
			})
		})

		Context("Delete", func() {
			It("should add outbox event when deleting group", func() {
				// Create a group
				group := models.Group{
					Name:   "test-outbox-delete",
					Filter: "name like 'app%'",
				}
				created, err := srv.Create(ctx, group)
				Expect(err).NotTo(HaveOccurred())

				// Clear all outbox events to ensure clean state
				events, _ := st.Outbox().Get(ctx)
				for _, e := range events {
					_ = st.Outbox().Delete(ctx, e.ID)
				}

				// Delete the group
				err = srv.Delete(ctx, created.ID)
				Expect(err).NotTo(HaveOccurred())

				// Verify delete event
				events, err = st.Outbox().Get(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(events).To(HaveLen(1))
				Expect(events[0].Kind).To(Equal(models.GroupInventoryDeleteEvent))

				// Verify payload structure
				var payload map[string]interface{}
				err = json.Unmarshal(events[0].Data, &payload)
				Expect(err).NotTo(HaveOccurred())
				Expect(payload["groupID"]).To(Equal(created.ID.String()))
				Expect(payload["groupName"]).To(Equal("test-outbox-delete"))
			})
		})

		Context("Event Payload Self-Containment", func() {
			It("should have all data needed for API call without DB lookups", func() {
				group := models.Group{
					Name:   "test-self-contained",
					Filter: "name like 'cache%'",
				}

				created, err := srv.Create(ctx, group)
				Expect(err).NotTo(HaveOccurred())

				events, err := st.Outbox().Get(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(events).NotTo(BeEmpty())

				// Find the event for this group
				var event *models.Event
				for i := range events {
					var payload map[string]interface{}
					if err := json.Unmarshal(events[i].Data, &payload); err == nil {
						if groupID, ok := payload["groupID"]; ok && groupID == created.ID.String() {
							event = &events[i]
							break
						}
					}
				}
				Expect(event).NotTo(BeNil())

				// Verify payload has all required fields
				var payload struct {
					GroupID   string          `json:"groupID"`
					GroupName string          `json:"groupName"`
					Inventory json.RawMessage `json:"inventory"`
				}
				err = json.Unmarshal(event.Data, &payload)
				Expect(err).NotTo(HaveOccurred())
				Expect(payload.GroupID).To(Equal(created.ID.String()))
				Expect(payload.GroupName).To(Equal("test-self-contained"))
				Expect(payload.Inventory).NotTo(BeNil())

				// Verify inventory can be parsed
				var inv map[string]interface{}
				err = json.Unmarshal(payload.Inventory, &inv)
				Expect(err).NotTo(HaveOccurred())
			})
		})
	})
})
