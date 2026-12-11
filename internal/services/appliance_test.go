package services_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
)

var _ = Describe("ApplianceService", Ordered, func() {
	var (
		ctx    context.Context
		pool   *store.Pool
		st     *store.Store
		sqlDB  *sql.DB
		srv    *services.ApplianceService
		tmpDir string
	)

	BeforeAll(func() {
		ctx = context.Background()

		var err error
		tmpDir, err = os.MkdirTemp("", "appliance-service-test-*")
		Expect(err).NotTo(HaveOccurred())

		pool = store.NewPool(5 * time.Minute)

		mainDB, err := pool.NewDatabase(store.MainDatabaseID, filepath.Join(tmpDir, "agent.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		Expect(mainDB.Migrate(ctx, migrations.RunMain)).To(Succeed())
		pool.Add(mainDB)

		mainSt, err := mainDB.Store()
		Expect(err).NotTo(HaveOccurred())

		rulesSrv, err := services.NewApplianceRulesService(mainSt)
		Expect(err).NotTo(HaveOccurred())

		dbPath := filepath.Join(tmpDir, "collection.duckdb")
		db, err := pool.NewDatabase("collection", dbPath, time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())

		Expect(db.Migrate(ctx, func(ctx context.Context, d *sql.DB) error {
			sqlDB = d
			s, err := db.Store()
			if err != nil {
				return err
			}
			if err := duckdb_parser.New(s.Querier(), nil).Init(); err != nil {
				return err
			}
			return migrations.RunCollection(ctx, d, "collection")
		})).To(Succeed())

		st, err = db.Store()
		Expect(err).NotTo(HaveOccurred())

		srv, err = services.NewApplianceService(st, rulesSrv)
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		pool.Close()
		if tmpDir != "" {
			_ = os.RemoveAll(tmpDir)
		}
	})

	Context("Given a collection with detection results", func() {
		BeforeEach(func() {
			_, err := sqlDB.ExecContext(ctx, `
				INSERT INTO vinfo ("VM ID", "VM", "Powerstate", "Cluster", "Memory", "Template", "guest_apps")
				VALUES
					('vm-1', 'edge-01', 'poweredOn', 'cluster-a', 4096, false, '[]'),
					('vm-2', 'edge-02', 'poweredOn', 'cluster-a', 4096, false, '[]')
			`)
			Expect(err).NotTo(HaveOccurred())

			_, err = sqlDB.ExecContext(ctx, `
				INSERT INTO appliance_rule_results (
					vm_id, vm_name, rule_id, rule_name, rule_vendor, rule_category, rule_kind,
					rule_min_matched, rule_confidence, rule_osv_verdict, result,
					computed_confidence, matched_conditions, total_conditions
				)
				VALUES
					('vm-1', 'edge-01', 1, 'DataSync', 'AWS', 'backup', 1, 1, 3, 2, 1, 3, 1, 1),
					('vm-2', 'edge-02', 2, 'BIG-IP', 'F5', 'load_balancer', 1, 1, 2, 0, 1, 2, 1, 1)
			`)
			Expect(err).NotTo(HaveOccurred())
		})

		AfterEach(func() {
			_, err := sqlDB.ExecContext(ctx, `DELETE FROM appliance_rule_results`)
			Expect(err).NotTo(HaveOccurred())

			_, err = sqlDB.ExecContext(ctx, `DELETE FROM vinfo`)
			Expect(err).NotTo(HaveOccurred())
		})

		When("appliances are listed without a filter", func() {
			// Given two VMs, each matched by one rule
			// When the appliance list is requested without a filter
			// Then both appliances are returned with their VM, ordered by name
			It("should return all appliances with their VMs", func() {
				// Act
				appliances, _, err := srv.List(ctx, services.ApplianceListParams{Expression: ""})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(appliances).To(HaveLen(2))

				Expect(appliances[0].RuleID).To(Equal(int64(2)))
				Expect(appliances[0].Name).To(Equal("BIG-IP"))
				Expect(appliances[0].Vendor).To(Equal("F5"))
				Expect(appliances[0].Category).To(Equal("load_balancer"))
				Expect(appliances[0].Confidence).To(Equal(models.ConfidenceMediumLevel))
				Expect(appliances[0].OsvVerdict).To(Equal(models.OsvBlocked))
				Expect(appliances[0].VirtualMachines).To(HaveLen(1))
				Expect(appliances[0].VirtualMachines[0].ID).To(Equal("vm-2"))
				Expect(appliances[0].VirtualMachines[0].Name).To(Equal("edge-02"))
				Expect(appliances[0].VirtualMachines[0].Labels).To(BeEmpty())
				Expect(appliances[0].VirtualMachines[0].Groups).To(BeEmpty())
				Expect(appliances[0].VirtualMachines[0].MatchingRules).To(Equal([]models.ApplianceMatchingRule{
					{RuleID: 2, Name: "BIG-IP"},
				}))

				Expect(appliances[1].RuleID).To(Equal(int64(1)))
				Expect(appliances[1].Name).To(Equal("DataSync"))
				Expect(appliances[1].Confidence).To(Equal(models.ConfidenceHighLevel))
				Expect(appliances[1].VirtualMachines).To(HaveLen(1))
				Expect(appliances[1].VirtualMachines[0].ID).To(Equal("vm-1"))
				Expect(appliances[1].VirtualMachines[0].Confidence).To(Equal(models.ConfidenceHighLevel))
			})
		})

		When("appliances are listed with a vm_id expression", func() {
			// Given two VMs with different appliances
			// When the list is filtered by the id of the first VM
			// Then only the appliance of that VM is returned
			It("should return only appliances on that VM", func() {
				// Act
				appliances, _, err := srv.List(ctx, services.ApplianceListParams{Expression: "vm_id in ['vm-1']"})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(appliances).To(HaveLen(1))
				Expect(appliances[0].Name).To(Equal("DataSync"))
			})
		})

		When("appliances are listed with a vm_name expression", func() {
			// Given two VMs with different appliances
			// When the list is filtered by the name of the second VM
			// Then only the appliance of that VM is returned
			It("should return only appliances on that VM", func() {
				// Act
				appliances, _, err := srv.List(ctx, services.ApplianceListParams{Expression: "vm_name = 'edge-02'"})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(appliances).To(HaveLen(1))
				Expect(appliances[0].Name).To(Equal("BIG-IP"))
			})
		})

		When("appliances are listed with a name expression", func() {
			// Given two appliances
			// When the list is filtered by one appliance name
			// Then only that appliance is returned
			It("should return only the matching appliance", func() {
				// Act
				appliances, _, err := srv.List(ctx, services.ApplianceListParams{Expression: "name = 'DataSync'"})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(appliances).To(HaveLen(1))
				Expect(appliances[0].Name).To(Equal("DataSync"))
			})
		})

		When("appliances are listed with a vendor expression", func() {
			// Given two appliances from different vendors
			// When the list is filtered by one vendor
			// Then only the appliance of that vendor is returned
			It("should return only appliances from that vendor", func() {
				// Act
				appliances, _, err := srv.List(ctx, services.ApplianceListParams{Expression: "vendor = 'F5'"})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(appliances).To(HaveLen(1))
				Expect(appliances[0].Name).To(Equal("BIG-IP"))
			})
		})

		When("appliances are listed with a category expression", func() {
			// Given two appliances in different categories
			// When the list is filtered by one category
			// Then only the appliance of that category is returned
			It("should return only appliances in that category", func() {
				// Act
				appliances, _, err := srv.List(ctx, services.ApplianceListParams{Expression: "category = 'load_balancer'"})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(appliances).To(HaveLen(1))
				Expect(appliances[0].Name).To(Equal("BIG-IP"))
			})
		})

		When("appliances are listed with a rule_id expression", func() {
			// Given two appliances detected by different rules
			// When the list is filtered by one rule id
			// Then only the appliance of that rule is returned
			It("should return only the appliance of that rule", func() {
				// Act
				appliances, _, err := srv.List(ctx, services.ApplianceListParams{Expression: "rule_id = 1"})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(appliances).To(HaveLen(1))
				Expect(appliances[0].Name).To(Equal("DataSync"))
			})
		})

		When("appliances are listed with a combined expression", func() {
			// Given two appliances
			// When the list is filtered by vendor and category at once
			// Then only the appliance that satisfies both is returned
			It("should return only appliances matching both conditions", func() {
				// Act
				appliances, _, err := srv.List(ctx, services.ApplianceListParams{Expression: "vendor = 'AWS' and category = 'backup'"})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(appliances).To(HaveLen(1))
				Expect(appliances[0].Name).To(Equal("DataSync"))
			})
		})

		When("appliances are listed with a result expression", func() {
			// Given two appliances, both detected
			// When the list is filtered by a verdict neither of them has
			// Then the list is empty
			It("should return no appliance when no result matches", func() {
				// Act
				appliances, _, err := srv.List(ctx, services.ApplianceListParams{Expression: "result = 2"})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(appliances).To(BeEmpty())
			})
		})
	})

	Context("Given a collection with a rule that did not run", func() {
		BeforeEach(func() {
			_, err := sqlDB.ExecContext(ctx, `
				INSERT INTO vinfo ("VM ID", "VM", "Powerstate", "Cluster", "Memory", "Template", "guest_apps")
				VALUES
					('vm-1', 'edge-01', 'poweredOn', 'cluster-a', 4096, false, '[]'),
					('vm-3', 'edge-03', 'poweredOn', 'cluster-a', 4096, false, '[]')
			`)
			Expect(err).NotTo(HaveOccurred())

			_, err = sqlDB.ExecContext(ctx, `
				INSERT INTO appliance_rule_results (
					vm_id, vm_name, rule_id, rule_name, rule_vendor, rule_category, rule_kind,
					rule_min_matched, rule_confidence, rule_osv_verdict, result,
					computed_confidence, matched_conditions, total_conditions
				)
				VALUES
					('vm-1', 'edge-01', 1, 'DataSync', 'AWS', 'backup', 1, 1, 3, 2, 1, 3, 1, 1),
					('vm-3', 'edge-03', 3, 'SkippedApp', 'Acme', 'monitoring', 1, 1, 3, 3, 4, 0, 0, 0)
			`)
			Expect(err).NotTo(HaveOccurred())
		})

		AfterEach(func() {
			_, err := sqlDB.ExecContext(ctx, `DELETE FROM appliance_rule_results`)
			Expect(err).NotTo(HaveOccurred())

			_, err = sqlDB.ExecContext(ctx, `DELETE FROM vinfo`)
			Expect(err).NotTo(HaveOccurred())
		})

		// Given a matched appliance and a rule that was skipped
		// When the appliances are listed
		// Then the skipped rule is part of the snapshot view
		It("should include the skipped rule when every result is listed", func() {
			// Act
			appliances, _, err := srv.List(ctx, services.ApplianceListParams{Expression: ""})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(appliances).To(HaveLen(2))
			Expect(appliances[1].Name).To(Equal("SkippedApp"))
			Expect(appliances[1].VirtualMachines[0].Confidence).To(Equal(models.NoConfidence))
		})

		// Given a matched appliance and a rule that was skipped
		// When the matched appliances are listed
		// Then the skipped rule is left out
		It("should leave the skipped rule out when only matched appliances are listed", func() {
			// Act
			appliances, _, err := srv.ListMatchedAppliances(ctx, services.ApplianceListParams{Expression: ""})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(appliances).To(HaveLen(1))
			Expect(appliances[0].Name).To(Equal("DataSync"))
		})

		// Given a matched appliance and a rule that was skipped
		// When the matched appliances are listed with an expression
		// Then the expression narrows the matched rows only
		It("should apply the expression on top of the matched verdict", func() {
			// Act
			appliances, _, err := srv.ListMatchedAppliances(ctx, services.ApplianceListParams{Expression: "name = 'SkippedApp'"})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(appliances).To(BeEmpty())
		})
	})

	Context("Given a collection where appliances span several VMs", func() {
		BeforeEach(func() {
			_, err := sqlDB.ExecContext(ctx, `
				INSERT INTO vinfo ("VM ID", "VM", "Powerstate", "Cluster", "Memory", "Template", "guest_apps")
				VALUES
					('vm-1', 'edge-01', 'poweredOn', 'cluster-a', 4096, false, '[]'),
					('vm-2', 'edge-02', 'poweredOn', 'cluster-a', 4096, false, '[]'),
					('vm-3', 'edge-03', 'poweredOn', 'cluster-a', 4096, false, '[]')
			`)
			Expect(err).NotTo(HaveOccurred())

			_, err = sqlDB.ExecContext(ctx, `
				INSERT INTO appliance_rule_results (
					vm_id, vm_name, rule_id, rule_name, rule_vendor, rule_category, rule_kind,
					rule_min_matched, rule_confidence, rule_osv_verdict, result,
					computed_confidence, matched_conditions, total_conditions
				)
				VALUES
					('vm-1', 'edge-01', 1, 'DataSync', 'AWS', 'backup', 1, 1, 3, 2, 1, 3, 1, 1),
					('vm-2', 'edge-02', 1, 'DataSync', 'AWS', 'backup', 1, 1, 3, 2, 1, 2, 1, 1),
					('vm-1', 'edge-01', 2, 'BIG-IP', 'F5', 'load_balancer', 1, 1, 3, 0, 1, 1, 1, 1),
					('vm-3', 'edge-03', 3, 'Oracle DB', 'Oracle', 'database', 1, 1, 3, 1, 1, 3, 1, 1)
			`)
			Expect(err).NotTo(HaveOccurred())
		})

		AfterEach(func() {
			_, err := sqlDB.ExecContext(ctx, `DELETE FROM appliance_rule_results`)
			Expect(err).NotTo(HaveOccurred())

			_, err = sqlDB.ExecContext(ctx, `DELETE FROM vinfo`)
			Expect(err).NotTo(HaveOccurred())
		})

		// Given three appliances, one of them on two VMs
		// When the appliances are listed without a sort
		// Then the list is ordered by name and every VM is decorated
		It("should list the appliances by name with their VMs", func() {
			// Act
			appliances, total, err := srv.List(ctx, services.ApplianceListParams{})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(total).To(Equal(3))
			Expect(appliances).To(HaveLen(3))
			Expect(appliances[0].Name).To(Equal("BIG-IP"))
			Expect(appliances[1].Name).To(Equal("DataSync"))
			Expect(appliances[2].Name).To(Equal("Oracle DB"))

			Expect(appliances[1].Confidence).To(Equal(models.ConfidenceHighLevel))
			Expect(appliances[1].VirtualMachines).To(HaveLen(2))
			Expect(appliances[1].VirtualMachines[0].ID).To(Equal("vm-1"))
			Expect(appliances[1].VirtualMachines[0].Confidence).To(Equal(models.ConfidenceHighLevel))
			Expect(appliances[1].VirtualMachines[0].Labels).To(BeEmpty())
			Expect(appliances[1].VirtualMachines[0].Groups).To(BeEmpty())
			Expect(appliances[1].VirtualMachines[0].MatchingRules).To(ConsistOf(
				models.ApplianceMatchingRule{RuleID: 1, Name: "DataSync"},
			))
			Expect(appliances[1].VirtualMachines[1].ID).To(Equal("vm-2"))
			Expect(appliances[1].VirtualMachines[1].Confidence).To(Equal(models.ConfidenceMediumLevel))
		})

		// Given three appliances with different confidences, verdicts and VM counts
		// When the list is sorted by each of those fields
		// Then the order follows the requested field
		It("should sort the appliances by the requested field", func() {
			// Act
			byVMCount, _, err := srv.List(ctx, services.ApplianceListParams{
				Sort: []services.SortField{{Field: "vmCount", Desc: true}},
			})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(byVMCount[0].Name).To(Equal("DataSync"))
			Expect(byVMCount[0].VirtualMachines).To(HaveLen(2))
			// Equal counts fall back to the rule id.
			Expect(byVMCount[1].Name).To(Equal("BIG-IP"))
			Expect(byVMCount[2].Name).To(Equal("Oracle DB"))

			// Act
			byConfidence, _, err := srv.List(ctx, services.ApplianceListParams{
				Sort: []services.SortField{{Field: "confidence", Desc: true}},
			})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(byConfidence[0].Name).To(Equal("DataSync"))
			Expect(byConfidence[1].Name).To(Equal("Oracle DB"))
			Expect(byConfidence[2].Name).To(Equal("BIG-IP"))

			// Act
			byReadiness, _, err := srv.List(ctx, services.ApplianceListParams{
				Sort: []services.SortField{{Field: "migrationReadiness"}},
			})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(byReadiness[0].Name).To(Equal("DataSync"))
			Expect(byReadiness[0].OsvVerdict).To(Equal(models.OsvSupported))
			Expect(byReadiness[1].Name).To(Equal("Oracle DB"))
			Expect(byReadiness[1].OsvVerdict).To(Equal(models.OsvConditional))
			Expect(byReadiness[2].Name).To(Equal("BIG-IP"))
			Expect(byReadiness[2].OsvVerdict).To(Equal(models.OsvBlocked))
		})

		// Given three appliances matching different VMs
		// When the list is filtered
		// Then the total covers the appliances the filter selects
		It("should report the total of the filtered appliances", func() {
			// Act
			filtered, total, err := srv.List(ctx, services.ApplianceListParams{
				Expression: "vm_id in ['vm-1']",
			})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(total).To(Equal(2))
			Expect(filtered).To(HaveLen(2))
			Expect(filtered[0].Name).To(Equal("BIG-IP"))
			Expect(filtered[0].VirtualMachines).To(HaveLen(1))
			Expect(filtered[1].Name).To(Equal("DataSync"))
			Expect(filtered[1].VirtualMachines).To(HaveLen(1))

			// Act
			_, total, err = srv.List(ctx, services.ApplianceListParams{Expression: "vendor = 'AWS'"})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(total).To(Equal(1))
		})
	})

	When("the collection has no detection results", func() {
		// Given a collection without any detection result
		// When the appliance list is requested
		// Then the list is empty and no error is returned
		It("should return an empty list", func() {
			// Act
			appliances, _, err := srv.List(ctx, services.ApplianceListParams{Expression: ""})

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(appliances).To(BeEmpty())
		})
	})

	When("the filter expression is invalid", func() {
		// Given a collection
		// When the list is filtered by an attribute the appliance model does not have
		// Then an invalid filter error is returned
		It("should return an invalid filter error", func() {
			// Act
			_, _, err := srv.List(ctx, services.ApplianceListParams{Expression: "invalid_field = 'x'"})

			// Assert
			Expect(err).To(HaveOccurred())
			Expect(srvErrors.IsInvalidFilterError(err)).To(BeTrue())
		})
	})

	Context("Given the detection queue", func() {
		AfterEach(func() {
			_, err := sqlDB.ExecContext(ctx, `DELETE FROM appliance_rules_detect`)
			Expect(err).NotTo(HaveOccurred())
		})

		// Given an empty detection queue
		// When two rules are added
		// Then they are consumed in the order they were added
		It("should add and consume rules in order", func() {
			Expect(srv.AddRuleToDetect(ctx, 9)).To(Succeed())
			Expect(srv.AddRuleToDetect(ctx, 3)).To(Succeed())

			ruleID, found, err := srv.NextRuleToDetect(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(ruleID).To(Equal(int64(9)))

			ruleID, found, err = srv.NextRuleToDetect(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(ruleID).To(Equal(int64(3)))

			_, found, err = srv.NextRuleToDetect(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeFalse())
		})
	})
})
