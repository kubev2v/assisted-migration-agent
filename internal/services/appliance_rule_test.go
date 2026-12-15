package services_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
)

var _ = Describe("ApplianceRulesService", Ordered, func() {
	var (
		ctx    context.Context
		s      *store.Store
		sqlDB  *sql.DB
		pool   *store.Pool
		srv    *services.ApplianceRulesService
		tmpDir string
	)

	BeforeAll(func() {
		ctx = context.Background()

		var err error
		tmpDir, err = os.MkdirTemp("", "appliance-rule-service-test-*")
		Expect(err).NotTo(HaveOccurred())

		pool = store.NewPool(5 * time.Minute)

		mainDB, dbErr := pool.NewDatabase(store.MainDatabaseID, filepath.Join(tmpDir, "agent.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(dbErr).NotTo(HaveOccurred())

		Expect(mainDB.Migrate(ctx, func(mCtx context.Context, d *sql.DB) error {
			sqlDB = d
			return migrations.RunMain(mCtx, d)
		})).To(Succeed())

		pool.Add(mainDB)

		s, err = mainDB.Store()
		Expect(err).NotTo(HaveOccurred())

		srv, err = services.NewApplianceRulesService(s)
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

	// clearRules empties the rule tables. Children go first because DuckDB has no
	// cascading deletes and the tables carry no foreign keys.
	clearRules := func() {
		for _, statement := range []string{
			`DELETE FROM disk_geometry_condition`,
			`DELETE FROM rule_conditions`,
			`DELETE FROM rules`,
		} {
			_, err := sqlDB.ExecContext(ctx, statement)
			Expect(err).NotTo(HaveOccurred())
		}
	}

	Context("Given an agent without rules", func() {
		AfterEach(func() {
			clearRules()
		})

		When("the rules are listed", func() {
			// Given no stored rules
			// When the rule list is requested
			// Then the list is empty and no error is returned
			It("should return an empty list", func() {
				// Act
				rules, err := srv.List(ctx, "")

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(rules).To(BeEmpty())
			})
		})

		When("an expression rule is created", func() {
			// Given a rule with one expression condition named annotation
			// When the rule is created
			// Then the stored condition carries the tier the service assigns to that name
			It("should return the rule with the tier assigned by the service", func() {
				// Arrange
				rule := models.Rule{
					Active:     true,
					Name:       "annotation-rule",
					Vendor:     "VMware",
					Category:   "Backup",
					OsvVerdict: models.OsvSupported,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{
						models.ConditionInput{Name: "annotation", Expression: `Annotation = "appliance"`},
					},
				}

				// Act
				created, err := srv.Create(ctx, rule)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(created.ID).To(BeNumerically(">", 0))
				Expect(created.Conditions).To(HaveLen(1))

				condition, ok := created.Conditions[0].(models.ExpressionCondition)
				Expect(ok).To(BeTrue())
				Expect(condition.Name).To(Equal("annotation"))
				Expect(condition.Expression).To(Equal(`Annotation = "appliance"`))
				Expect(condition.Tier).To(Equal(2))
			})

			// Given a rule that asks to be stored as a default rule
			// When the rule is created
			// Then it is stored as a custom rule, because the kind is owned by the server
			It("should drop the client supplied kind", func() {
				// Arrange
				rule := models.Rule{
					Active:     true,
					Name:       "default-rule",
					Vendor:     "VMware",
					RuleKind:   models.DefaultRule,
					Category:   "Backup",
					OsvVerdict: models.OsvSupported,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{
						models.ConditionInput{Name: "name", Expression: `Name = "vm-01"`},
					},
				}

				// Act
				created, err := srv.Create(ctx, rule)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(created.RuleKind).To(Equal(models.CustomRule))
			})

			// Given a rule whose name, vendor and category are padded with spaces
			// When the rule is created
			// Then the stored values are trimmed
			It("should trim the text fields", func() {
				// Arrange
				rule := models.Rule{
					Active:     true,
					Name:       "  padded-rule  ",
					Vendor:     "  VMware  ",
					Category:   "  Backup  ",
					OsvVerdict: models.OsvSupported,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{
						models.ConditionInput{Name: "name", Expression: `Name = "vm-01"`},
					},
				}

				// Act
				created, err := srv.Create(ctx, rule)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(created.Name).To(Equal("padded-rule"))
				Expect(created.Vendor).To(Equal("VMware"))
				Expect(created.Category).To(Equal("Backup"))
			})
		})

		When("a disk geometry rule is created", func() {
			// Given a disk geometry condition in exact mode
			// When the rule is created
			// Then the condition is bound to the exact predicate and keeps its disks, mode and tier
			It("should store the exact predicate for the exact mode", func() {
				// Arrange
				rule := models.Rule{
					Active:     true,
					Name:       "disk-exact",
					Vendor:     "VMware",
					Category:   "Backup",
					OsvVerdict: models.OsvSupported,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{
						models.ConditionInput{
							Name: "disk_geometry",
							Function: &models.FunctionInput{
								Name:         "disk_geometry",
								DiskGeometry: &models.DiskGeometry{Disks: []int64{2048, 4096}, Mode: models.DiskGeometryExact},
							},
						},
					},
				}

				// Act
				created, err := srv.Create(ctx, rule)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(created.Conditions).To(HaveLen(1))

				condition, ok := created.Conditions[0].(models.FuncCondition[models.DiskGeometry])
				Expect(ok).To(BeTrue())
				Expect(condition.Name).To(Equal("disk_geometry"))
				Expect(condition.FuncName).To(Equal("disk_geometry_exact"))
				Expect(condition.Data).To(Equal(models.DiskGeometry{Disks: []int64{2048, 4096}, Mode: models.DiskGeometryExact}))
				Expect(condition.Tier).To(Equal(5))
				Expect(condition.Func).NotTo(BeNil())
			})

			// Given a disk geometry condition in superset mode with a tolerance
			// When the rule is created
			// Then the condition is bound to the superset predicate and keeps its disk, mode, tolerance and tier
			It("should store the superset predicate for the superset mode", func() {
				// Arrange
				rule := models.Rule{
					Active:     true,
					Name:       "disk-superset",
					Vendor:     "VMware",
					Category:   "Backup",
					OsvVerdict: models.OsvSupported,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{
						models.ConditionInput{
							Name: "disk_geometry",
							Function: &models.FunctionInput{
								Name:         "disk_geometry",
								DiskGeometry: &models.DiskGeometry{Disks: []int64{2048}, Tolerance: 30, Mode: models.DiskGeometrySuperset},
							},
						},
					},
				}

				// Act
				created, err := srv.Create(ctx, rule)

				// Assert
				Expect(err).NotTo(HaveOccurred())

				condition, ok := created.Conditions[0].(models.FuncCondition[models.DiskGeometry])
				Expect(ok).To(BeTrue())
				Expect(condition.Name).To(Equal("disk_geometry"))
				Expect(condition.FuncName).To(Equal("disk_geometry_superset"))
				Expect(condition.Data).To(Equal(models.DiskGeometry{Disks: []int64{2048}, Tolerance: 30, Mode: models.DiskGeometrySuperset}))
				Expect(condition.Tier).To(Equal(5))
				Expect(condition.Func).NotTo(BeNil())
			})
		})

		// Given a rule with a single condition the service cannot resolve
		// When the rule is created
		// Then it fails as an invalid rule and the message names the condition and the reason
		DescribeTable("rejects a condition the service cannot resolve",
			func(condition models.ConditionInput, message string) {
				// Arrange
				rule := models.Rule{
					Active:     true,
					Name:       "invalid-rule",
					Vendor:     "VMware",
					Category:   "Backup",
					OsvVerdict: models.OsvSupported,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{condition},
				}

				// Act
				_, err := srv.Create(ctx, rule)

				// Assert
				Expect(err).To(HaveOccurred())
				Expect(srvErrors.IsInvalidRuleError(err)).To(BeTrue())
				Expect(err.Error()).To(ContainSubstring("condition[0]"))
				Expect(err.Error()).To(ContainSubstring(message))
			},
			Entry("unknown condition name",
				models.ConditionInput{Name: "bogus", Expression: `Name = "vm-01"`},
				`unknown condition "bogus"`),
			Entry("unknown function name",
				models.ConditionInput{Name: "disk_geometry", Function: &models.FunctionInput{Name: "bogus"}},
				`unknown function "bogus"`),
			Entry("function without a payload",
				models.ConditionInput{Name: "disk_geometry", Function: &models.FunctionInput{Name: "disk_geometry"}},
				"requires a disk_geometry payload"),
			Entry("unknown disk geometry mode",
				models.ConditionInput{Name: "disk_geometry", Function: &models.FunctionInput{Name: "disk_geometry", DiskGeometry: &models.DiskGeometry{Disks: []int64{2048}, Mode: "fuzzy"}}},
				`unknown disk geometry mode "fuzzy"`),
			Entry("invalid expression syntax",
				models.ConditionInput{Name: "name", Expression: "Name ="},
				"invalid expression"),
			Entry("invalid regex literal",
				models.ConditionInput{Name: "name", Expression: `Name ~ /(/`},
				"invalid expression"),
			Entry("expression on an attribute rules cannot match",
				models.ConditionInput{Name: "name", Expression: `Bogus = "vm-01"`},
				"cannot be evaluated"),
			Entry("condition with neither expression nor function",
				models.ConditionInput{Name: "name"},
				"either expression or function must be set"),
		)

		// Given a rule whose conditions are individually resolvable but whose
		// combination, or whose minMatched, breaks a rule semantic
		// When the rule is created
		// Then it fails as an invalid rule and the message names the reason
		DescribeTable("rejects a rule the service cannot accept",
			func(mutate func(*models.Rule), message string) {
				// Arrange
				rule := models.Rule{
					Name:       "invalid-rule",
					Vendor:     "VMware",
					Category:   "Backup",
					OsvVerdict: models.OsvSupported,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{
						models.ConditionInput{Name: "name", Expression: `Name = "vm-01"`},
					},
				}
				mutate(&rule)

				// Act
				_, err := srv.Create(ctx, rule)

				// Assert
				Expect(err).To(HaveOccurred())
				Expect(srvErrors.IsInvalidRuleError(err)).To(BeTrue())
				Expect(err.Error()).To(ContainSubstring(message))
			},
			Entry("minMatched below one", func(rule *models.Rule) {
				rule.MinMatches = 0
			}, "minMatched must be at least 1"),
			Entry("minMatched above the condition count", func(rule *models.Rule) {
				rule.MinMatches = 2
			}, "minMatched is 2 but the rule has 1 conditions"),
			Entry("two conditions with the same name", func(rule *models.Rule) {
				rule.MinMatches = 2
				rule.Conditions = append(rule.Conditions, models.ConditionInput{Name: "name", Expression: `Name = "vm-02"`})
			}, "condition[1]: duplicate condition name"),
			Entry("a condition with both expression and function", func(rule *models.Rule) {
				rule.Conditions = []any{models.ConditionInput{
					Name:       "disk_geometry",
					Expression: `Name = "vm-01"`,
					Function: &models.FunctionInput{
						Name:         "disk_geometry",
						DiskGeometry: &models.DiskGeometry{Disks: []int64{2048}, Mode: models.DiskGeometryExact},
					},
				}}
			}, "both function name and expression are provided"),
			Entry("a disk size smaller than the tolerance", func(rule *models.Rule) {
				rule.Conditions = []any{models.ConditionInput{
					Name: "disk_geometry",
					Function: &models.FunctionInput{
						Name:         "disk_geometry",
						DiskGeometry: &models.DiskGeometry{Disks: []int64{1024}, Tolerance: 4096, Mode: models.DiskGeometryExact},
					},
				}}
			}, "must be greater than the tolerance 4096"),
		)

		When("a missing rule is read", func() {
			// Given no rule with the requested id
			// When that rule is read
			// Then a resource not found error is returned
			It("should return a resource not found error", func() {
				// Act
				_, err := srv.Get(ctx, 999)

				// Assert
				Expect(err).To(HaveOccurred())
				Expect(srvErrors.IsResourceNotFoundError(err)).To(BeTrue())
			})
		})
	})

	Context("Given an agent with two stored rules", func() {
		BeforeEach(func() {
			for _, name := range []string{"alpha", "beta"} {
				_, err := srv.Create(ctx, models.Rule{
					Name:       name,
					Vendor:     "VMware",
					Category:   "Backup",
					OsvVerdict: models.OsvSupported,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{
						models.ConditionInput{Name: "annotation", Expression: `Name = "vm-01"`},
					},
				})
				Expect(err).NotTo(HaveOccurred())
			}
		})

		AfterEach(func() {
			clearRules()
		})

		When("the rules are listed with a filter", func() {
			// Given two stored rules
			// When the list is filtered by name
			// Then only the selected rule is returned, with its conditions
			It("should return the rule the filter selects", func() {
				// Act
				rules, err := srv.List(ctx, `name = "beta"`)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(rules).To(HaveLen(1))
				Expect(rules[0].Name).To(Equal("beta"))
				Expect(rules[0].Conditions).To(HaveLen(1))
			})

			// Given two stored rules
			// When the list is filtered by a name that matches none of them
			// Then the list is empty and no error is returned
			It("should return an empty list when nothing matches", func() {
				// Act
				rules, err := srv.List(ctx, `name = "gamma"`)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(rules).To(BeEmpty())
			})
		})

		When("the rule filter is not a valid expression", func() {
			// Given a filter that names a field the rule model does not have
			// When the list is requested
			// Then an invalid filter error is returned
			It("should return an invalid filter error", func() {
				// Act
				_, err := srv.List(ctx, `vendor = "VMware"`)

				// Assert
				Expect(err).To(HaveOccurred())
				Expect(srvErrors.IsInvalidFilterError(err)).To(BeTrue())
			})
		})
	})

	// A rule expression is validated by evaluating it against an empty
	// models.ApplianceVirtualMachine and throwing the result away. These specs
	// prove only that an expression is accepted or rejected; whether it matches a
	// real virtual machine is covered by the detection specs.
	Context("Given rule expressions", func() {
		AfterEach(func() {
			clearRules()
		})

		// The DSL looks up attribute names without regard to case, so every
		// attribute appears once with its own spelling and once in lower case.
		//
		// Given a rule with one expression condition
		// When the rule is created
		// Then the expression is accepted and stored as written together with its tier
		DescribeTable("accepts an expression it can evaluate",
			func(expression string) {
				// Arrange
				rule := models.Rule{
					Active:     true,
					Name:       "expression-rule",
					Vendor:     "VMware",
					Category:   "Backup",
					OsvVerdict: models.OsvSupported,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{
						models.ConditionInput{Name: "annotation", Expression: expression},
					},
				}

				// Act
				created, err := srv.Create(ctx, rule)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(created.Conditions).To(HaveLen(1))

				condition, ok := created.Conditions[0].(models.ExpressionCondition)
				Expect(ok).To(BeTrue())
				Expect(condition.Expression).To(Equal(expression))
				Expect(condition.Tier).To(Equal(2))
			},
			Entry("ID", `ID = "vm-1"`),
			Entry("ID in lower case", `id = "vm-1"`),
			Entry("name", `name = "web-01"`),
			Entry("name in upper case", `NAME = "web-01"`),
			Entry("annotation", `annotation ~ /^appliance/`),
			Entry("vapp_product", `vapp_product ~ /Panorama/`),
			Entry("vapp_product in upper case", `vapp_product ~ /Panorama/`),
			Entry("guest_id", `guest_id ~ /_64Guest$/`),
			Entry("nested_hv", `nested_hv = true`),
			Entry("nic_count", `nic_count = 2`),
			Entry("nic_count in mixed case", `nIc_Count = 2`),
		)

		// Given a rule with an expression the DSL cannot evaluate against a virtual machine
		// When the rule is created
		// Then it fails as an invalid rule and the message names the condition and the reason
		DescribeTable("rejects an expression it cannot evaluate",
			func(expression string) {
				// Arrange
				rule := models.Rule{
					Active:     true,
					Name:       "invalid-rule",
					Vendor:     "VMware",
					Category:   "Backup",
					OsvVerdict: models.OsvSupported,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{
						models.ConditionInput{Name: "annotation", Expression: expression},
					},
				}

				// Act
				_, err := srv.Create(ctx, rule)

				// Assert
				Expect(err).To(HaveOccurred())
				Expect(srvErrors.IsInvalidRuleError(err)).To(BeTrue())
				Expect(err.Error()).To(ContainSubstring("condition[0]"))
				Expect(err.Error()).To(ContainSubstring("cannot be evaluated"))
			},
			Entry("a number compared with a text attribute", `name = 4`),
			Entry("a quoted string compared with a numeric attribute", `nic_count = "2"`),
			Entry("a number compared with a boolean attribute", `nested_hv = 4`),
			Entry("in with a list of strings on a numeric attribute", `nic_count in ["2"]`),
			Entry("a regex used on a numeric attribute", `nic_count ~ /2/`),
			Entry("an attribute the virtual machine does not have", `Bogus = "vm-01"`),
		)

		// Given a rule whose first condition is valid and whose second one is not
		// When the rule is created
		// Then the error names condition 1, not condition 0, and nothing is stored
		It("should name the second condition when it cannot be evaluated", func() {
			// Arrange
			rule := models.Rule{
				Active:     true,
				Name:       "two-conditions",
				Vendor:     "VMware",
				Category:   "Backup",
				OsvVerdict: models.OsvSupported,
				Confidence: models.ConfidenceHighLevel,
				MinMatches: 2,
				Conditions: []any{
					models.ConditionInput{Name: "annotation", Expression: `name = "web-01"`},
					models.ConditionInput{Name: "annotation", Expression: `name = 4`},
				},
			}

			// Act
			_, err := srv.Create(ctx, rule)

			// Assert
			Expect(srvErrors.IsInvalidRuleError(err)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring("condition[1]"))

			var rules int
			Expect(sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM rules`).Scan(&rules)).To(Succeed())
			Expect(rules).To(BeZero())
		})
	})

	Context("Given an agent with a stored rule", func() {
		var ruleID int64

		BeforeEach(func() {
			created, err := srv.Create(ctx, models.Rule{
				Active:     true,
				Name:       "stored-rule",
				Vendor:     "VMware",
				Category:   "Backup",
				OsvVerdict: models.OsvSupported,
				Confidence: models.ConfidenceHighLevel,
				MinMatches: 1,
				Conditions: []any{
					models.ConditionInput{Name: "name", Expression: `Name = "vm-01"`},
					models.ConditionInput{Name: "annotation", Expression: `Annotation = "appliance"`},
				},
			})
			Expect(err).NotTo(HaveOccurred())

			ruleID = created.ID
		})

		AfterEach(func() {
			clearRules()
		})

		When("the rule is read by id", func() {
			// Given a stored rule with two conditions
			// When the rule is read by id
			// Then the rule and both of its conditions are returned
			It("should return the rule with its conditions", func() {
				// Act
				rule, err := srv.Get(ctx, ruleID)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(rule.ID).To(Equal(ruleID))
				Expect(rule.Name).To(Equal("stored-rule"))
				Expect(rule.Conditions).To(HaveLen(2))
			})
		})

		When("the rule is deactivated", func() {
			// Given an active stored rule with two conditions
			// When the rule is deactivated
			// Then the stored flag is false and every other field is unchanged
			It("should store the flag and keep the rest of the rule", func() {
				// Arrange
				before, err := srv.Get(ctx, ruleID)
				Expect(err).NotTo(HaveOccurred())
				Expect(before.Active).To(BeTrue())

				// Act
				Expect(srv.Activate(ctx, ruleID, false)).To(Succeed())

				// Assert
				after, err := srv.Get(ctx, ruleID)
				Expect(err).NotTo(HaveOccurred())
				Expect(after.Active).To(BeFalse())
				Expect(after.Name).To(Equal(before.Name))
				Expect(after.Vendor).To(Equal(before.Vendor))
				Expect(after.Category).To(Equal(before.Category))
				Expect(after.OsvVerdict).To(Equal(before.OsvVerdict))
				Expect(after.Confidence).To(Equal(before.Confidence))
				Expect(after.MinMatches).To(Equal(before.MinMatches))
				Expect(after.RuleKind).To(Equal(before.RuleKind))
				Expect(after.Conditions).To(HaveLen(len(before.Conditions)))
			})

			// Given a deactivated rule
			// When it is deactivated twice
			// Then both calls succeed, because the operation is idempotent
			It("should accept the same state twice", func() {
				// Arrange
				Expect(srv.Activate(ctx, ruleID, false)).To(Succeed())

				// Act
				Expect(srv.Activate(ctx, ruleID, false)).To(Succeed())

				// Assert
				rule, err := srv.Get(ctx, ruleID)
				Expect(err).NotTo(HaveOccurred())
				Expect(rule.Active).To(BeFalse())
			})

			// Given a deactivated rule
			// When it is activated again
			// Then the stored rule reports it is active
			It("should activate the rule again", func() {
				// Arrange
				Expect(srv.Activate(ctx, ruleID, false)).To(Succeed())

				// Act
				Expect(srv.Activate(ctx, ruleID, true)).To(Succeed())

				// Assert
				rule, err := srv.Get(ctx, ruleID)
				Expect(err).NotTo(HaveOccurred())
				Expect(rule.Active).To(BeTrue())
			})
		})

		When("a rule that does not exist is activated", func() {
			// Given no rule with this id
			// When the rule is activated
			// Then a resource not found error is returned
			It("should return a resource not found error", func() {
				// Act
				err := srv.Activate(ctx, 999999, true)

				// Assert
				Expect(err).To(HaveOccurred())
				Expect(srvErrors.IsResourceNotFoundError(err)).To(BeTrue())
			})
		})

		When("the rule is updated", func() {
			// Given a stored rule with two conditions
			// When it is updated with a single condition
			// Then only that condition is stored and the call reports an update, not a creation
			It("should replace the whole condition set", func() {
				// Arrange
				updated := models.Rule{
					Active:     true,
					ID:         ruleID,
					Name:       "stored-rule",
					Vendor:     "VMware",
					Category:   "Backup",
					OsvVerdict: models.OsvSupported,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{
						models.ConditionInput{Name: "guest_id", Expression: `GuestID = "rhel9_64Guest"`},
					},
				}

				// Act
				rule, created, err := srv.Update(ctx, updated)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(created).To(BeFalse())
				Expect(rule.ID).To(Equal(ruleID))
				Expect(rule.Conditions).To(HaveLen(1))

				condition, ok := rule.Conditions[0].(models.ExpressionCondition)
				Expect(ok).To(BeTrue())
				Expect(condition.Name).To(Equal("guest_id"))
				Expect(condition.Tier).To(Equal(3))
			})

			// Given a stored active rule
			// When it is replaced with a rule that asks to be inactive
			// Then the stored flag follows the replacement, because an update is a full replacement
			It("should store the active flag of the replacement", func() {
				// Arrange
				updated := models.Rule{
					Active:     false,
					ID:         ruleID,
					Name:       "stored-rule",
					Vendor:     "VMware",
					Category:   "Backup",
					OsvVerdict: models.OsvSupported,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{
						models.ConditionInput{Name: "guest_id", Expression: `GuestID = "rhel9_64Guest"`},
					},
				}

				// Act
				rule, created, err := srv.Update(ctx, updated)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(created).To(BeFalse())
				Expect(rule.Active).To(BeFalse())
			})

			// Given a stored rule of the default kind
			// When it is updated with a rule that asks for the custom kind
			// Then the stored kind is still default, because an update never changes it
			It("should keep the kind of the stored rule", func() {
				// Arrange
				var defaultRuleID int64
				err := sqlDB.QueryRowContext(ctx, `
					INSERT INTO rules (name, vendor, kind, category, confidence, min_matched, osv_verdict)
					VALUES ('default-kind', 'VMware', 0, 'Backup', 3, 1, 2)
					RETURNING id
				`).Scan(&defaultRuleID)
				Expect(err).NotTo(HaveOccurred())

				// A rule is only visible to the read path when it has at least
				// one condition, so the seeded rule needs one.
				_, err = sqlDB.ExecContext(ctx, `
					INSERT INTO rule_conditions (name, expression, tier, rule_id)
					VALUES ('name', 'Name = "vm-01"', 6, ?)
				`, defaultRuleID)
				Expect(err).NotTo(HaveOccurred())

				updated := models.Rule{
					Active:     true,
					ID:         defaultRuleID,
					Name:       "default-kind",
					Vendor:     "VMware",
					RuleKind:   models.CustomRule,
					Category:   "Backup",
					OsvVerdict: models.OsvSupported,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{
						models.ConditionInput{Name: "name", Expression: `Name = "vm-02"`},
					},
				}

				// Act
				rule, created, err := srv.Update(ctx, updated)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(created).To(BeFalse())
				Expect(rule.RuleKind).To(Equal(models.DefaultRule))
			})

			// Given a stored rule with two expression conditions
			// When it is updated with a disk geometry condition
			// Then one condition with one payload row is stored and the previous rows are gone
			It("should replace the expression conditions with a disk geometry payload", func() {
				// Arrange
				updated := models.Rule{
					Active:     true,
					ID:         ruleID,
					Name:       "stored-rule",
					Vendor:     "VMware",
					Category:   "Backup",
					OsvVerdict: models.OsvSupported,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{
						models.ConditionInput{
							Name: "disk_geometry",
							Function: &models.FunctionInput{
								Name:         "disk_geometry",
								DiskGeometry: &models.DiskGeometry{Disks: []int64{1024, 2048}, Mode: models.DiskGeometryExact},
							},
						},
					},
				}

				// Act
				rule, created, err := srv.Update(ctx, updated)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(created).To(BeFalse())
				Expect(rule.Conditions).To(HaveLen(1))

				condition, ok := rule.Conditions[0].(models.FuncCondition[models.DiskGeometry])
				Expect(ok).To(BeTrue())
				Expect(condition.FuncName).To(Equal("disk_geometry_exact"))
				Expect(condition.Data).To(Equal(models.DiskGeometry{Disks: []int64{1024, 2048}, Mode: models.DiskGeometryExact}))

				// The two conditions of the stored rule are gone with their
				// payloads; only the new couple is left.
				var conditions int
				Expect(sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM rule_conditions`).Scan(&conditions)).To(Succeed())
				Expect(conditions).To(Equal(1))

				var payloads int
				Expect(sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM disk_geometry_condition`).Scan(&payloads)).To(Succeed())
				Expect(payloads).To(Equal(1))
			})
		})

		When("a rule that does not exist is updated", func() {
			// Given no rule with the requested id
			// When a rule with that id is updated
			// Then it is created with a new id and the call reports a creation
			It("should create it and report that it was created", func() {
				// Arrange
				missing := models.Rule{
					Active:     true,
					ID:         999,
					RuleKind:   1,
					Name:       "upserted-rule",
					Vendor:     "VMware",
					Category:   "Backup",
					OsvVerdict: models.OsvSupported,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{
						models.ConditionInput{Name: "name", Expression: `Name = "vm-03"`},
					},
				}

				// Act
				rule, created, err := srv.Update(ctx, missing)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(created).To(BeTrue())
				Expect(rule.ID).NotTo(Equal(999))
				Expect(rule.ID).To(BeNumerically(">", 0))
				Expect(rule.RuleKind).To(Equal(models.CustomRule))
				Expect(rule.Name).To(Equal("upserted-rule"))
			})
		})

		When("the rule is deleted", func() {
			// Given a stored rule with two conditions
			// When the rule is deleted
			// Then no rule row and no condition rows remain
			It("should remove the rule and its conditions", func() {
				// Act
				err := srv.Delete(ctx, ruleID)

				// Assert
				Expect(err).NotTo(HaveOccurred())

				var conditions int
				err = sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM rule_conditions WHERE rule_id = ?`, ruleID).Scan(&conditions)
				Expect(err).NotTo(HaveOccurred())
				Expect(conditions).To(BeZero())

				var rules int
				err = sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM rules WHERE id = ?`, ruleID).Scan(&rules)
				Expect(err).NotTo(HaveOccurred())
				Expect(rules).To(BeZero())
			})

			// Given a stored rule with a disk geometry condition and another rule next to it
			// When the first rule is deleted
			// Then its payload row is gone and the other rule keeps its own
			It("should remove the disk geometry payload rows of the rule", func() {
				// Arrange
				_, _, err := srv.Update(ctx, models.Rule{
					ID:         ruleID,
					Name:       "stored-rule",
					Vendor:     "VMware",
					Category:   "Backup",
					OsvVerdict: models.OsvSupported,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{
						models.ConditionInput{
							Name: "disk_geometry",
							Function: &models.FunctionInput{
								Name:         "disk_geometry",
								DiskGeometry: &models.DiskGeometry{Disks: []int64{2048}, Mode: models.DiskGeometrySuperset},
							},
						},
					},
				})
				Expect(err).NotTo(HaveOccurred())

				var payloads int
				Expect(sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM disk_geometry_condition`).Scan(&payloads)).To(Succeed())
				Expect(payloads).To(Equal(1))

				// Act
				Expect(srv.Delete(ctx, ruleID)).To(Succeed())

				// Assert
				Expect(sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM disk_geometry_condition`).Scan(&payloads)).To(Succeed())
				Expect(payloads).To(BeZero())

				var conditions int
				Expect(sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM rule_conditions`).Scan(&conditions)).To(Succeed())
				Expect(conditions).To(BeZero())

				var rules int
				Expect(sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM rules`).Scan(&rules)).To(Succeed())
				Expect(rules).To(BeZero())
			})
		})

		When("a missing rule is deleted", func() {
			// Given no rule with the requested id
			// When that rule is deleted
			// Then the call succeeds, because deleting a missing rule is not an error
			It("should not return an error", func() {
				// Act
				err := srv.Delete(ctx, 999)

				// Assert
				Expect(err).NotTo(HaveOccurred())
			})
		})
	})

	Context("Given appliance rules are imported", func() {
		BeforeEach(clearRules)
		AfterEach(clearRules)

		validRule := func(name string) map[string]any {
			return map[string]any{
				"name":       name,
				"vendor":     "VMware",
				"category":   "Backup",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": []map[string]any{
					{
						"name":       "name",
						"expression": fmt.Sprintf(`Name = %q`, "vm-"+name),
					},
				},
			}
		}

		invalidRule := func(name, field string, value any) map[string]any {
			rule := validRule(name)
			rule[field] = value
			return rule
		}

		ruleWithCondition := func(name, conditionName, expression string) map[string]any {
			rule := validRule(name)
			rule["conditions"] = []map[string]any{
				{"name": conditionName, "expression": expression},
			}
			return rule
		}

		ruleWithDuplicateConditions := func(name string) map[string]any {
			rule := validRule(name)
			rule["conditions"] = []map[string]any{
				{"name": "name", "expression": `Name = "vm-01"`},
				{"name": "name", "expression": `Name = "vm-02"`},
			}
			return rule
		}

		importRules := func(defs ...map[string]any) services.ApplianceRulesImportReport {
			payload, err := json.Marshal(defs)
			Expect(err).NotTo(HaveOccurred())

			report, err := srv.Import(ctx, bytes.NewReader(payload))
			Expect(err).NotTo(HaveOccurred())

			return report
		}

		rulesByName := func() map[string]models.Rule {
			rules, err := srv.List(ctx, "")
			Expect(err).NotTo(HaveOccurred())

			byName := make(map[string]models.Rule, len(rules))
			for _, rule := range rules {
				byName[rule.Name] = rule
			}

			return byName
		}

		It("should import the packaged appliance rules as default rules", func() {
			payload, err := os.ReadFile("../../agent/appliance-rules.json")
			Expect(err).NotTo(HaveOccurred())

			report, err := srv.Import(ctx, bytes.NewReader(payload))
			Expect(err).NotTo(HaveOccurred())
			Expect(report.Errors).To(BeEmpty())
			Expect(report.Skipped).To(BeZero())

			rules := rulesByName()
			Expect(rules).To(HaveKey("Dell PowerStore VSA"))
			for _, rule := range rules {
				Expect(rule.RuleKind).To(Equal(models.DefaultRule))
			}
		})

		When("the import file has rules and no custom rules exist", func() {
			// Given an empty rules table
			// When two valid rules are imported
			// Then both are stored as default rules
			It("should insert all rules as default rules", func() {
				// Act
				report := importRules(validRule("alpha"), validRule("beta"))

				// Assert
				Expect(report.Imported).To(Equal(2))
				Expect(report.Skipped).To(BeZero())
				Expect(report.Errors).To(BeEmpty())

				rules := rulesByName()
				Expect(rules).To(HaveLen(2))
				Expect(rules["alpha"].RuleKind).To(Equal(models.DefaultRule))
				Expect(rules["beta"].RuleKind).To(Equal(models.DefaultRule))
				Expect(rules["alpha"].Conditions).To(HaveLen(1))
				Expect(rules["beta"].Conditions).To(HaveLen(1))

				var ruleCount int
				Expect(sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM rules`).Scan(&ruleCount)).To(Succeed())
				Expect(ruleCount).To(Equal(2))

				var conditionCount int
				Expect(sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM rule_conditions`).Scan(&conditionCount)).To(Succeed())
				Expect(conditionCount).To(Equal(2))
			})
		})

		When("custom rules already exist", func() {
			// Given a stored custom rule
			// When two valid rules are imported
			// Then the custom rule is unchanged and the imported rules are default rules
			It("should keep custom rules unchanged", func() {
				// Arrange
				custom, err := srv.Create(ctx, models.Rule{
					Name:       "custom-keep",
					Vendor:     "CustomVendor",
					Category:   "Backup",
					OsvVerdict: models.OsvSupported,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{
						models.ConditionInput{Name: "name", Expression: `Name = "custom-vm"`},
					},
				})
				Expect(err).NotTo(HaveOccurred())

				// Act
				report := importRules(validRule("alpha"), validRule("beta"))

				// Assert
				Expect(report.Imported).To(Equal(2))
				Expect(report.Skipped).To(BeZero())

				rules := rulesByName()
				Expect(rules).To(HaveLen(3))

				kept := rules["custom-keep"]
				Expect(kept.ID).To(Equal(custom.ID))
				Expect(kept.RuleKind).To(Equal(models.CustomRule))
				Expect(kept.Vendor).To(Equal("CustomVendor"))
				Expect(kept.Conditions).To(ConsistOf(
					models.ExpressionCondition{
						Name:       "name",
						Tier:       6,
						Expression: `Name = "custom-vm"`,
					},
				))

				Expect(rules["alpha"].RuleKind).To(Equal(models.DefaultRule))
				Expect(rules["beta"].RuleKind).To(Equal(models.DefaultRule))
			})
		})

		When("the import file is imported again with a different set", func() {
			// Given two imported default rules
			// When a second import runs with one of them and two new rules
			// Then the matching rule is updated in place and the others are created
			It("should update the matching rules and keep the others", func() {
				// Arrange
				first := importRules(validRule("alpha"), validRule("beta"))
				Expect(first.Imported).To(Equal(2))

				before := rulesByName()
				alphaID := before["alpha"].ID

				// Act
				second := importRules(
					validRule("alpha"),
					validRule("gamma"),
					validRule("delta"),
				)

				// Assert
				Expect(second.Imported).To(Equal(3))
				Expect(second.Skipped).To(BeZero())

				after := rulesByName()
				Expect(after).To(HaveLen(4))
				Expect(after).To(HaveKey("alpha"))
				Expect(after).To(HaveKey("beta"))
				Expect(after).To(HaveKey("gamma"))
				Expect(after).To(HaveKey("delta"))

				// The upsert keeps the id of a rule that already exists.
				Expect(after["alpha"].ID).To(Equal(alphaID))
				Expect(after["alpha"].RuleKind).To(Equal(models.DefaultRule))
			})
		})

		When("the same file is imported twice", func() {
			// Given a file that was already imported
			// When the same file is imported again
			// Then nothing is added and the stored rules are unchanged
			It("should not duplicate rules or conditions", func() {
				// Arrange
				Expect(importRules(validRule("alpha"), validRule("beta")).Imported).To(Equal(2))

				before := rulesByName()

				// Act
				report := importRules(validRule("alpha"), validRule("beta"))

				// Assert
				Expect(report.Imported).To(Equal(2))
				Expect(report.Skipped).To(BeZero())
				Expect(report.Errors).To(BeEmpty())

				after := rulesByName()
				Expect(after).To(HaveLen(2))
				Expect(after["alpha"].ID).To(Equal(before["alpha"].ID))
				Expect(after["beta"].ID).To(Equal(before["beta"].ID))

				var conditionCount int
				Expect(sqlDB.QueryRowContext(ctx,
					`SELECT COUNT(*) FROM rule_conditions`,
				).Scan(&conditionCount)).To(Succeed())
				Expect(conditionCount).To(Equal(2))
			})
		})

		When("a file rule matches an existing default rule", func() {
			// Given a default rule stored with a different vendor and condition
			// When the file is imported
			// Then the rule keeps its id and both its fields and its conditions are replaced
			It("should replace the fields and the conditions", func() {
				// Arrange
				Expect(importRules(validRule("alpha")).Imported).To(Equal(1))

				before := rulesByName()
				alphaID := before["alpha"].ID

				changed := validRule("alpha")
				changed["vendor"] = "ChangedVendor"
				changed["conditions"] = []map[string]any{
					{"name": "annotation", "expression": `Annotation = "changed"`},
				}

				// Act
				report := importRules(changed)

				// Assert
				Expect(report.Imported).To(Equal(1))
				Expect(report.Skipped).To(BeZero())
				Expect(report.Errors).To(BeEmpty())

				rules := rulesByName()
				Expect(rules).To(HaveLen(1))

				alpha := rules["alpha"]
				Expect(alpha.ID).To(Equal(alphaID))
				Expect(alpha.Vendor).To(Equal("ChangedVendor"))
				Expect(alpha.Conditions).To(ConsistOf(
					models.ExpressionCondition{
						Name:       "annotation",
						Tier:       2,
						Expression: `Annotation = "changed"`,
					},
				))

				var conditionCount int
				Expect(sqlDB.QueryRowContext(ctx,
					`SELECT COUNT(*) FROM rule_conditions`,
				).Scan(&conditionCount)).To(Succeed())
				Expect(conditionCount).To(Equal(1))
			})
		})

		When("an existing default rule was deactivated by the user", func() {
			// Given a default rule the user turned off
			// When the rule is imported again with a different definition
			// Then the definition is replaced but the rule stays off
			It("should keep the state set by the user", func() {
				// Arrange
				Expect(importRules(validRule("alpha")).Imported).To(Equal(1))

				before := rulesByName()
				alphaID := before["alpha"].ID
				Expect(srv.Activate(ctx, alphaID, false)).To(Succeed())

				changed := validRule("alpha")
				changed["vendor"] = "ChangedVendor"

				// Act
				report := importRules(changed)

				// Assert
				Expect(report.Imported).To(Equal(1))
				Expect(report.Skipped).To(BeZero())
				Expect(report.Errors).To(BeEmpty())

				rules := rulesByName()
				Expect(rules).To(HaveLen(1))
				Expect(rules["alpha"].ID).To(Equal(alphaID))
				Expect(rules["alpha"].Vendor).To(Equal("ChangedVendor"))
				Expect(rules["alpha"].Active).To(BeFalse())
			})

			// Given one active and one inactive default rule
			// When both are imported again
			// Then each rule keeps its own stored state
			It("should keep the state of every rule independently", func() {
				// Arrange
				Expect(importRules(validRule("alpha"), validRule("beta")).Imported).To(Equal(2))

				before := rulesByName()
				Expect(srv.Activate(ctx, before["alpha"].ID, true)).To(Succeed())
				Expect(srv.Activate(ctx, before["beta"].ID, false)).To(Succeed())

				changedAlpha := validRule("alpha")
				changedAlpha["vendor"] = "ChangedAlpha"

				changedBeta := validRule("beta")
				changedBeta["vendor"] = "ChangedBeta"

				// Act
				report := importRules(changedAlpha, changedBeta)

				// Assert
				Expect(report.Imported).To(Equal(2))
				Expect(report.Skipped).To(BeZero())

				rules := rulesByName()
				Expect(rules["alpha"].Vendor).To(Equal("ChangedAlpha"))
				Expect(rules["alpha"].Active).To(BeTrue())
				Expect(rules["beta"].Vendor).To(Equal("ChangedBeta"))
				Expect(rules["beta"].Active).To(BeFalse())
			})
		})

		When("an imported rule has no stored counterpart", func() {
			// Given an empty rules table
			// When a rule is imported, deactivated and imported again
			// Then the new rule starts active and the second import keeps the user state
			It("should start active and keep the state set by the user", func() {
				// Act: first import creates the rule active by default
				report := importRules(validRule("alpha"))

				// Assert
				Expect(report.Imported).To(Equal(1))
				Expect(rulesByName()["alpha"].Active).To(BeTrue())

				// Act: the user deactivates the rule
				alphaID := rulesByName()["alpha"].ID
				Expect(srv.Activate(ctx, alphaID, false)).To(Succeed())

				// Act: the rule is imported again
				report = importRules(validRule("alpha"))

				// Assert
				Expect(report.Imported).To(Equal(1))
				Expect(rulesByName()["alpha"].Active).To(BeFalse())
			})
		})

		When("the import file contains duplicate rule names", func() {
			// Given two definitions with the same name
			// When the file is imported
			// Then the first is inserted and the duplicate is reported
			It("should report the duplicate and keep the first rule", func() {
				// Arrange
				first := validRule("duplicate")
				first["vendor"] = "FirstVendor"

				second := validRule("duplicate")
				second["vendor"] = "SecondVendor"

				// Act
				report := importRules(first, second)

				// Assert
				Expect(report.Imported).To(Equal(1))
				Expect(report.Skipped).To(Equal(1))
				Expect(report.Errors).To(HaveLen(1))
				Expect(report.Errors[0].Name).To(Equal("duplicate"))
				Expect(report.Errors[0].Err.Error()).To(ContainSubstring("duplicate rule name"))

				rules := rulesByName()
				Expect(rules).To(HaveLen(1))
				Expect(rules["duplicate"].Vendor).To(Equal("FirstVendor"))
			})
		})

		When("a file rule conflicts with an existing custom rule", func() {
			// Given a stored custom rule
			// When the import file contains a rule with the same name
			// Then the conflicting file rule is skipped and the custom rule is unchanged
			It("should skip the conflicting rule and keep the custom rule", func() {
				// Arrange
				custom, err := srv.Create(ctx, models.Rule{
					Name:       "custom-keep",
					Vendor:     "CustomVendor",
					Category:   "Backup",
					OsvVerdict: models.OsvSupported,
					Confidence: models.ConfidenceHighLevel,
					MinMatches: 1,
					Conditions: []any{
						models.ConditionInput{Name: "name", Expression: `Name = "custom-vm"`},
					},
				})
				Expect(err).NotTo(HaveOccurred())

				conflicting := validRule("custom-keep")
				conflicting["vendor"] = "FileVendor"

				// Act
				report := importRules(conflicting, validRule("new-default"))

				// Assert
				Expect(report.Imported).To(Equal(1))
				Expect(report.Skipped).To(Equal(1))
				Expect(report.Errors).To(HaveLen(1))
				Expect(report.Errors[0].Name).To(Equal("custom-keep"))
				Expect(report.Errors[0].Err.Error()).To(ContainSubstring("custom rule with the same name already exists"))

				rules := rulesByName()
				Expect(rules).To(HaveLen(2))

				kept := rules["custom-keep"]
				Expect(kept.ID).To(Equal(custom.ID))
				Expect(kept.RuleKind).To(Equal(models.CustomRule))
				Expect(kept.Vendor).To(Equal("CustomVendor"))

				Expect(rules["new-default"].RuleKind).To(Equal(models.DefaultRule))
			})
		})

		// Given a file with one valid rule and one invalid rule
		// When the file is imported
		// Then the valid rule is added and the invalid one is reported
		DescribeTable("should import valid rules and report invalid ones",
			func(bad map[string]any, message string) {
				// Act
				report := importRules(validRule("good"), bad)

				// Assert
				Expect(report.Imported).To(Equal(1))
				Expect(report.Skipped).To(Equal(1))
				Expect(report.Errors).To(HaveLen(1))
				Expect(report.Errors[0].Name).To(Equal("bad"))
				Expect(report.Errors[0].Err.Error()).To(ContainSubstring(message))

				rules := rulesByName()
				Expect(rules).To(HaveKey("good"))
				Expect(rules).NotTo(HaveKey("bad"))
			},
			Entry("unknown confidence", invalidRule("bad", "confidence", "impossible"), `unknown confidence`),
			Entry("unknown osvVerdict", invalidRule("bad", "osvVerdict", "maybe"), `unknown osvVerdict`),
			Entry("no conditions", invalidRule("bad", "conditions", []map[string]any{}), `has no conditions`),
			Entry("minMatched larger than condition count", invalidRule("bad", "minMatched", 2), `minMatched`),
			Entry("duplicate condition names", ruleWithDuplicateConditions("bad"), `duplicate condition name`),
			Entry("unknown condition name", ruleWithCondition("bad", "bogus", `Name = "vm"`), `unknown condition`),
			Entry("invalid expression", ruleWithCondition("bad", "name", `Name =`), `invalid expression`),
		)

		When("the import file has no valid rules", func() {
			// Given an existing default rule
			// When an import file contains only invalid rules
			// Then the existing default rules are kept
			It("should keep the existing default rules", func() {
				// Arrange
				Expect(importRules(validRule("alpha")).Imported).To(Equal(1))

				bad := validRule("bad")
				bad["confidence"] = "impossible"

				// Act
				report := importRules(bad)

				// Assert
				Expect(report.Imported).To(BeZero())
				Expect(report.Skipped).To(Equal(1))
				Expect(report.Errors).To(HaveLen(1))

				rules := rulesByName()
				Expect(rules).To(HaveKey("alpha"))
				Expect(rules).NotTo(HaveKey("bad"))
			})
		})
	})
})
