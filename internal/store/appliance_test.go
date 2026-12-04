package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	sq "github.com/Masterminds/squirrel"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"

	vmfilter "github.com/kubev2v/assisted-migration-agent/internal/filter"
	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	"github.com/kubev2v/assisted-migration-agent/test"
)

var _ = Describe("ApplianceStore", Ordered, func() {
	var (
		ctx    context.Context
		s      *store.Store
		pool   *store.Pool
		tmpDir string
	)

	BeforeAll(func() {
		ctx = context.Background()
		var err error
		tmpDir, err = os.MkdirTemp("", "appliance-store-test-*")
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

	AfterAll(func() {
		if pool != nil {
			pool.Close()
		}
		if tmpDir != "" {
			_ = os.RemoveAll(tmpDir)
		}
	})

	insertVM := func(id, name string) {
		_, err := s.Querier().ExecContext(ctx, `
			INSERT INTO vinfo ("VM ID", "VM", "Powerstate", "Cluster", "Memory", "Template", "guest_apps")
			VALUES (?, ?, 'poweredOn', 'cluster-a', 4096, false, '[]')
		`, id, name)
		Expect(err).NotTo(HaveOccurred())
	}

	insertProduct := func(vmID string, key int, name, vendor, version string) {
		_, err := s.Querier().ExecContext(ctx, `
			INSERT INTO vm_vapp_products (vm_id, key, name, vendor, version)
			VALUES (?, ?, ?, ?, ?)
		`, vmID, key, name, vendor, version)
		Expect(err).NotTo(HaveOccurred())
	}

	findAppliance := func(appliances []models.Appliance, name string) models.Appliance {
		for _, a := range appliances {
			if a.Name == name {
				return a
			}
		}
		Fail("appliance not found: " + name)
		return models.Appliance{}
	}

	Context("Given an empty collection database", func() {
		When("appliances are listed", func() {
			// Given a collection database without inventory
			// When the appliances are listed
			// Then the list is empty and no error is returned
			It("should return no appliances", func() {
				// Act
				appliances, err := s.Appliance().List(ctx, nil)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(appliances).To(BeEmpty())
			})
		})
	})

	Context("Given a collection seeded with vApp products", func() {
		BeforeEach(func() {
			insertVM("vm-1", "edge-01")
			insertVM("vm-2", "edge-02")

			insertProduct("vm-1", 1, "DataSync", "AWS", "1.0")
			insertProduct("vm-1", 2, "DataSync", "AWS", "2.0")
			insertProduct("vm-2", 1, "DataSync", "AWS", "2.0")
			insertProduct("vm-1", 3, "BIG-IP", "F5", "17.1")
			insertProduct("vm-2", 4, "BIG-IP", "F5", "17.1")
			insertProduct("vm-orphan", 1, "Ghost", "AWS", "2.0")

			_, err := s.Querier().ExecContext(ctx, `
				INSERT INTO vm_vapp_products (vm_id, key, name, vendor, version)
				VALUES
					('vm-1', 5, NULL, 'AWS', NULL),
					('vm-1', 6, '', 'AWS', NULL),
					('vm-1', 7, 'Bare', NULL, NULL)
			`)
			Expect(err).NotTo(HaveOccurred())

			_, err = s.Querier().ExecContext(ctx, `
				INSERT INTO vm_vapp_products (vm_id, key, name, vendor, version, full_version, vendor_url, product_url, app_url)
				VALUES ('vm-1', 8, 'Meta', 'AWS', '2.0', '2.0-build-7', 'https://example.test/vendor', 'https://example.test/product', 'https://example.test/app')
			`)
			Expect(err).NotTo(HaveOccurred())
		})

		AfterEach(func() {
			_, err := s.Querier().ExecContext(ctx, `DELETE FROM vm_vapp_products`)
			Expect(err).NotTo(HaveOccurred())

			_, err = s.Querier().ExecContext(ctx, `DELETE FROM vinfo`)
			Expect(err).NotTo(HaveOccurred())
		})

		When("appliances are listed", func() {
			// Given products reported on two VMs, one product without a name and one product without inventory
			// When the appliances are listed
			// Then there is one appliance per distinct product name, sorted by name
			It("should return one appliance per product sorted by name", func() {
				// Act
				appliances, err := s.Appliance().List(ctx, nil)
				Expect(err).NotTo(HaveOccurred())

				// Assert
				names := make([]string, 0, len(appliances))
				for _, a := range appliances {
					names = append(names, a.Name)
				}
				Expect(names).To(Equal([]string{"BIG-IP", "Bare", "DataSync", "Ghost", "Meta"}))
			})
		})

		When("the same product runs on multiple VMs", func() {
			// Given the same product reported on two VMs
			// When the appliances are listed
			// Then the product is one appliance that holds both VMs with their names
			It("should group them into a single appliance with all VMs", func() {
				// Act
				appliances, err := s.Appliance().List(ctx, nil)
				Expect(err).NotTo(HaveOccurred())

				// Assert
				dataSync := findAppliance(appliances, "DataSync")
				Expect(dataSync.Vendor).To(Equal("AWS"))
				Expect(dataSync.VirtualMachines).To(HaveLen(2))
				Expect(dataSync.VirtualMachines).To(HaveKeyWithValue("vm-1", models.ApplianceVM{
					Name:       "edge-01",
					Confidence: models.ConfidenceHighLevel,
				}))
				Expect(dataSync.VirtualMachines).To(HaveKeyWithValue("vm-2", models.ApplianceVM{
					Name:       "edge-02",
					Confidence: models.ConfidenceHighLevel,
				}))
			})
		})

		When("a VM reports the same product under different keys", func() {
			// Given one VM that reports the same product under two keys
			// When the appliances are listed
			// Then that VM appears once and the appliance takes the metadata of the lowest key
			It("should list the VM once and use the lowest key row metadata", func() {
				// Act
				appliances, err := s.Appliance().List(ctx, nil)
				Expect(err).NotTo(HaveOccurred())

				// Assert
				dataSync := findAppliance(appliances, "DataSync")
				Expect(dataSync.Version).To(Equal("1.0"))
				Expect(dataSync.VirtualMachines).To(HaveLen(2))
			})
		})

		When("product rows lack a name", func() {
			// Given product rows with a NULL name and with an empty name
			// When the appliances are listed
			// Then those rows are skipped
			It("should skip NULL and empty names", func() {
				// Act
				appliances, err := s.Appliance().List(ctx, nil)
				Expect(err).NotTo(HaveOccurred())

				// Assert
				Expect(appliances).To(HaveLen(5))
			})
		})

		When("vendor and version are missing", func() {
			// Given a product row without vendor and version
			// When the appliances are listed
			// Then the vendor is Unknown and the version is empty
			It("should default vendor to Unknown and version to empty", func() {
				// Act
				appliances, err := s.Appliance().List(ctx, nil)
				Expect(err).NotTo(HaveOccurred())

				// Assert
				bare := findAppliance(appliances, "Bare")
				Expect(bare.Vendor).To(Equal("Unknown"))
				Expect(bare.Version).To(BeEmpty())
			})
		})

		When("full product metadata is reported", func() {
			// Given a product row with full metadata
			// When the appliances are listed
			// Then the metadata is carried over and the confidence defaults to high
			It("should carry the metadata and default confidence to high", func() {
				// Act
				appliances, err := s.Appliance().List(ctx, nil)
				Expect(err).NotTo(HaveOccurred())

				// Assert
				meta := findAppliance(appliances, "Meta")
				Expect(meta.FullVersion).To(Equal("2.0-build-7"))
				Expect(meta.VendorUrl).To(Equal("https://example.test/vendor"))
				Expect(meta.ProductUrl).To(Equal("https://example.test/product"))
				Expect(meta.ApplicationUrl).To(Equal("https://example.test/app"))
				Expect(meta.Confidence).To(Equal(models.ConfidenceHighLevel))
			})
		})

		When("a product row has no matching inventory VM", func() {
			// Given a product row whose VM is not in the inventory
			// When the appliances are listed
			// Then the VM is kept with an empty name
			It("should keep the VM with an empty name", func() {
				// Act
				appliances, err := s.Appliance().List(ctx, nil)
				Expect(err).NotTo(HaveOccurred())

				// Assert
				ghost := findAppliance(appliances, "Ghost")
				Expect(ghost.VirtualMachines).To(HaveLen(1))
				Expect(ghost.VirtualMachines).To(HaveKeyWithValue("vm-orphan", models.ApplianceVM{
					Confidence: models.ConfidenceHighLevel,
				}))
			})
		})

		When("filtered by vm_id", func() {
			// Given products on two VMs
			// When the list is filtered by one VM id
			// Then only the appliances of that VM are returned and each holds only that VM
			It("should return only appliances running on that VM", func() {
				// Act
				appliances, err := s.Appliance().List(ctx, sq.Eq{"vm_id": "vm-1"})
				Expect(err).NotTo(HaveOccurred())

				// Assert
				Expect(appliances).To(HaveLen(4))
				dataSync := findAppliance(appliances, "DataSync")
				Expect(dataSync.VirtualMachines).To(HaveLen(1))
				Expect(dataSync.VirtualMachines).To(HaveKeyWithValue("vm-1", models.ApplianceVM{
					Name:       "edge-01",
					Confidence: models.ConfidenceHighLevel,
				}))
				bigIP := findAppliance(appliances, "BIG-IP")
				Expect(bigIP.VirtualMachines).To(HaveLen(1))
			})
		})

		When("filtered by a vm_id list expression", func() {
			// Given products on two VMs
			// When the list is filtered by a list of VM ids
			// Then the appliances of both VMs are returned and the shared product holds both
			It("should return appliances running on any of the given VMs", func() {
				// Arrange
				applianceFilter, err := vmfilter.ParseWithApplianceMap([]byte("vm_id in ['vm-1', 'vm-2']"))
				Expect(err).NotTo(HaveOccurred())

				// Act
				appliances, err := s.Appliance().List(ctx, applianceFilter)
				Expect(err).NotTo(HaveOccurred())

				// Assert
				Expect(appliances).To(HaveLen(4))
				dataSync := findAppliance(appliances, "DataSync")
				Expect(dataSync.VirtualMachines).To(HaveLen(2))
				Expect(dataSync.VirtualMachines).To(HaveKeyWithValue("vm-1", models.ApplianceVM{
					Name:       "edge-01",
					Confidence: models.ConfidenceHighLevel,
				}))
				Expect(dataSync.VirtualMachines).To(HaveKeyWithValue("vm-2", models.ApplianceVM{
					Name:       "edge-02",
					Confidence: models.ConfidenceHighLevel,
				}))
			})
		})

		When("filtered by a name expression", func() {
			// Given products with different names
			// When the list is filtered by one name
			// Then only that appliance is returned
			It("should return only the matching appliance", func() {
				// Arrange
				applianceFilter, err := vmfilter.ParseWithApplianceMap([]byte("name = 'DataSync'"))
				Expect(err).NotTo(HaveOccurred())

				// Act
				appliances, err := s.Appliance().List(ctx, applianceFilter)
				Expect(err).NotTo(HaveOccurred())

				// Assert
				Expect(appliances).To(HaveLen(1))
				Expect(appliances[0].Name).To(Equal("DataSync"))
			})
		})

		When("filtered by a vendor expression", func() {
			// Given products from different vendors
			// When the list is filtered by one vendor
			// Then only the appliances of that vendor are returned
			It("should return only appliances from that vendor", func() {
				// Arrange
				applianceFilter, err := vmfilter.ParseWithApplianceMap([]byte("vendor = 'F5'"))
				Expect(err).NotTo(HaveOccurred())

				// Act
				appliances, err := s.Appliance().List(ctx, applianceFilter)
				Expect(err).NotTo(HaveOccurred())

				// Assert
				Expect(appliances).To(HaveLen(1))
				Expect(appliances[0].Name).To(Equal("BIG-IP"))
			})
		})

		When("filtered by a version expression", func() {
			// Given products with different versions
			// When the list is filtered by one version
			// Then only the appliances of that version are returned
			It("should return only appliances with that version", func() {
				// Arrange
				applianceFilter, err := vmfilter.ParseWithApplianceMap([]byte("version = '17.1'"))
				Expect(err).NotTo(HaveOccurred())

				// Act
				appliances, err := s.Appliance().List(ctx, applianceFilter)
				Expect(err).NotTo(HaveOccurred())

				// Assert
				Expect(appliances).To(HaveLen(1))
				Expect(appliances[0].Name).To(Equal("BIG-IP"))
			})
		})
	})

	Context("Given appliance detection results", func() {
		newResult := func(vmID string, ruleID int64, conditions ...models.ConditionResult) models.DetectionResult {
			return models.DetectionResult{
				VirtualMachineID:   vmID,
				VirtualMachineName: vmID + "-name",
				RuleID:             ruleID,
				RuleName:           fmt.Sprintf("rule-%d", ruleID),
				RuleVendor:         "vendor",
				RuleCategory:       "category",
				RuleOsvVerdict:     models.OsvConditional,
				RuleConfidence:     models.ConfidenceHighLevel,
				Confidence:         models.ConfidenceMediumLevel,
				Status:             models.MatchedStatus,
				Conditions:         conditions,
			}
		}

		matched := func(name, description string) models.ConditionResult {
			return models.ConditionResult{
				Name:        name,
				Description: description,
				Status:      models.MatchedStatus,
				VMValue:     map[string]any{"guestId": "rhel9_64Guest"},
			}
		}

		notMatched := func(name, description string) models.ConditionResult {
			return models.ConditionResult{
				Name:        name,
				Description: description,
				Status:      models.NoMatchStatus,
			}
		}

		AfterEach(func() {
			_, err := s.Querier().ExecContext(ctx, `DELETE FROM appliance_results`)
			Expect(err).NotTo(HaveOccurred())
		})

		When("results are inserted", func() {
			// Given two VMs matched by rules with conditions
			// When the results are inserted and listed
			// Then there is one result per VM and rule, carrying its conditions
			It("should store and list one result per vm and rule", func() {
				// Act
				Expect(s.Appliance().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1,
						matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`),
						notMatched("disk_500", "disk_geometry_exact"),
					),
					newResult("vm-2", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
				})).To(Succeed())

				results, err := s.Appliance().ListResults(ctx, nil)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(2))

				first := results[0]
				Expect(first.VirtualMachineID).To(Equal("vm-1"))
				Expect(first.VirtualMachineName).To(Equal("vm-1-name"))
				Expect(first.RuleID).To(Equal(int64(1)))
				Expect(first.RuleName).To(Equal("rule-1"))
				Expect(first.RuleVendor).To(Equal("vendor"))
				Expect(first.RuleCategory).To(Equal("category"))
				Expect(first.RuleOsvVerdict).To(Equal(models.OsvConditional))
				Expect(first.RuleConfidence).To(Equal(models.ConfidenceHighLevel))
				Expect(first.Confidence).To(Equal(models.ConfidenceMediumLevel))
				Expect(first.Status).To(Equal(models.MatchedStatus))
				Expect(first.Conditions).To(Equal([]models.ConditionResult{
					notMatched("disk_500", "disk_geometry_exact"),
					matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`),
				}))

				Expect(results[1].VirtualMachineID).To(Equal("vm-2"))
				Expect(results[1].Conditions).To(HaveLen(1))
			})
		})

		When("a result carries no conditions", func() {
			// Given a result without conditions
			// When it is inserted
			// Then nothing is stored
			It("should not store a row", func() {
				// Act
				Expect(s.Appliance().InsertResults(ctx, []models.DetectionResult{
					{RuleID: 1, RuleName: "rule-1", Status: models.NotEvaluatedStatus},
				})).To(Succeed())

				results, err := s.Appliance().ListResults(ctx, nil)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(BeEmpty())
			})
		})

		When("a result is inserted twice without clearing", func() {
			// Given the same (vm, rule, condition) row written twice
			// When the second insert runs
			// Then the unique key rejects it
			It("should return an error", func() {
				// Arrange
				result := newResult("vm-1", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`))
				Expect(s.Appliance().InsertResults(ctx, []models.DetectionResult{result})).To(Succeed())

				// Act
				err := s.Appliance().InsertResults(ctx, []models.DetectionResult{result})

				// Assert
				Expect(err).To(HaveOccurred())
			})
		})

		When("results are cleared", func() {
			// Given stored results
			// When they are cleared twice
			// Then the table is empty and clearing stays idempotent
			It("should remove every row and be idempotent", func() {
				// Arrange
				Expect(s.Appliance().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
					newResult("vm-2", 2, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
				})).To(Succeed())

				// Act
				Expect(s.Appliance().ClearResults(ctx)).To(Succeed())
				Expect(s.Appliance().ClearResults(ctx)).To(Succeed())

				// Assert
				results, err := s.Appliance().ListResults(ctx, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(BeEmpty())
			})
		})

		When("clear and insert run in one transaction", func() {
			// Given stored results and a rollback
			// When the transaction fails after the clear
			// Then the previous results and not the new ones survive
			It("should keep the previous results on rollback", func() {
				// Arrange
				Expect(s.Appliance().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
				})).To(Succeed())

				expectedErr := fmt.Errorf("stop")

				// Act
				err := s.WithTx(ctx, func(txCtx context.Context) error {
					if err := s.Appliance().ClearResults(txCtx); err != nil {
						return err
					}

					if err := s.Appliance().InsertResults(txCtx, []models.DetectionResult{
						newResult("vm-2", 2, matched("disk_500", "disk_geometry_exact")),
					}); err != nil {
						return err
					}

					return expectedErr
				})

				// Assert
				Expect(err).To(MatchError(expectedErr))

				results, listErr := s.Appliance().ListResults(ctx, nil)
				Expect(listErr).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))
				Expect(results[0].VirtualMachineID).To(Equal("vm-1"))
			})
		})

		When("more results than one insert statement carries", func() {
			// Given one result with 600 conditions
			// When it is inserted
			// Then every condition is stored across the chunk boundary
			It("should store all rows", func() {
				// Arrange
				conditions := make([]models.ConditionResult, 0, 600)
				for i := int64(1); i <= 600; i++ {
					conditions = append(conditions, matched(fmt.Sprintf("condition-%d", i), fmt.Sprintf("CpuCount = %d", i)))
				}

				// Act
				Expect(s.Appliance().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1, conditions...),
				})).To(Succeed())

				results, err := s.Appliance().ListResults(ctx, nil)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))
				Expect(results[0].Conditions).To(HaveLen(600))
			})
		})

		When("results are listed with a filter", func() {
			// Given results for two rules
			// When the list is filtered by rule id
			// Then only that rule is returned
			It("should return only the matching rule", func() {
				// Arrange
				Expect(s.Appliance().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
					newResult("vm-2", 2, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
				})).To(Succeed())

				// Act
				results, err := s.Appliance().ListResults(ctx, sq.Eq{"rule_id": 2})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))
				Expect(results[0].RuleID).To(Equal(int64(2)))
			})
		})

		When("results are filtered by a condition column", func() {
			// Given one pair whose conditions disagree on the outcome
			// When the list is filtered by condition result
			// Then the pair is returned with only the conditions that matched the filter
			It("should keep the pair and trim its conditions", func() {
				// Arrange
				Expect(s.Appliance().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1,
						matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`),
						notMatched("disk_500", "disk_geometry_exact"),
					),
				})).To(Succeed())

				// Act
				results, err := s.Appliance().ListResults(ctx, sq.Eq{"condition_result": models.MatchedStatus})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))
				Expect(results[0].Conditions).To(HaveLen(1))
				Expect(results[0].Conditions[0].Name).To(Equal("os_rhel"))
			})
		})

		When("results are paginated", func() {
			// Given three (vm, rule) pairs with two conditions each
			// When a page of one pair is requested
			// Then the result is not split across pages
			It("should paginate over pairs and keep each result whole", func() {
				// Arrange
				Expect(s.Appliance().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`), matched("disk_500", "disk_geometry_exact")),
					newResult("vm-1", 2, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`), matched("disk_500", "disk_geometry_exact")),
					newResult("vm-2", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`), matched("disk_500", "disk_geometry_exact")),
				})).To(Succeed())

				// Act
				results, err := s.Appliance().ListResults(ctx, nil,
					store.WithOrderBy("rule_id DESC"),
					store.WithLimit(1),
					store.WithOffset(1),
				)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))
				Expect(results[0].VirtualMachineID).To(Equal("vm-1"))
				Expect(results[0].RuleID).To(Equal(int64(1)))
				Expect(results[0].Conditions).To(HaveLen(2))
			})
		})
	})
})
