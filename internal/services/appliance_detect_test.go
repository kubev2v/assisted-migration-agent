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

var _ = Describe("ApplianceServiceDetect", Ordered, func() {
	const (
		ruleName = "test-rule"
		vmID     = "vm-1"
	)

	var (
		ctx       context.Context
		pool      *store.Pool
		sqlDB     *sql.DB
		mainStore *store.Store
		rulesSrv  *services.ApplianceRulesService
		srv       *services.ApplianceService
		tmpDir    string
	)

	BeforeAll(func() {
		ctx = context.Background()

		var err error
		tmpDir, err = os.MkdirTemp("", "appliance-detect-test-*")
		Expect(err).NotTo(HaveOccurred())

		pool = store.NewPool(5 * time.Minute)

		db, err := pool.NewDatabase("collection", filepath.Join(tmpDir, "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).To(BeNil())
		mainDB, err := pool.NewDatabase(store.MainDatabaseID, filepath.Join(tmpDir, "agent.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())

		Expect(mainDB.Migrate(ctx, migrations.RunMain)).To(Succeed())
		pool.Add(mainDB)

		mainStore, err = mainDB.Store()
		Expect(err).NotTo(HaveOccurred())

		rulesSrv, err = services.NewApplianceRulesService(mainStore)
		Expect(err).NotTo(HaveOccurred())

		Expect(db.Migrate(ctx, func(mCtx context.Context, d *sql.DB) error {
			sqlDB = d
			s, sErr := db.Store()
			if sErr != nil {
				return sErr
			}
			if pErr := duckdb_parser.New(s.Querier(), nil).Init(); pErr != nil {
				return pErr
			}
			return migrations.RunCollection(mCtx, d, "collection")
		})).To(Succeed())

		st, err := db.Store()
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

	createRule := func(rule models.Rule) models.Rule {
		created, err := rulesSrv.Create(ctx, rule)
		Expect(err).NotTo(HaveOccurred())

		return created
	}

	// clearRules empties the rule tables in the main database. Children go first
	// because DuckDB has no cascading deletes and the tables carry no foreign keys.
	clearRules := func() {
		for _, statement := range []string{
			`DELETE FROM disk_geometry_condition`,
			`DELETE FROM rule_conditions`,
			`DELETE FROM rules`,
		} {
			_, err := mainStore.Querier().ExecContext(ctx, statement)
			Expect(err).NotTo(HaveOccurred())
		}
	}

	// matchedCondition and unmatchedCondition describe one condition of a result.
	// Detection reports every condition of the rule, matched or not, and the tier
	// follows from the condition name, so the tests spell both out.
	matchedCondition := func(name, description string, tier int, attributes models.VMEvaluatedAttributes) models.ConditionResult {
		return models.ConditionResult{
			Name:        name,
			Description: description,
			Tier:        tier,
			Status:      models.MatchedStatus,
			VMValue:     attributes,
		}
	}

	unmatchedCondition := func(name, description string, tier int, attributes models.VMEvaluatedAttributes) models.ConditionResult {
		return models.ConditionResult{
			Name:        name,
			Description: description,
			Tier:        tier,
			Status:      models.NoMatchStatus,
			VMValue:     attributes,
		}
	}

	// diskCondition spells out the evidence a disk geometry condition reports back:
	// the disk sizes the VM carries, which the seeded VM provides.
	diskCondition := func(description string, status models.StatusType) models.ConditionResult {
		return models.ConditionResult{
			Name:        "disk_geometry",
			Description: description,
			Tier:        5,
			Status:      status,
			VMValue:     models.VMEvaluatedAttributes{"disks": []int64{2048, 4096}},
		}
	}

	Context("Given a collection seeded with a single VM", func() {
		BeforeEach(func() {
			_, err := sqlDB.ExecContext(ctx, `
				INSERT INTO vinfo ("VM ID", "VM", "Annotation", "OS according to the configuration file", "NICs")
				VALUES (?, 'web-01', 'web annotation', 'Red Hat Enterprise Linux 9 (64-bit)', 2)
			`, vmID)
			Expect(err).NotTo(HaveOccurred())

			_, err = sqlDB.ExecContext(ctx, `
				INSERT INTO vm_vapp_products (vm_id, key, name) VALUES (?, 1, 'Panorama')
			`, vmID)
			Expect(err).NotTo(HaveOccurred())

			_, err = sqlDB.ExecContext(ctx, `
				INSERT INTO vdisk ("VM ID", "Disk Key", "Capacity MiB") VALUES (?, '0', 2048)
			`, vmID)
			Expect(err).NotTo(HaveOccurred())

			_, err = sqlDB.ExecContext(ctx, `
				INSERT INTO vdisk ("VM ID", "Disk Key", "Capacity MiB") VALUES (?, '1', 4096)
			`, vmID)
			Expect(err).NotTo(HaveOccurred())
		})

		AfterEach(func() {
			clearRules()

			_, err := sqlDB.ExecContext(ctx, `DELETE FROM vm_vapp_products`)
			Expect(err).NotTo(HaveOccurred())

			_, err = sqlDB.ExecContext(ctx, `DELETE FROM vdisk`)
			Expect(err).NotTo(HaveOccurred())

			_, err = sqlDB.ExecContext(ctx, `DELETE FROM vinfo`)
			Expect(err).NotTo(HaveOccurred())
		})

		DescribeTable("evaluates nested virtualization from the collection",
			func(saved any, usedValue bool, expression string, expected models.StatusType) {
				_, err := sqlDB.ExecContext(ctx, `UPDATE vinfo SET nested_hv = ? WHERE "VM ID" = ?`, saved, vmID)
				Expect(err).NotTo(HaveOccurred())

				rule := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{Name: "nested_hv", Expression: expression}},
				})

				results, err := srv.Detect(ctx, "", "")
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))
				Expect(results[0].RuleID).To(Equal(rule.ID))
				Expect(results[0].Status).To(Equal(expected))
				Expect(results[0].Conditions).To(ConsistOf(models.ConditionResult{
					Name:        "nested_hv",
					Status:      expected,
					Description: expression,
					Tier:        5,
					VMValue:     models.VMEvaluatedAttributes{"nested_hv": usedValue},
				}))
			},
			Entry("matches enabled", true, true, "nested_hv = true", models.MatchedStatus),
			Entry("matches disabled", false, false, "nested_hv = false", models.MatchedStatus),
			Entry("distinguishes disabled from enabled", false, false, "nested_hv = true", models.NoMatchStatus),
			Entry("uses false for an enabled check on an older VM", nil, false, "nested_hv = true", models.NoMatchStatus),
			Entry("uses false for a disabled check on an older VM", nil, false, "nested_hv = false", models.MatchedStatus),
		)

		Context("When the rule is inactive", func() {
			// Given a rule the VM would be detected by, and the rule is deactivated
			// When detection runs
			// Then the rule is recorded as skipped, so the snapshot accounts for it
			It("returns a skipped result for a rule that would have detected the VM", func() {
				// Arrange
				rule := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{Name: "annotation", Expression: `name = "web-01"`}},
				})
				Expect(rulesSrv.Activate(ctx, rule.ID, false)).To(Succeed())

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))
				Expect(results[0].VirtualMachineID).To(Equal("vm-1"))
				Expect(results[0].RuleID).To(Equal(rule.ID))
				Expect(results[0].Status).To(Equal(models.SkippedStatus))
				Expect(results[0].Confidence).To(Equal(models.NoConfidence))
				Expect(results[0].Conditions).To(BeEmpty())
			})

			// Given a rule the VM would not be detected by, and the rule is deactivated
			// When detection runs
			// Then the deactivated rule is recorded as skipped
			It("returns a skipped result for a rule that would have reported the VM as not detected", func() {
				// Arrange
				rule := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{Name: "annotation", Expression: `name = "db-01"`}},
				})
				Expect(rulesSrv.Activate(ctx, rule.ID, false)).To(Succeed())

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))
				Expect(results[0].VirtualMachineID).To(Equal("vm-1"))
				Expect(results[0].RuleID).To(Equal(rule.ID))
				Expect(results[0].Status).To(Equal(models.SkippedStatus))
				Expect(results[0].Conditions).To(BeEmpty())
			})

			// Given a deactivated rule that detects the VM
			// When the rule is activated again and detection runs
			// Then the rule reports the VM as detected
			It("returns the VM once the rule is activated again", func() {
				// Arrange
				const expression = `name = "web-01"`
				rule := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{Name: "annotation", Expression: expression}},
				})
				Expect(rulesSrv.Activate(ctx, rule.ID, false)).To(Succeed())

				// Act
				Expect(rulesSrv.Activate(ctx, rule.ID, true)).To(Succeed())
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(ConsistOf(models.DetectionResult{
					VirtualMachineID:   vmID,
					VirtualMachineName: "web-01",
					RuleID:             rule.ID,
					RuleName:           ruleName,
					RuleVendor:         "Test",
					RuleCategory:       "Test",
					RuleKind:           models.CustomRule,
					RuleMinMatches:     1,
					RuleOsvVerdict:     models.OsvUnknown,
					Conditions:         []models.ConditionResult{matchedCondition("annotation", expression, 2, models.VMEvaluatedAttributes{"name": "web-01"})},
					RuleConfidence:     models.ConfidenceHighLevel,
					Confidence:         models.ConfidenceHighLevel,
					Status:             models.MatchedStatus,
				}))
			})

			// Given a deactivated rule and an active rule that detects the VM
			// When detection runs
			// Then the active rule reports a match and the deactivated one is skipped
			It("reports the active rule as matched and the inactive one as skipped", func() {
				// Arrange
				inactive := createRule(models.Rule{
					Active:     true,
					Name:       "inactive-rule",
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{Name: "annotation", Expression: `name = "web-01"`}},
				})
				Expect(rulesSrv.Activate(ctx, inactive.ID, false)).To(Succeed())

				createRule(models.Rule{
					Active:     true,
					Name:       "active-rule",
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{Name: "annotation", Expression: `name = "web-01"`}},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(2))

				Expect(results[0].RuleName).To(Equal("active-rule"))
				Expect(results[0].Status).To(Equal(models.MatchedStatus))

				Expect(results[1].RuleName).To(Equal("inactive-rule"))
				Expect(results[1].Status).To(Equal(models.SkippedStatus))
				Expect(results[1].Conditions).To(BeEmpty())
			})
		})

		Context("When the rule has an expression condition", func() {
			// Given a rule with one expression condition and a VM the expression matches
			// When detection runs
			// Then the VM is reported as detected with the condition name that matched
			DescribeTable("returns a matched result when the expression matches",
				func(expression string, attributes models.VMEvaluatedAttributes) {
					// Arrange
					created := createRule(models.Rule{
						Active:     true,
						Name:       ruleName,
						Vendor:     "Test",
						Category:   "Test",
						OsvVerdict: models.OsvUnknown,
						Confidence: models.ConfidenceHighLevel,
						MinMatches: 1,
						Conditions: []any{models.ConditionInput{Name: "annotation", Expression: expression}},
					})

					// Act
					results, err := srv.Detect(ctx, "", "")

					// Assert
					Expect(err).NotTo(HaveOccurred())
					Expect(results).To(ConsistOf(models.DetectionResult{
						VirtualMachineID:   vmID,
						VirtualMachineName: "web-01",
						RuleID:             created.ID,
						RuleName:           ruleName,
						RuleCategory:       "Test",
						RuleKind:           models.CustomRule,
						RuleMinMatches:     1,
						RuleVendor:         "Test",
						RuleOsvVerdict:     models.OsvUnknown,
						Conditions:         []models.ConditionResult{matchedCondition("annotation", expression, 2, attributes)},
						RuleConfidence:     models.ConfidenceHighLevel,
						Confidence:         models.ConfidenceHighLevel,
						Status:             models.MatchedStatus,
					}))
				},
				Entry("equal", `name = "web-01"`, models.VMEvaluatedAttributes{"name": "web-01"}),
				Entry("not equal", `name != "db-01"`, models.VMEvaluatedAttributes{"name": "web-01"}),
				Entry("greater or equal", `nic_count >= 2`, models.VMEvaluatedAttributes{"nic_count": int32(2)}),
				Entry("less", `nic_count < 5`, models.VMEvaluatedAttributes{"nic_count": int32(2)}),
				Entry("product name", `vapp_product = "Panorama"`, models.VMEvaluatedAttributes{"vapp_product": "Panorama"}),
				Entry("guest id", `guest_id ~ /^Red Hat/`, models.VMEvaluatedAttributes{"guest_id": "Red Hat Enterprise Linux 9 (64-bit)"}),
				Entry("regex", `name ~ /^web-/`, models.VMEvaluatedAttributes{"name": "web-01"}),
				Entry("negated regex", `name !~ /^db-/`, models.VMEvaluatedAttributes{"name": "web-01"}),
				Entry("in", `name in ["db-01", "web-01"]`, models.VMEvaluatedAttributes{"name": "web-01"}),
				Entry("not in", `name not in ["db-01"]`, models.VMEvaluatedAttributes{"name": "web-01"}),
				Entry("and", `name = "web-01" and nic_count = 2`, models.VMEvaluatedAttributes{"name": "web-01", "nic_count": int32(2)}),
				Entry("or", `name = "db-01" or nic_count = 2`, models.VMEvaluatedAttributes{"name": "web-01", "nic_count": int32(2)}),
				Entry("parentheses", `(name = "db-01" or name = "web-01") and nic_count = 2`, models.VMEvaluatedAttributes{"name": "web-01", "nic_count": int32(2)}),
			)

			// Given a rule with one expression condition and a VM the expression does not match
			// When detection runs
			// Then the VM is reported as not detected with no matched condition
			DescribeTable("returns a no-match result when the expression does not match",
				func(expression string, attributes models.VMEvaluatedAttributes) {
					// Arrange
					created := createRule(models.Rule{
						Active:     true,
						Name:       ruleName,
						Vendor:     "Test",
						Category:   "Test",
						OsvVerdict: models.OsvUnknown,
						Confidence: models.ConfidenceHighLevel,
						MinMatches: 1,
						Conditions: []any{models.ConditionInput{Name: "annotation", Expression: expression}},
					})

					// Act
					results, err := srv.Detect(ctx, "", "")

					// Assert
					Expect(err).NotTo(HaveOccurred())
					Expect(results).To(ConsistOf(models.DetectionResult{
						VirtualMachineID:   vmID,
						VirtualMachineName: "web-01",
						RuleID:             created.ID,
						RuleName:           ruleName,
						RuleCategory:       "Test",
						RuleKind:           models.CustomRule,
						RuleMinMatches:     1,
						RuleVendor:         "Test",
						RuleOsvVerdict:     models.OsvUnknown,
						RuleConfidence:     models.ConfidenceHighLevel,
						Conditions:         []models.ConditionResult{unmatchedCondition("annotation", expression, 2, attributes)},
						Confidence:         models.NoConfidence,
						Status:             models.NoMatchStatus,
					}))
				},
				Entry("equal with a different value", `name = "db-01"`, models.VMEvaluatedAttributes{"name": "web-01"}),
				Entry("greater", `nic_count > 2`, models.VMEvaluatedAttributes{"nic_count": int32(2)}),
				Entry("less or equal", `nic_count <= 1`, models.VMEvaluatedAttributes{"nic_count": int32(2)}),
				Entry("product name with a different value", `vapp_product = "NSX"`, models.VMEvaluatedAttributes{"vapp_product": "Panorama"}),
				Entry("regex that does not match", `name ~ /^db-/`, models.VMEvaluatedAttributes{"name": "web-01"}),
				Entry("in without a match", `name in ["db-01", "api-01"]`, models.VMEvaluatedAttributes{"name": "web-01"}),
				Entry("not in with a match", `name not in ["db-01", "web-01"]`, models.VMEvaluatedAttributes{"name": "web-01"}),
				Entry("and with one mismatch", `name = "web-01" and nic_count = 5`, models.VMEvaluatedAttributes{"name": "web-01", "nic_count": int32(2)}),
				Entry("or without a match", `name = "db-01" or nic_count = 5`, models.VMEvaluatedAttributes{"name": "web-01", "nic_count": int32(2)}),
			)

			// Given a rule whose expression spells the attribute in lower case
			// When detection runs
			// Then the VM is reported as detected, because attribute names are case insensitive
			It("returns a matched result when the expression uses a lower-case field name", func() {
				// Arrange
				created := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{Name: "annotation", Expression: `name = "web-01"`}},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(ConsistOf(models.DetectionResult{
					VirtualMachineID:   vmID,
					VirtualMachineName: "web-01",
					RuleID:             created.ID,
					RuleConfidence:     models.ConfidenceHighLevel,
					RuleVendor:         "Test",
					RuleOsvVerdict:     models.OsvUnknown,
					RuleName:           ruleName,
					RuleCategory:       "Test",
					RuleKind:           models.CustomRule,
					RuleMinMatches:     1,
					Conditions:         []models.ConditionResult{matchedCondition("annotation", `name = "web-01"`, 2, models.VMEvaluatedAttributes{"name": "web-01"})},
					Confidence:         models.ConfidenceHighLevel,
					Status:             models.MatchedStatus,
				}))
			})
		})

		Context("When a rule checks the guest operating system", func() {
			const (
				genericOS        = "Other Linux (64-bit)"
				photonExpression = `os_tools ~ /(?i)photon/`
			)

			photonOS := "VMware Photon OS (64-bit)"

			DescribeTable("evaluates the selected operating system field",
				func(
					configOS string,
					toolsOS *string,
					condition models.ConditionInput,
					wantValue string,
					wantStatus models.StatusType,
					wantConfidence models.ConfidenceLevel,
				) {
					_, err := sqlDB.ExecContext(ctx, `
						UPDATE vinfo
						SET "OS according to the configuration file" = ?,
						    "OS according to the VMware Tools" = ?
						WHERE "VM ID" = ?
					`, configOS, toolsOS, vmID)
					Expect(err).NotTo(HaveOccurred())

					created := createRule(models.Rule{
						Active:     true,
						Name:       ruleName,
						Vendor:     "Test",
						Category:   "Test",
						OsvVerdict: models.OsvUnknown,
						Confidence: models.ConfidenceHighLevel,
						MinMatches: 1,
						Conditions: []any{condition},
					})

					results, err := srv.Detect(ctx, "", "")
					Expect(err).NotTo(HaveOccurred())
					Expect(results).To(HaveLen(1))
					Expect(results[0].VirtualMachineID).To(Equal(vmID))
					Expect(results[0].RuleID).To(Equal(created.ID))
					Expect(results[0].Status).To(Equal(wantStatus))
					Expect(results[0].Confidence).To(Equal(wantConfidence))
					Expect(results[0].Conditions).To(ConsistOf(models.ConditionResult{
						Name:        condition.Name,
						Description: condition.Expression,
						Tier:        3,
						Status:      wantStatus,
						VMValue:     models.VMEvaluatedAttributes{condition.Name: wantValue},
					}))
				},
				Entry("matches Photon reported by VMware Tools",
					genericOS, &photonOS,
					models.ConditionInput{Name: "os_tools", Expression: photonExpression},
					photonOS, models.MatchedStatus, models.ConfidenceMediumLevel,
				),

				Entry("matches the configured operating system through guest_id",
					genericOS, &photonOS,
					models.ConditionInput{Name: "guest_id", Expression: `guest_id = 'Other Linux (64-bit)'`},
					genericOS, models.MatchedStatus, models.ConfidenceMediumLevel,
				),

				Entry("does not match the configured Photon value when the Tools value is missing",
					photonOS, (*string)(nil),
					models.ConditionInput{Name: "os_tools", Expression: photonExpression},
					"", models.NoMatchStatus, models.NoConfidence,
				),
			)
		})

		Context("When the rule has a function condition", func() {
			// Given a rule whose disk geometry equals the VM disks in exact mode
			// When detection runs
			// Then the VM is reported as detected through the disk geometry condition
			It("returns a matched result when the disk geometry matches exactly", func() {
				// Arrange
				created := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{
						Name: "disk_geometry",
						Function: &models.FunctionInput{
							Name:         "disk_geometry",
							DiskGeometry: &models.DiskGeometry{Disks: []int64{2048, 4096}, Mode: models.DiskGeometryExact},
						},
					}},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(ConsistOf(models.DetectionResult{
					VirtualMachineID:   vmID,
					VirtualMachineName: "web-01",
					RuleID:             created.ID,
					RuleConfidence:     models.ConfidenceHighLevel,
					RuleName:           ruleName,
					RuleCategory:       "Test",
					RuleKind:           models.CustomRule,
					RuleMinMatches:     1,
					RuleVendor:         "Test",
					RuleOsvVerdict:     models.OsvUnknown,
					Conditions:         []models.ConditionResult{diskCondition("disk_geometry_exact", models.MatchedStatus)},
					Confidence:         models.ConfidenceLowerLevel,
					Status:             models.MatchedStatus,
				}))
			})

			// Given an exact disk geometry that lists the same sizes in another order
			// When detection runs
			// Then the VM is reported as detected, because exact mode compares the set of sizes
			It("returns a matched result when the disk values are in a different order", func() {
				// Arrange
				created := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{
						Name: "disk_geometry",
						Function: &models.FunctionInput{
							Name:         "disk_geometry",
							DiskGeometry: &models.DiskGeometry{Disks: []int64{4096, 2048}, Mode: models.DiskGeometryExact},
						},
					}},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(ConsistOf(models.DetectionResult{
					VirtualMachineID:   vmID,
					VirtualMachineName: "web-01",
					RuleID:             created.ID,
					RuleConfidence:     models.ConfidenceHighLevel,
					RuleVendor:         "Test",
					RuleOsvVerdict:     models.OsvUnknown,
					RuleName:           ruleName,
					RuleCategory:       "Test",
					RuleKind:           models.CustomRule,
					RuleMinMatches:     1,
					Conditions:         []models.ConditionResult{diskCondition("disk_geometry_exact", models.MatchedStatus)},
					Confidence:         models.ConfidenceLowerLevel,
					Status:             models.MatchedStatus,
				}))
			})

			// Given an exact disk geometry with a size the VM does not have
			// When detection runs
			// Then the VM is reported as not detected
			It("returns a no-match result when the disk geometry differs from the VM disks", func() {
				// Arrange
				created := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{
						Name: "disk_geometry",
						Function: &models.FunctionInput{
							Name:         "disk_geometry",
							DiskGeometry: &models.DiskGeometry{Disks: []int64{2048, 8192}, Mode: models.DiskGeometryExact},
						},
					}},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(ConsistOf(models.DetectionResult{
					VirtualMachineID:   vmID,
					VirtualMachineName: "web-01",
					RuleID:             created.ID,
					RuleConfidence:     models.ConfidenceHighLevel,
					RuleVendor:         "Test",
					RuleOsvVerdict:     models.OsvUnknown,
					RuleName:           ruleName,
					RuleCategory:       "Test",
					RuleKind:           models.CustomRule,
					RuleMinMatches:     1,
					Conditions:         []models.ConditionResult{diskCondition("disk_geometry_exact", models.NoMatchStatus)},
					Confidence:         models.NoConfidence,
					Status:             models.NoMatchStatus,
				}))
			})

			// Given a superset disk geometry whose sizes are all present on the VM
			// When detection runs
			// Then the VM is reported as detected
			It("returns a matched result when the disk geometry is a superset of the VM disks", func() {
				// Arrange
				created := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{
						Name: "disk_geometry",
						Function: &models.FunctionInput{
							Name:         "disk_geometry",
							DiskGeometry: &models.DiskGeometry{Disks: []int64{2048, 4096}, Mode: models.DiskGeometrySuperset},
						},
					}},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(ConsistOf(models.DetectionResult{
					VirtualMachineID:   vmID,
					VirtualMachineName: "web-01",
					RuleID:             created.ID,
					RuleConfidence:     models.ConfidenceHighLevel,
					RuleVendor:         "Test",
					RuleOsvVerdict:     models.OsvUnknown,
					RuleName:           ruleName,
					RuleCategory:       "Test",
					RuleKind:           models.CustomRule,
					RuleMinMatches:     1,
					Conditions:         []models.ConditionResult{diskCondition("disk_geometry_superset", models.MatchedStatus)},
					Confidence:         models.ConfidenceLowerLevel,
					Status:             models.MatchedStatus,
				}))
			})

			// Given a superset disk geometry with one size the VM does not have
			// When detection runs
			// Then the VM is reported as not detected
			It("returns a no-match result when a superset disk is missing on the VM", func() {
				// Arrange
				created := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{
						Name: "disk_geometry",
						Function: &models.FunctionInput{
							Name:         "disk_geometry",
							DiskGeometry: &models.DiskGeometry{Disks: []int64{2048, 8192}, Mode: models.DiskGeometrySuperset},
						},
					}},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(ConsistOf(models.DetectionResult{
					VirtualMachineID:   vmID,
					VirtualMachineName: "web-01",
					RuleID:             created.ID,
					RuleConfidence:     models.ConfidenceHighLevel,
					RuleVendor:         "Test",
					RuleOsvVerdict:     models.OsvUnknown,
					RuleName:           ruleName,
					RuleCategory:       "Test",
					RuleKind:           models.CustomRule,
					RuleMinMatches:     1,
					Conditions:         []models.ConditionResult{diskCondition("disk_geometry_superset", models.NoMatchStatus)},
					Confidence:         models.NoConfidence,
					Status:             models.NoMatchStatus,
				}))
			})

			// Given an exact disk geometry whose size is off by exactly the tolerance
			// When detection runs
			// Then the VM is reported as detected, because the tolerance is inclusive
			It("returns a matched result when the size differs by exactly the tolerance", func() {
				// Arrange
				created := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{
						Name: "disk_geometry",
						Function: &models.FunctionInput{
							Name:         "disk_geometry",
							DiskGeometry: &models.DiskGeometry{Disks: []int64{2148, 4096}, Tolerance: 100, Mode: models.DiskGeometryExact},
						},
					}},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(ConsistOf(models.DetectionResult{
					VirtualMachineID:   vmID,
					VirtualMachineName: "web-01",
					RuleID:             created.ID,
					RuleName:           ruleName,
					RuleCategory:       "Test",
					RuleKind:           models.CustomRule,
					RuleMinMatches:     1,
					RuleVendor:         "Test",
					RuleOsvVerdict:     models.OsvUnknown,
					RuleConfidence:     models.ConfidenceHighLevel,
					Conditions:         []models.ConditionResult{diskCondition("disk_geometry_exact", models.MatchedStatus)},
					Confidence:         models.ConfidenceLowerLevel,
					Status:             models.MatchedStatus,
				}))
			})

			// Given an exact disk geometry whose size is off by more than the tolerance
			// When detection runs
			// Then the VM is reported as not detected
			It("returns a no-match result when the size differs by more than the tolerance", func() {
				// Arrange
				created := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{
						Name: "disk_geometry",
						Function: &models.FunctionInput{
							Name:         "disk_geometry",
							DiskGeometry: &models.DiskGeometry{Disks: []int64{2149, 4096}, Tolerance: 100, Mode: models.DiskGeometryExact},
						},
					}},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(ConsistOf(models.DetectionResult{
					VirtualMachineID:   vmID,
					VirtualMachineName: "web-01",
					RuleID:             created.ID,
					RuleName:           ruleName,
					RuleCategory:       "Test",
					RuleKind:           models.CustomRule,
					RuleMinMatches:     1,
					RuleVendor:         "Test",
					RuleOsvVerdict:     models.OsvUnknown,
					RuleConfidence:     models.ConfidenceHighLevel,
					Conditions:         []models.ConditionResult{diskCondition("disk_geometry_exact", models.NoMatchStatus)},
					Confidence:         models.NoConfidence,
					Status:             models.NoMatchStatus,
				}))
			})

			// Given an exact disk geometry with fewer disks than the VM, a tolerance wide enough to cover the difference
			// When detection runs
			// Then the VM is reported as not detected, because exact mode also counts the disks
			It("returns a no-match result when the disk count differs even within the tolerance", func() {
				// Arrange
				// Tolerance 2048 covers the gap between the VM's 2048 and 4096 disks.
				created := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{
						Name: "disk_geometry",
						Function: &models.FunctionInput{
							Name:         "disk_geometry",
							DiskGeometry: &models.DiskGeometry{Disks: []int64{2048}, Tolerance: 2048, Mode: models.DiskGeometryExact},
						},
					}},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(ConsistOf(models.DetectionResult{
					VirtualMachineID:   vmID,
					VirtualMachineName: "web-01",
					RuleID:             created.ID,
					RuleName:           ruleName,
					RuleCategory:       "Test",
					RuleKind:           models.CustomRule,
					RuleMinMatches:     1,
					RuleVendor:         "Test",
					RuleOsvVerdict:     models.OsvUnknown,
					RuleConfidence:     models.ConfidenceHighLevel,
					Conditions:         []models.ConditionResult{diskCondition("disk_geometry_exact", models.NoMatchStatus)},
					Confidence:         models.NoConfidence,
					Status:             models.NoMatchStatus,
				}))
			})

			// Given a superset disk geometry whose size is within the tolerance
			// When detection runs
			// Then the VM is reported as detected, and its extra disk is allowed
			It("returns a matched result when a superset disk is within the tolerance", func() {
				// Arrange
				created := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{
						Name: "disk_geometry",
						Function: &models.FunctionInput{
							Name:         "disk_geometry",
							DiskGeometry: &models.DiskGeometry{Disks: []int64{1998}, Tolerance: 100, Mode: models.DiskGeometrySuperset},
						},
					}},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(ConsistOf(models.DetectionResult{
					VirtualMachineID:   vmID,
					VirtualMachineName: "web-01",
					RuleID:             created.ID,
					RuleName:           ruleName,
					RuleCategory:       "Test",
					RuleKind:           models.CustomRule,
					RuleMinMatches:     1,
					RuleVendor:         "Test",
					RuleOsvVerdict:     models.OsvUnknown,
					RuleConfidence:     models.ConfidenceHighLevel,
					Conditions:         []models.ConditionResult{diskCondition("disk_geometry_superset", models.MatchedStatus)},
					Confidence:         models.ConfidenceLowerLevel,
					Status:             models.MatchedStatus,
				}))
			})
		})

		Context("When the rule confidence is computed", func() {
			// Given a rule with one condition of a known name
			// When detection runs and the condition matches
			// Then the confidence reported for the VM is the one the condition name maps to
			DescribeTable("returns a matched result with the confidence mapped from the strongest tier",
				func(condition string, tier int, expected models.ConfidenceLevel) {
					// Arrange
					created := createRule(models.Rule{
						Active:     true,
						Name:       ruleName,
						Vendor:     "Test",
						Category:   "Test",
						OsvVerdict: models.OsvUnknown,
						Confidence: models.ConfidenceHighLevel,
						MinMatches: 1,
						Conditions: []any{models.ConditionInput{Name: condition, Expression: `name = "web-01"`}},
					})

					// Act
					results, err := srv.Detect(ctx, "", "")

					// Assert
					Expect(err).NotTo(HaveOccurred())
					Expect(results).To(ConsistOf(models.DetectionResult{
						VirtualMachineID:   vmID,
						VirtualMachineName: "web-01",
						RuleID:             created.ID,
						RuleName:           ruleName,
						RuleCategory:       "Test",
						RuleKind:           models.CustomRule,
						RuleMinMatches:     1,
						RuleVendor:         "Test",
						RuleOsvVerdict:     models.OsvUnknown,
						RuleConfidence:     models.ConfidenceHighLevel,
						Conditions:         []models.ConditionResult{matchedCondition(condition, `name = "web-01"`, tier, models.VMEvaluatedAttributes{"name": "web-01"})},
						Confidence:         expected,
						Status:             models.MatchedStatus,
					}))
				},
				Entry("vapp product is high", "vapp_product", 1, models.ConfidenceHighLevel),
				Entry("annotation is high", "annotation", 2, models.ConfidenceHighLevel),
				Entry("guest id is medium", "guest_id", 3, models.ConfidenceMediumLevel),
				Entry("mount preffix is medium", "mount_preffix", 4, models.ConfidenceMediumLevel),
				Entry("nic count is low", "nic_count", 5, models.ConfidenceLowerLevel),
			)

			// Given a rule whose condition name maps to no confidence
			// When detection runs and the condition matches
			// Then the VM is reported as not detected, and the condition is listed as matched
			It("returns a no-match result when the condition tier maps to no confidence", func() {
				// Arrange
				created := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{Name: "name", Expression: `name = "web-01"`}},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(ConsistOf(models.DetectionResult{
					VirtualMachineID:   vmID,
					VirtualMachineName: "web-01",
					RuleID:             created.ID,
					RuleName:           ruleName,
					RuleCategory:       "Test",
					RuleKind:           models.CustomRule,
					RuleMinMatches:     1,
					RuleVendor:         "Test",
					RuleOsvVerdict:     models.OsvUnknown,
					RuleConfidence:     models.ConfidenceHighLevel,
					Conditions:         []models.ConditionResult{matchedCondition("name", `name = "web-01"`, 6, models.VMEvaluatedAttributes{"name": "web-01"})},
					Confidence:         models.NoConfidence,
					Status:             models.NoMatchStatus,
				}))
			})

			// Given a rule with one condition and a rule level confidence
			// When detection runs and the condition matches
			// Then the reported confidence is the lower of the rule confidence and the condition tier
			DescribeTable("caps the confidence of a detected VM with the rule confidence",
				func(ruleConfidence models.ConfidenceLevel, condition string, tier int, expected models.ConfidenceLevel) {
					// Arrange
					created := createRule(models.Rule{
						Active:     true,
						Name:       ruleName,
						Vendor:     "Test",
						Category:   "Test",
						OsvVerdict: models.OsvUnknown,
						Confidence: ruleConfidence,
						MinMatches: 1,
						Conditions: []any{models.ConditionInput{Name: condition, Expression: `name = "web-01"`}},
					})

					// Act
					results, err := srv.Detect(ctx, "", "")

					// Assert
					Expect(err).NotTo(HaveOccurred())
					Expect(results).To(ConsistOf(models.DetectionResult{
						VirtualMachineID:   vmID,
						VirtualMachineName: "web-01",
						RuleID:             created.ID,
						RuleName:           ruleName,
						RuleCategory:       "Test",
						RuleKind:           models.CustomRule,
						RuleMinMatches:     1,
						RuleVendor:         "Test",
						RuleOsvVerdict:     models.OsvUnknown,
						RuleConfidence:     ruleConfidence,
						Conditions:         []models.ConditionResult{matchedCondition(condition, `name = "web-01"`, tier, models.VMEvaluatedAttributes{"name": "web-01"})},
						Confidence:         expected,
						Status:             models.MatchedStatus,
					}))
				},
				Entry("rule high keeps detected high", models.ConfidenceHighLevel, "vapp_product", 1, models.ConfidenceHighLevel),
				Entry("rule high does not raise detected medium", models.ConfidenceHighLevel, "guest_id", 3, models.ConfidenceMediumLevel),
				Entry("rule medium caps detected high", models.ConfidenceMediumLevel, "vapp_product", 1, models.ConfidenceMediumLevel),
				Entry("rule low caps detected high", models.ConfidenceLowerLevel, "vapp_product", 1, models.ConfidenceLowerLevel),
			)

			// Given a rule that requires one match and a VM that matches one condition
			// When detection runs
			// Then the VM is reported as detected, because the minimum is reached
			It("returns a matched result when the matched count is exactly the minimum", func() {
				// Arrange
				created := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{Name: "annotation", Expression: `name = "web-01"`}},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(ConsistOf(models.DetectionResult{
					VirtualMachineID:   vmID,
					VirtualMachineName: "web-01",
					RuleID:             created.ID,
					RuleName:           ruleName,
					RuleCategory:       "Test",
					RuleKind:           models.CustomRule,
					RuleMinMatches:     1,
					RuleVendor:         "Test",
					RuleOsvVerdict:     models.OsvUnknown,
					RuleConfidence:     models.ConfidenceHighLevel,
					Conditions:         []models.ConditionResult{matchedCondition("annotation", `name = "web-01"`, 2, models.VMEvaluatedAttributes{"name": "web-01"})},
					Confidence:         models.ConfidenceHighLevel,
					Status:             models.MatchedStatus,
				}))
			})

			// Given a rule that requires two matches and a VM that matches one of its two conditions
			// When detection runs
			// Then the VM is reported as not detected, and the matched condition is still listed
			It("returns a no-match result when the matched count is below the minimum", func() {
				// Arrange
				created := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 2,
					Conditions: []any{
						models.ConditionInput{Name: "annotation", Expression: `name = "web-01"`},
						models.ConditionInput{Name: "vapp_product", Expression: `name = "db-01"`},
					},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))

				// Conditions come back in store order, so the assertion ignores it.
				result := results[0]
				Expect(result.VirtualMachineID).To(Equal(vmID))
				Expect(result.RuleID).To(Equal(created.ID))
				Expect(result.VirtualMachineName).To(Equal("web-01"))
				Expect(result.RuleName).To(Equal(ruleName))
				Expect(result.RuleVendor).To(Equal("Test"))
				Expect(result.RuleConfidence).To(Equal(models.ConfidenceHighLevel))
				Expect(result.Confidence).To(Equal(models.NoConfidence))
				Expect(result.Conditions).To(ConsistOf(
					matchedCondition("annotation", `name = "web-01"`, 2, models.VMEvaluatedAttributes{"name": "web-01"}),
					unmatchedCondition("vapp_product", `name = "db-01"`, 1, models.VMEvaluatedAttributes{"name": "web-01"}),
				))
			})

			// Given a rule whose conditions are listed from the weakest tier to the strongest
			// When detection runs and both conditions match
			// Then the VM is reported as detected with the confidence of the strongest tier
			It("returns a matched result using the strongest tier regardless of condition order", func() {
				// Arrange
				created := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 2,
					Conditions: []any{
						models.ConditionInput{Name: "nic_count", Expression: `name = "web-01"`},
						models.ConditionInput{Name: "vapp_product", Expression: `vapp_product = "Panorama"`},
					},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))

				// Conditions come back in store order, so the assertion ignores it.
				Expect(results[0].VirtualMachineID).To(Equal(vmID))
				Expect(results[0].RuleID).To(Equal(created.ID))
				Expect(results[0].VirtualMachineName).To(Equal("web-01"))
				Expect(results[0].RuleName).To(Equal(ruleName))
				Expect(results[0].RuleVendor).To(Equal("Test"))
				Expect(results[0].RuleConfidence).To(Equal(models.ConfidenceHighLevel))
				Expect(results[0].Conditions).To(ConsistOf(
					matchedCondition("nic_count", `name = "web-01"`, 5, models.VMEvaluatedAttributes{"name": "web-01"}),
					matchedCondition("vapp_product", `vapp_product = "Panorama"`, 1, models.VMEvaluatedAttributes{"vapp_product": "Panorama"}),
				))
				Expect(results[0].Confidence).To(Equal(models.ConfidenceHighLevel))
			})

			// Given a rule that requires two matches and a VM that matches one of them
			// When detection runs
			// Then the VM is reported as not detected, and every condition is listed with its verdict
			It("returns a no-match result when only one of the required conditions matches", func() {
				// Arrange
				created := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 2,
					Conditions: []any{
						models.ConditionInput{Name: "vapp_product", Expression: `name = "web-01"`},
						models.ConditionInput{Name: "annotation", Expression: `name = "db-01"`},
					},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))

				// Conditions come back in store order, so the assertion ignores it.
				result := results[0]
				Expect(result.VirtualMachineID).To(Equal(vmID))
				Expect(result.RuleID).To(Equal(created.ID))
				Expect(result.VirtualMachineName).To(Equal("web-01"))
				Expect(result.RuleName).To(Equal(ruleName))
				Expect(result.RuleVendor).To(Equal("Test"))
				Expect(result.RuleConfidence).To(Equal(models.ConfidenceHighLevel))
				Expect(result.Confidence).To(Equal(models.NoConfidence))
				Expect(result.Conditions).To(ConsistOf(
					matchedCondition("vapp_product", `name = "web-01"`, 1, models.VMEvaluatedAttributes{"name": "web-01"}),
					unmatchedCondition("annotation", `name = "db-01"`, 2, models.VMEvaluatedAttributes{"name": "web-01"}),
				))
			})

			// Given a rule whose conditions all belong to the weakest tier
			// When detection runs and all of them match
			// Then the VM is reported as detected with the weakest confidence, however many matched
			It("does not raise the confidence of a detected VM when more low-tier conditions match", func() {
				// Arrange
				created := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 3,
					Conditions: []any{
						models.ConditionInput{Name: "nic_count", Expression: `name = "web-01"`},
						models.ConditionInput{Name: "nested_hv", Expression: `nic_count = 2`},
						models.ConditionInput{Name: "disk_geometry", Expression: `guest_id ~ /^Red Hat/`},
					},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))

				// Conditions come back in store order, so the assertion ignores it.
				Expect(results[0].VirtualMachineID).To(Equal(vmID))
				Expect(results[0].RuleID).To(Equal(created.ID))
				Expect(results[0].VirtualMachineName).To(Equal("web-01"))
				Expect(results[0].RuleName).To(Equal(ruleName))
				Expect(results[0].RuleVendor).To(Equal("Test"))
				Expect(results[0].RuleConfidence).To(Equal(models.ConfidenceHighLevel))
				Expect(results[0].Conditions).To(ConsistOf(
					matchedCondition("nic_count", `name = "web-01"`, 5, models.VMEvaluatedAttributes{"name": "web-01"}),
					matchedCondition("nested_hv", `nic_count = 2`, 5, models.VMEvaluatedAttributes{"nic_count": int32(2)}),
					matchedCondition("disk_geometry", `guest_id ~ /^Red Hat/`, 5, models.VMEvaluatedAttributes{"guest_id": "Red Hat Enterprise Linux 9 (64-bit)"}),
				))
				Expect(results[0].Confidence).To(Equal(models.ConfidenceLowerLevel))
			})

			// Given a rule with one weak and one medium condition
			// When detection runs and both match
			// Then the VM is reported as detected with the medium confidence
			It("returns a matched result with the strongest tier when low and medium conditions match", func() {
				// Arrange
				created := createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 2,
					Conditions: []any{
						models.ConditionInput{Name: "nic_count", Expression: `name = "web-01"`},
						models.ConditionInput{Name: "guest_id", Expression: `guest_id ~ /^Red Hat/`},
					},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))

				// Conditions come back in store order, so the assertion ignores it.
				Expect(results[0].VirtualMachineID).To(Equal(vmID))
				Expect(results[0].RuleID).To(Equal(created.ID))
				Expect(results[0].VirtualMachineName).To(Equal("web-01"))
				Expect(results[0].RuleName).To(Equal(ruleName))
				Expect(results[0].RuleVendor).To(Equal("Test"))
				Expect(results[0].RuleConfidence).To(Equal(models.ConfidenceHighLevel))
				Expect(results[0].Conditions).To(ConsistOf(
					matchedCondition("nic_count", `name = "web-01"`, 5, models.VMEvaluatedAttributes{"name": "web-01"}),
					matchedCondition("guest_id", `guest_id ~ /^Red Hat/`, 3, models.VMEvaluatedAttributes{"guest_id": "Red Hat Enterprise Linux 9 (64-bit)"}),
				))
				Expect(results[0].Confidence).To(Equal(models.ConfidenceMediumLevel))
			})
		})

		Context("When the rule filter narrows the rules", func() {
			// Given two rules that would both match the VM
			// When detection runs with a rule filter that names one of them
			// Then only that rule produces a result
			It("returns the result of the selected rule only", func() {
				// Arrange
				createRule(models.Rule{
					Active:     true,
					Name:       "rule-a",
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{Name: "annotation", Expression: `name = "web-01"`}},
				})

				selected := createRule(models.Rule{
					Active:     true,
					Name:       "rule-b",
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{Name: "annotation", Expression: `name = "web-01"`}},
				})

				// Act
				results, err := srv.Detect(ctx, "", `name = "rule-b"`)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(ConsistOf(models.DetectionResult{
					VirtualMachineID:   vmID,
					VirtualMachineName: "web-01",
					RuleID:             selected.ID,
					RuleName:           "rule-b",
					RuleCategory:       "Test",
					RuleKind:           models.CustomRule,
					RuleMinMatches:     1,
					RuleVendor:         "Test",
					RuleOsvVerdict:     models.OsvUnknown,
					RuleConfidence:     models.ConfidenceHighLevel,
					Conditions:         []models.ConditionResult{matchedCondition("annotation", `name = "web-01"`, 2, models.VMEvaluatedAttributes{"name": "web-01"})},
					Confidence:         models.ConfidenceHighLevel,
					Status:             models.MatchedStatus,
				}))
			})
		})

		Context("When the rule filter is not a valid expression", func() {
			// Given a filter that names a field the rule model does not have
			// When detection runs
			// Then the run fails instead of ignoring the filter
			It("returns an invalid filter error", func() {
				// Act
				_, err := srv.Detect(ctx, "", `vendor = "Test"`)

				// Assert
				Expect(err).To(HaveOccurred())
				Expect(srvErrors.IsInvalidFilterError(err)).To(BeTrue())
			})
		})
	})

	Context("Given a collection without VMs", func() {
		AfterEach(func() {
			clearRules()
		})

		When("the rules are detected", func() {
			// Given a rule that would match and a collection without any VM
			// When detection runs
			// Then no result is returned
			It("should return no results", func() {
				// Arrange
				createRule(models.Rule{
					Active:     true,
					Name:       ruleName,
					Vendor:     "Test",
					Category:   "Test",
					OsvVerdict: models.OsvUnknown,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{models.ConditionInput{Name: "annotation", Expression: `name = "web-01"`}},
				})

				// Act
				results, err := srv.Detect(ctx, "", "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(BeEmpty())
			})
		})
	})
})
