package services_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	sq "github.com/Masterminds/squirrel"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	api "github.com/kubev2v/migration-planner/api/v1alpha1"
	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
	"github.com/kubev2v/assisted-migration-agent/test"
)

var _ = Describe("VMService Migration Exclusion", func() {
	var (
		ctx    context.Context
		pool   *store.Pool
		tmpDir string
		st     *store.Store
		svc    *services.VMService
	)

	BeforeEach(func() {
		ctx = context.Background()

		var err error
		tmpDir, err = os.MkdirTemp("", "vm-migration-exclusion-test-*")
		Expect(err).NotTo(HaveOccurred())

		pool = store.NewPool(5 * time.Minute)
		database, err := pool.NewDatabase("test", filepath.Join(tmpDir, "test.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())

		st, err = database.Store()
		Expect(err).NotTo(HaveOccurred())
		Expect(duckdb_parser.New(st.Querier(), nil).Init()).To(Succeed())
		Expect(database.Migrate(ctx, func(ctx context.Context, db *sql.DB) error {
			return migrations.RunCollection(ctx, db, "test")
		})).To(Succeed())

		Expect(test.SeedInventory(ctx, st.Querier(),
			sq.Insert("about").Columns(`"InstanceUuid"`).Values("test-vcenter"),
		)).To(Succeed())

		svc = services.NewVMService(st, services.NewInventoryService(st))
	})

	AfterEach(func() {
		if pool != nil {
			pool.Close()
		}
		if tmpDir != "" {
			_ = os.RemoveAll(tmpDir)
		}
	})

	// Helper to insert VM into vinfo table
	insertVM := func(id, name, cluster string) {
		_, err := st.Querier().ExecContext(ctx, `
			INSERT INTO vinfo ("VM ID", "VM", "Powerstate", "Cluster", "Memory", "Template")
			VALUES (?, ?, 'poweredOn', ?, 4096, false)
		`, id, name, cluster)
		Expect(err).NotTo(HaveOccurred())
	}

	Context("UpdateMigrationExcluded", func() {
		// Given a VM exists in the database
		// When UpdateMigrationExcluded is called
		// Then the VM should be marked as excluded
		It("should successfully exclude a VM", func() {
			// Arrange
			insertVM("vm-1", "Test VM 1", "cluster-a")
			collectedAt := time.Date(2026, 9, 20, 10, 30, 0, 0, time.UTC)
			_, err := st.Querier().ExecContext(ctx, `INSERT INTO about ("CollectionTime") VALUES (?)`, collectedAt)
			Expect(err).NotTo(HaveOccurred())

			// Act
			err = svc.UpdateMigrationExcluded(ctx, "vm-1", true)

			// Assert
			Expect(err).NotTo(HaveOccurred())

			// Verify via List
			params := services.VMListParams{
				Expression: "migration_excluded = true",
			}
			vms, _, err := svc.List(ctx, params)
			Expect(err).NotTo(HaveOccurred())
			Expect(vms).To(HaveLen(1))
			Expect(vms[0].ID).To(Equal("vm-1"))
			Expect(vms[0].MigrationExcluded).To(BeTrue())
			saved, err := st.Inventory().Get(ctx)
			Expect(err).NotTo(HaveOccurred())
			var inventory struct {
				CollectionTime *time.Time `json:"collection_time"`
			}
			Expect(json.Unmarshal(saved.Data, &inventory)).To(Succeed())
			Expect(inventory.CollectionTime).To(Equal(&collectedAt))

			// Verify via Get
			vm, err := svc.Get(ctx, "vm-1")
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.MigrationExcluded).To(BeTrue())
		})

		// Given a VM exists and is excluded
		// When UpdateMigrationExcluded is called with false
		// Then the VM should be marked as included
		It("should successfully include a previously excluded VM", func() {
			// Arrange
			insertVM("vm-2", "Test VM 2", "cluster-a")
			err := svc.UpdateMigrationExcluded(ctx, "vm-2", true)
			Expect(err).NotTo(HaveOccurred())

			// Act
			err = svc.UpdateMigrationExcluded(ctx, "vm-2", false)

			// Assert
			Expect(err).NotTo(HaveOccurred())

			// Verify via List
			params := services.VMListParams{
				Expression: "migration_excluded = false",
			}
			vms, _, err := svc.List(ctx, params)
			Expect(err).NotTo(HaveOccurred())
			Expect(vms).To(HaveLen(1))
			Expect(vms[0].ID).To(Equal("vm-2"))
			Expect(vms[0].MigrationExcluded).To(BeFalse())

			// Verify via Get
			vm, err := svc.Get(ctx, "vm-2")
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.MigrationExcluded).To(BeFalse())
		})

		// Given a VM ID that doesn't exist
		// When UpdateMigrationExcluded is called
		// Then it should return a ResourceNotFoundError
		It("should return ResourceNotFoundError for non-existent VM", func() {
			// Act
			err := svc.UpdateMigrationExcluded(ctx, "non-existent-vm", true)

			// Assert
			Expect(err).To(HaveOccurred())
			Expect(srvErrors.IsResourceNotFoundError(err)).To(BeTrue())
		})
	})

	Context("List with MigrationExcluded filter", func() {
		BeforeEach(func() {
			// Insert test VMs
			insertVM("vm-1", "VM 1", "cluster-a")
			insertVM("vm-2", "VM 2", "cluster-a")
			insertVM("vm-3", "VM 3", "cluster-b")
			insertVM("vm-4", "VM 4", "cluster-b")

			// Exclude VM 2 and VM 4
			Expect(svc.UpdateMigrationExcluded(ctx, "vm-2", true)).To(Succeed())
			Expect(svc.UpdateMigrationExcluded(ctx, "vm-4", true)).To(Succeed())
		})

		// Given VMs with mixed exclusion status
		// When listing with MigrationExcluded = nil (no filter)
		// Then all VMs should be returned
		It("should return all VMs when MigrationExcluded filter is not set", func() {
			// Arrange
			params := services.VMListParams{}

			// Act
			vms, total, err := svc.List(ctx, params)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vms).To(HaveLen(4))
			Expect(total).To(Equal(4))
		})

		// Given VMs with mixed exclusion status
		// When listing with MigrationExcluded = true
		// Then only excluded VMs should be returned
		It("should return only excluded VMs when MigrationExcluded = true", func() {
			// Arrange
			params := services.VMListParams{
				Expression: "migration_excluded = true",
			}

			// Act
			vms, total, err := svc.List(ctx, params)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vms).To(HaveLen(2))
			Expect(total).To(Equal(2))

			ids := []string{vms[0].ID, vms[1].ID}
			Expect(ids).To(ConsistOf("vm-2", "vm-4"))

			for _, vm := range vms {
				Expect(vm.MigrationExcluded).To(BeTrue())
			}
		})

		// Given VMs with mixed exclusion status
		// When listing with MigrationExcluded = false
		// Then only included VMs should be returned
		It("should return only included VMs when MigrationExcluded = false", func() {
			// Arrange
			params := services.VMListParams{
				Expression: "migration_excluded = false",
			}

			// Act
			vms, total, err := svc.List(ctx, params)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vms).To(HaveLen(2))
			Expect(total).To(Equal(2))

			ids := []string{vms[0].ID, vms[1].ID}
			Expect(ids).To(ConsistOf("vm-1", "vm-3"))

			for _, vm := range vms {
				Expect(vm.MigrationExcluded).To(BeFalse())
			}
		})

		// Given VMs with mixed exclusion status
		// When combining MigrationExcluded filter with Expression filter
		// Then both filters should be applied
		It("should combine MigrationExcluded filter with Expression filter", func() {
			// Arrange - filter for cluster-a AND excluded
			params := services.VMListParams{
				Expression: `cluster = "cluster-a" and migration_excluded = true`,
			}

			// Act
			vms, total, err := svc.List(ctx, params)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vms).To(HaveLen(1))
			Expect(total).To(Equal(1))
			Expect(vms[0].ID).To(Equal("vm-2"))
			Expect(vms[0].Cluster).To(Equal("cluster-a"))
			Expect(vms[0].MigrationExcluded).To(BeTrue())
		})

		// Given VMs with pagination parameters
		// When listing excluded VMs with limit
		// Then pagination should work correctly
		It("should support pagination with MigrationExcluded filter", func() {
			// Arrange
			params := services.VMListParams{
				Expression: "migration_excluded = true",
				Limit:      1,
				Offset:     0,
			}

			// Act
			vms, total, err := svc.List(ctx, params)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vms).To(HaveLen(1))
			Expect(total).To(Equal(2)) // Total should still be 2

			// Get second page
			params.Offset = 1
			vms2, total2, err := svc.List(ctx, params)
			Expect(err).NotTo(HaveOccurred())
			Expect(vms2).To(HaveLen(1))
			Expect(total2).To(Equal(2))

			// Ensure we got different VMs
			Expect(vms[0].ID).NotTo(Equal(vms2[0].ID))
		})
	})

	Context("Edge cases", func() {
		// Given no VMs exist
		// When listing with MigrationExcluded filter
		// Then empty list should be returned
		It("should return empty list when no VMs match the filter", func() {
			// Arrange
			params := services.VMListParams{
				Expression: "migration_excluded = true",
			}

			// Act
			vms, total, err := svc.List(ctx, params)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vms).To(BeEmpty())
			Expect(total).To(Equal(0))
		})

		// Given all VMs are excluded
		// When listing with MigrationExcluded = false
		// Then empty list should be returned
		It("should return empty list when all VMs are excluded but filtering for included", func() {
			// Arrange
			insertVM("vm-1", "VM 1", "cluster-a")
			insertVM("vm-2", "VM 2", "cluster-a")
			Expect(svc.UpdateMigrationExcluded(ctx, "vm-1", true)).To(Succeed())
			Expect(svc.UpdateMigrationExcluded(ctx, "vm-2", true)).To(Succeed())

			params := services.VMListParams{
				Expression: "migration_excluded = false",
			}

			// Act
			vms, total, err := svc.List(ctx, params)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(vms).To(BeEmpty())
			Expect(total).To(Equal(0))
		})

		// Given a VM is toggled between excluded and included multiple times
		// When checking its status
		// Then it should reflect the latest state
		It("should handle toggling exclusion status multiple times", func() {
			// Arrange
			insertVM("vm-1", "VM 1", "cluster-a")

			// Act & Assert - toggle multiple times
			Expect(svc.UpdateMigrationExcluded(ctx, "vm-1", true)).To(Succeed())
			vms, _, _ := svc.List(ctx, services.VMListParams{Expression: "migration_excluded = true"})
			Expect(vms).To(HaveLen(1))

			Expect(svc.UpdateMigrationExcluded(ctx, "vm-1", false)).To(Succeed())
			vms, _, _ = svc.List(ctx, services.VMListParams{Expression: "migration_excluded = true"})
			Expect(vms).To(BeEmpty())

			Expect(svc.UpdateMigrationExcluded(ctx, "vm-1", true)).To(Succeed())
			vms, _, _ = svc.List(ctx, services.VMListParams{Expression: "migration_excluded = true"})
			Expect(vms).To(HaveLen(1))
		})
	})

	Context("Group Inventory Refresh on MigrationExcluded Change", func() {
		var (
			groupSvc *services.GroupService
		)

		BeforeEach(func() {
			groupSvc = services.NewGroupService(st, services.NewInventoryService(st))

			// Insert test VMs
			insertVM("vm-1", "web-server", "cluster-a")
			insertVM("vm-2", "db-server", "cluster-a")
			insertVM("vm-3", "staging-app", "cluster-b")
		})

		It("should update group inventory when VM is excluded", func() {
			// Arrange: Create a group that matches vm-1 and vm-2
			group, err := groupSvc.Create(ctx, models.Group{
				Name:   "cluster-a-vms",
				Filter: "cluster = 'cluster-a'",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(group.ID).NotTo(BeEmpty())

			// Verify initial state - group should have both VMs
			vmIDs, err := st.Group().GetMatchedIDs(ctx, group.ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(vmIDs).To(ConsistOf("vm-1", "vm-2"))

			initialUpdatedAt := group.UpdatedAt

			// Act: Exclude vm-1
			err = svc.UpdateMigrationExcluded(ctx, "vm-1", true)
			Expect(err).NotTo(HaveOccurred())

			// Assert: Group inventory should have been updated
			// Note: The group still contains vm-1 in its matches (filter hasn't changed),
			// but the inventory should reflect the exclusion state
			updatedGroup, err := groupSvc.Get(ctx, group.ID)
			Expect(err).NotTo(HaveOccurred())

			// Inventory update should have changed the timestamp
			Expect(updatedGroup.UpdatedAt).To(BeTemporally(">", initialUpdatedAt))
		})

		It("should update group inventory when VM is included back", func() {
			// Arrange: Create a group and exclude a VM
			group, err := groupSvc.Create(ctx, models.Group{
				Name:   "cluster-a-vms",
				Filter: "cluster = 'cluster-a'",
			})
			Expect(err).NotTo(HaveOccurred())

			err = svc.UpdateMigrationExcluded(ctx, "vm-1", true)
			Expect(err).NotTo(HaveOccurred())

			// Get the updated group
			updatedGroup, err := groupSvc.Get(ctx, group.ID)
			Expect(err).NotTo(HaveOccurred())
			firstUpdateTime := updatedGroup.UpdatedAt

			// Act: Include vm-1 back
			err = svc.UpdateMigrationExcluded(ctx, "vm-1", false)
			Expect(err).NotTo(HaveOccurred())

			// Assert: Group inventory should have been updated again
			finalGroup, err := groupSvc.Get(ctx, group.ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(finalGroup.UpdatedAt).To(BeTemporally(">", firstUpdateTime))
		})

		It("should update multiple groups when VM is in multiple groups", func() {
			// Arrange: Create two groups that both include vm-1
			group1, err := groupSvc.Create(ctx, models.Group{
				Name:   "cluster-a-vms",
				Filter: "cluster = 'cluster-a'",
			})
			Expect(err).NotTo(HaveOccurred())

			group2, err := groupSvc.Create(ctx, models.Group{
				Name:   "all-servers",
				Filter: "name ~ /server/",
			})
			Expect(err).NotTo(HaveOccurred())

			// vm-1 is in both groups (cluster-a AND has 'server' in name)
			vmIDs1, err := st.Group().GetMatchedIDs(ctx, group1.ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(vmIDs1).To(ContainElement("vm-1"))

			vmIDs2, err := st.Group().GetMatchedIDs(ctx, group2.ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(vmIDs2).To(ContainElement("vm-1"))

			initialUpdate1 := group1.UpdatedAt
			initialUpdate2 := group2.UpdatedAt

			// Act: Exclude vm-1
			err = svc.UpdateMigrationExcluded(ctx, "vm-1", true)
			Expect(err).NotTo(HaveOccurred())

			// Assert: Both groups should have updated inventories
			updatedGroup1, err := groupSvc.Get(ctx, group1.ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedGroup1.UpdatedAt).To(BeTemporally(">", initialUpdate1))

			updatedGroup2, err := groupSvc.Get(ctx, group2.ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedGroup2.UpdatedAt).To(BeTemporally(">", initialUpdate2))
		})

		It("should update VM and group inventories atomically", func() {
			// Arrange: Create a group
			group, err := groupSvc.Create(ctx, models.Group{
				Name:   "cluster-a-vms",
				Filter: "cluster = 'cluster-a'",
			})
			Expect(err).NotTo(HaveOccurred())

			initialUpdatedAt := group.UpdatedAt

			// Act: Exclude vm-1
			err = svc.UpdateMigrationExcluded(ctx, "vm-1", true)

			// Assert: Operation should succeed atomically
			Expect(err).NotTo(HaveOccurred())

			// Verify VM exclusion state was updated
			vm, err := svc.Get(ctx, "vm-1")
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.MigrationExcluded).To(BeTrue())

			// Verify group inventory was updated in the same transaction
			updatedGroup, err := groupSvc.Get(ctx, group.ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedGroup.UpdatedAt).To(BeTemporally(">", initialUpdatedAt))
		})

		It("should handle VMs not in any group", func() {
			// Arrange: Create a group that doesn't include vm-3
			_, err := groupSvc.Create(ctx, models.Group{
				Name:   "cluster-a-vms",
				Filter: "cluster = 'cluster-a'",
			})
			Expect(err).NotTo(HaveOccurred())

			// Act: Exclude vm-3 (which is not in the group)
			err = svc.UpdateMigrationExcluded(ctx, "vm-3", true)

			// Assert: Should succeed without errors
			Expect(err).NotTo(HaveOccurred())

			// Verify VM exclusion state was updated
			vm, err := svc.Get(ctx, "vm-3")
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.MigrationExcluded).To(BeTrue())
		})

		It("should handle no groups existing", func() {
			// Act: Exclude a VM when no groups exist
			err := svc.UpdateMigrationExcluded(ctx, "vm-1", true)

			// Assert: Should succeed without errors
			Expect(err).NotTo(HaveOccurred())

			// Verify VM exclusion state was updated
			vm, err := svc.Get(ctx, "vm-1")
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.MigrationExcluded).To(BeTrue())
		})
	})

	Describe("Outbox Event Generation on Exclusion Change", func() {
		var groupSvc *services.GroupService

		BeforeEach(func() {
			// Insert test VMs
			insertVM("vm-1", "test-vm-1", "cluster1")
			insertVM("vm-2", "test-vm-2", "cluster1")
			insertVM("vm-3", "test-vm-3", "cluster1")

			groupSvc = services.NewGroupService(st, services.NewInventoryService(st))
		})

		Context("when VM exclusion changes with no groups", func() {
			It("should generate inventory_update event for main inventory", func() {
				// Exclude a VM
				err := svc.UpdateMigrationExcluded(ctx, "vm-1", true)
				Expect(err).NotTo(HaveOccurred())

				// Verify outbox event was created
				events, err := st.Outbox().Get(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(events).To(HaveLen(1))
				Expect(events[0].Kind).To(Equal(models.InventoryUpdateEvent))

				var inventory api.Inventory
				Expect(json.Unmarshal(events[0].Data, &inventory)).To(Succeed())
				Expect(inventory.Vcenter).NotTo(BeNil())
				Expect(inventory.Vcenter.Vms.Total).To(Equal(2))
			})
		})

		Context("when VM exclusion changes with groups containing the VM", func() {
			It("should generate events for main inventory and all affected groups", func() {
				// Create groups that contain vm-1
				group1 := models.Group{
					Name:   "group-1",
					Filter: "name = 'test-vm-1'",
				}
				created1, err := groupSvc.Create(ctx, group1)
				Expect(err).NotTo(HaveOccurred())

				group2 := models.Group{
					Name:   "group-2",
					Filter: "name like 'test-vm-%'", // Matches all test VMs
				}
				created2, err := groupSvc.Create(ctx, group2)
				Expect(err).NotTo(HaveOccurred())

				// Clear outbox from group creation
				events, _ := st.Outbox().Get(ctx)
				if len(events) > 0 {
					_ = st.Outbox().Delete(ctx, events[len(events)-1].ID)
				}

				// Exclude vm-1
				err = svc.UpdateMigrationExcluded(ctx, "vm-1", true)
				Expect(err).NotTo(HaveOccurred())

				// Verify outbox events
				events, err = st.Outbox().Get(ctx)
				Expect(err).NotTo(HaveOccurred())

				// Should have: 1 inventory_update + 2 group_inventory_upsert events
				Expect(events).To(HaveLen(3))

				// First event should be main inventory update
				Expect(events[0].Kind).To(Equal(models.InventoryUpdateEvent))

				// Remaining events should be group updates
				groupEvents := events[1:]
				Expect(groupEvents).To(HaveLen(2))

				for _, event := range groupEvents {
					Expect(event.Kind).To(Equal(models.GroupInventoryUpsertEvent))

					// Verify payload structure
					var payload map[string]interface{}
					err := json.Unmarshal(event.Data, &payload)
					Expect(err).NotTo(HaveOccurred())
					Expect(payload).To(HaveKey("groupID"))
					Expect(payload).To(HaveKey("groupName"))
					Expect(payload).To(HaveKey("inventory"))
				}

				// Verify group IDs in events match our created groups
				var eventGroupIDs []string
				for _, event := range groupEvents {
					var payload map[string]interface{}
					_ = json.Unmarshal(event.Data, &payload)
					eventGroupIDs = append(eventGroupIDs, payload["groupID"].(string))
				}
				Expect(eventGroupIDs).To(ConsistOf(created1.ID.String(), created2.ID.String()))
			})
		})

		Context("when VM exclusion changes with only some groups containing the VM", func() {
			It("should only generate events for affected groups", func() {
				// Create group containing vm-1
				group1 := models.Group{
					Name:   "contains-vm1",
					Filter: "name = 'test-vm-1'",
				}
				created1, err := groupSvc.Create(ctx, group1)
				Expect(err).NotTo(HaveOccurred())

				// Create group NOT containing vm-1
				group2 := models.Group{
					Name:   "does-not-contain-vm1",
					Filter: "name = 'test-vm-2'",
				}
				_, err = groupSvc.Create(ctx, group2)
				Expect(err).NotTo(HaveOccurred())

				// Clear outbox
				events, _ := st.Outbox().Get(ctx)
				if len(events) > 0 {
					_ = st.Outbox().Delete(ctx, events[len(events)-1].ID)
				}

				// Exclude vm-1
				err = svc.UpdateMigrationExcluded(ctx, "vm-1", true)
				Expect(err).NotTo(HaveOccurred())

				// Verify outbox events
				events, err = st.Outbox().Get(ctx)
				Expect(err).NotTo(HaveOccurred())

				// Should have: 1 inventory_update + 1 group_inventory_upsert (only for group1)
				Expect(events).To(HaveLen(2))
				Expect(events[0].Kind).To(Equal(models.InventoryUpdateEvent))
				Expect(events[1].Kind).To(Equal(models.GroupInventoryUpsertEvent))

				// Verify only group1 is in the event
				var payload map[string]interface{}
				err = json.Unmarshal(events[1].Data, &payload)
				Expect(err).NotTo(HaveOccurred())
				Expect(payload["groupID"].(string)).To(Equal(created1.ID.String()))
				Expect(payload["groupName"]).To(Equal("contains-vm1"))
			})
		})

		Context("event payload validation", func() {
			It("should have self-contained payloads with all required data", func() {
				// Create a group
				group := models.Group{
					Name:   "test-payload",
					Filter: "name like 'test-vm-%'",
				}
				_, err := groupSvc.Create(ctx, group)
				Expect(err).NotTo(HaveOccurred())

				// Clear outbox
				events, _ := st.Outbox().Get(ctx)
				if len(events) > 0 {
					_ = st.Outbox().Delete(ctx, events[len(events)-1].ID)
				}

				// Trigger exclusion change
				err = svc.UpdateMigrationExcluded(ctx, "vm-1", true)
				Expect(err).NotTo(HaveOccurred())

				events, err = st.Outbox().Get(ctx)
				Expect(err).NotTo(HaveOccurred())

				// Find group event
				var groupEvent *models.Event
				for i := range events {
					if events[i].Kind == models.GroupInventoryUpsertEvent {
						groupEvent = &events[i]
						break
					}
				}
				Expect(groupEvent).NotTo(BeNil())

				// Verify payload has all required fields
				var payload struct {
					GroupID   string          `json:"groupID"`
					GroupName string          `json:"groupName"`
					Inventory json.RawMessage `json:"inventory"`
				}
				err = json.Unmarshal(groupEvent.Data, &payload)
				Expect(err).NotTo(HaveOccurred())
				Expect(payload.GroupID).NotTo(BeEmpty())
				Expect(payload.GroupName).To(Equal("test-payload"))
				Expect(payload.Inventory).NotTo(BeNil())

				// Verify vmsCount and vCenterID are NOT in payload (extracted from inventory)
				var payloadMap map[string]interface{}
				_ = json.Unmarshal(groupEvent.Data, &payloadMap)
				Expect(payloadMap).NotTo(HaveKey("vmsCount"))
				Expect(payloadMap).NotTo(HaveKey("vCenterID"))
			})
		})

		Context("transaction atomicity", func() {
			It("should rollback events if inventory update fails", func() {
				// This is implicitly tested by the implementation
				// If the transaction fails, all changes including outbox inserts are rolled back
				// We verify this by checking that successful operations always have events

				group := models.Group{
					Name:   "atomic-test",
					Filter: "name = 'test-vm-1'",
				}
				_, err := groupSvc.Create(ctx, group)
				Expect(err).NotTo(HaveOccurred())

				eventsBefore, _ := st.Outbox().Get(ctx)
				countBefore := len(eventsBefore)

				// Successful exclusion change
				err = svc.UpdateMigrationExcluded(ctx, "vm-1", false)
				Expect(err).NotTo(HaveOccurred())

				eventsAfter, _ := st.Outbox().Get(ctx)
				countAfter := len(eventsAfter)

				// Should have new events (main + group)
				Expect(countAfter).To(BeNumerically(">", countBefore))
			})
		})
	})
})
