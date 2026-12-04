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

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	"github.com/kubev2v/assisted-migration-agent/test"
)

var _ = Describe("ApplianceResultsStore", Ordered, func() {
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

	Context("Given appliance detection results", func() {
		newResult := func(vmID string, ruleID int64, conditions ...models.ConditionResult) models.DetectionResult {
			return models.DetectionResult{
				VirtualMachineID:   vmID,
				VirtualMachineName: vmID + "-name",
				RuleID:             ruleID,
				RuleName:           fmt.Sprintf("rule-%d", ruleID),
				RuleVendor:         "vendor",
				RuleCategory:       "category",
				RuleKind:           models.CustomRule,
				RuleMinMatches:     1,
				RuleOsvVerdict:     models.OsvConditional,
				RuleConfidence:     models.ConfidenceHighLevel,
				Confidence:         models.ConfidenceMediumLevel,
				Status:             models.MatchedStatus,
				Conditions:         conditions,
			}
		}

		// skippedResult is a rule that did not run: the snapshot keeps the verdict so
		// the counts add up, and the rule carries no evidence.
		skippedResult := func(vmID string, ruleID int64) models.DetectionResult {
			return models.DetectionResult{
				VirtualMachineID:   vmID,
				VirtualMachineName: vmID + "-name",
				RuleID:             ruleID,
				RuleName:           fmt.Sprintf("rule-%d", ruleID),
				RuleVendor:         "vendor",
				RuleCategory:       "category",
				RuleKind:           models.DefaultRule,
				RuleMinMatches:     2,
				RuleOsvVerdict:     models.OsvBlocked,
				RuleConfidence:     models.ConfidenceHighLevel,
				Status:             models.SkippedStatus,
			}
		}

		// The store persists the verdict the caller decided on, so a rule that did not
		// match because a condition had no data is stored as data_unavailable.
		resultWithStatus := func(status models.StatusType, vmID string, ruleID int64, conditions ...models.ConditionResult) models.DetectionResult {
			result := newResult(vmID, ruleID, conditions...)
			result.Status = status
			return result
		}

		// Tiers follow the rule definition: they order the conditions of a result and
		// drive the confidence it earns.
		condition := func(name, description string, tier int, status models.StatusType) models.ConditionResult {
			return models.ConditionResult{
				Name:        name,
				Description: description,
				Tier:        tier,
				Status:      status,
			}
		}

		matched := func(name, description string) models.ConditionResult {
			c := condition(name, description, 1, models.MatchedStatus)
			c.VMValue = map[string]any{"guestId": "rhel9_64Guest"}
			return c
		}

		notMatched := func(name, description string) models.ConditionResult {
			return condition(name, description, 5, models.NoMatchStatus)
		}

		dataUnavailable := func(name, description string) models.ConditionResult {
			return condition(name, description, 3, models.DataUnavailableStatus)
		}

		AfterEach(func() {
			for _, table := range []string{"appliance_condition_results", "appliance_rule_results", "vinfo"} {
				_, err := s.Querier().ExecContext(ctx, "DELETE FROM "+table)
				Expect(err).NotTo(HaveOccurred())
			}
		})

		When("results are inserted", func() {
			// Given two VMs matched by rules with conditions
			// When the results are inserted and listed
			// Then there is one result per VM and rule, carrying its conditions
			It("should store and list one result per vm and rule", func() {
				// Act
				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1,
						matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`),
						notMatched("disk_500", "disk_geometry_exact"),
					),
					newResult("vm-2", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
				})).To(Succeed())

				results, err := s.ApplianceResults().ListResults(ctx, nil)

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
				Expect(first.RuleKind).To(Equal(models.CustomRule))
				Expect(first.RuleMinMatches).To(Equal(1))
				Expect(first.RuleConfidence).To(Equal(models.ConfidenceHighLevel))
				Expect(first.Confidence).To(Equal(models.ConfidenceMediumLevel))
				Expect(first.Status).To(Equal(models.MatchedStatus))
				// Conditions come back in tier order, not in insertion order.
				Expect(first.Conditions).To(Equal([]models.ConditionResult{
					matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`),
					notMatched("disk_500", "disk_geometry_exact"),
				}))

				Expect(results[1].VirtualMachineID).To(Equal("vm-2"))
				Expect(results[1].Conditions).To(HaveLen(1))
			})
		})

		When("conditions are listed", func() {
			// Given a result whose conditions were inserted out of tier order
			// When the result is listed
			// Then the conditions come back in tier order
			It("should order the conditions by tier", func() {
				// Arrange
				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1,
						notMatched("disk_500", "disk_geometry_exact"),
						matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`),
						dataUnavailable("annotation", "Annotation ~ /legacy/"),
					),
				})).To(Succeed())

				// Act
				results, err := s.ApplianceResults().ListResults(ctx, nil)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))
				Expect(results[0].Conditions).To(Equal([]models.ConditionResult{
					matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`),
					dataUnavailable("annotation", "Annotation ~ /legacy/"),
					notMatched("disk_500", "disk_geometry_exact"),
				}))
			})
		})

		When("a result carries no conditions", func() {
			// Given a rule that did not run
			// When it is inserted
			// Then the verdict is stored without evidence so the counts still add up
			It("should store a skipped verdict without conditions", func() {
				// Act
				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					skippedResult("vm-1", 7),
				})).To(Succeed())

				results, err := s.ApplianceResults().ListResults(ctx, nil)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))
				Expect(results[0].VirtualMachineID).To(Equal("vm-1"))
				Expect(results[0].Status).To(Equal(models.SkippedStatus))
				Expect(results[0].RuleMinMatches).To(Equal(2))
				Expect(results[0].Conditions).To(BeEmpty())
			})
		})

		When("a result is inserted twice without clearing", func() {
			// Given the same (vm, rule) pair written twice
			// When the second insert runs
			// Then the stored row is kept and the insert succeeds
			It("should keep the existing row", func() {
				// Arrange
				result := newResult("vm-1", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`))
				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{result})).To(Succeed())

				// Act
				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{result})).To(Succeed())

				// Assert
				results, err := s.ApplianceResults().ListResults(ctx, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))

				var conditionRows int
				Expect(s.Querier().QueryRowContext(ctx, `SELECT count(*) FROM appliance_condition_results`).Scan(&conditionRows)).To(Succeed())
				Expect(conditionRows).To(Equal(1))
			})
		})

		When("results are cleared", func() {
			// Given stored results
			// When they are cleared twice
			// Then the table is empty and clearing stays idempotent
			It("should remove every row and be idempotent", func() {
				// Arrange
				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
					newResult("vm-2", 2, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
				})).To(Succeed())

				// Act
				Expect(s.ApplianceResults().ClearResults(ctx)).To(Succeed())
				Expect(s.ApplianceResults().ClearResults(ctx)).To(Succeed())

				// Assert
				results, err := s.ApplianceResults().ListResults(ctx, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(BeEmpty())

				var conditionRows, ruleRows int
				Expect(s.Querier().QueryRowContext(ctx, `SELECT count(*) FROM appliance_condition_results`).Scan(&conditionRows)).To(Succeed())
				Expect(s.Querier().QueryRowContext(ctx, `SELECT count(*) FROM appliance_rule_results`).Scan(&ruleRows)).To(Succeed())
				Expect(conditionRows).To(BeZero())
				Expect(ruleRows).To(BeZero())
			})
		})

		When("clear and insert run in one transaction", func() {
			// Given stored results and a rollback
			// When the transaction fails after the clear
			// Then the previous results and not the new ones survive
			It("should keep the previous results on rollback", func() {
				// Arrange
				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
				})).To(Succeed())

				expectedErr := fmt.Errorf("stop")

				// Act
				err := s.WithTx(ctx, func(txCtx context.Context) error {
					if err := s.ApplianceResults().ClearResults(txCtx); err != nil {
						return err
					}

					if err := s.ApplianceResults().InsertResults(txCtx, []models.DetectionResult{
						newResult("vm-2", 2, matched("disk_500", "disk_geometry_exact")),
					}); err != nil {
						return err
					}

					return expectedErr
				})

				// Assert
				Expect(err).To(MatchError(expectedErr))

				results, listErr := s.ApplianceResults().ListResults(ctx, nil)
				Expect(listErr).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))
				Expect(results[0].VirtualMachineID).To(Equal("vm-1"))
			})
		})

		When("one result carries many conditions", func() {
			// Given one result with 600 conditions
			// When it is inserted in a single statement
			// Then every condition is stored
			It("should store all rows", func() {
				// Arrange
				conditions := make([]models.ConditionResult, 0, 600)
				for i := int64(1); i <= 600; i++ {
					conditions = append(conditions, matched(fmt.Sprintf("condition-%d", i), fmt.Sprintf("CpuCount = %d", i)))
				}

				// Act
				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1, conditions...),
				})).To(Succeed())

				results, err := s.ApplianceResults().ListResults(ctx, nil)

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
				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
					newResult("vm-2", 2, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
				})).To(Succeed())

				// Act
				results, err := s.ApplianceResults().ListResults(ctx, sq.Eq{"r.rule_id": 2})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))
				Expect(results[0].RuleID).To(Equal(int64(2)))
			})
		})

		When("results are filtered by a rule verdict", func() {
			// Given two rules on the same VM that disagree on the outcome
			// When the list is filtered by verdict
			// Then only the rule carrying that verdict is returned
			It("should return only the rules with that verdict", func() {
				// Arrange
				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
					resultWithStatus(models.DataUnavailableStatus, "vm-1", 2,
						notMatched("mount", "MountPrefix = '/data'"),
						dataUnavailable("disk_500", "disk_geometry_exact"),
					),
				})).To(Succeed())

				// Act
				results, err := s.ApplianceResults().ListResults(ctx, sq.Eq{"r.result": models.DataUnavailableStatus})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(1))
				Expect(results[0].RuleID).To(Equal(int64(2)))
				Expect(results[0].Conditions).To(HaveLen(2))
			})
		})

		When("results are listed for one vm", func() {
			// Given two VMs where the first one has a skipped rule
			// When the list is filtered by vm id
			// Then every verdict of that VM is returned, including the skipped one
			It("should return every rule of that vm", func() {
				// Arrange
				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
					skippedResult("vm-1", 2),
					newResult("vm-2", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
				})).To(Succeed())

				// Act
				results, err := s.ApplianceResults().ListResults(ctx, sq.Eq{"r.vm_id": "vm-1"})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(results).To(HaveLen(2))
				Expect(results[0].RuleID).To(Equal(int64(1)))
				Expect(results[1].RuleID).To(Equal(int64(2)))
				Expect(results[1].Status).To(Equal(models.SkippedStatus))
				Expect(results[1].Conditions).To(BeEmpty())
			})
		})

		When("results are paginated", func() {
			// Given three (vm, rule) pairs with two conditions each
			// When a page of one pair is requested
			// Then the result is not split across pages
			It("should paginate over pairs and keep each result whole", func() {
				// Arrange
				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`), matched("disk_500", "disk_geometry_exact")),
					newResult("vm-1", 2, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`), matched("disk_500", "disk_geometry_exact")),
					newResult("vm-2", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`), matched("disk_500", "disk_geometry_exact")),
				})).To(Succeed())

				// Act
				results, err := s.ApplianceResults().ListResults(ctx, nil,
					store.WithOrderBy("r.rule_id DESC"),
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

		When("rule evaluation summaries are listed", func() {
			// Given three VMs: one with a rule in every verdict, one with a single
			// match, and one without results
			// When the summaries are listed
			// Then every VM appears with the verdicts counted per bucket
			It("should count each verdict per vm and keep vms without results", func() {
				// Arrange
				insertVM("vm-1", "alpha")
				insertVM("vm-2", "beta")
				insertVM("vm-3", "gamma")

				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
					resultWithStatus(models.NoMatchStatus, "vm-1", 2, notMatched("disk_500", "disk_geometry_exact")),
					resultWithStatus(models.DataUnavailableStatus, "vm-1", 3,
						notMatched("mount", "MountPrefix = '/data'"),
						dataUnavailable("annotation", "Annotation ~ /legacy/"),
					),
					skippedResult("vm-1", 4),
					newResult("vm-2", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
				})).To(Succeed())

				// Act
				summaries, err := s.ApplianceResults().ListRuleEvaluationSummaries(ctx, nil)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(summaries).To(Equal([]models.RuleEvaluationSummary{
					{
						VirtualMachineID:     "vm-1",
						VirtualMachineName:   "alpha",
						TotalRuleCount:       4,
						MatchingRuleCount:    1,
						UnmatchedRuleCount:   1,
						MissingDataRuleCount: 1,
						SkippedRuleCount:     1,
					},
					{
						VirtualMachineID:   "vm-2",
						VirtualMachineName: "beta",
						TotalRuleCount:     1,
						MatchingRuleCount:  1,
					},
					{
						VirtualMachineID:   "vm-3",
						VirtualMachineName: "gamma",
					},
				}))
			})
		})

		When("rule evaluation summaries are filtered and sorted", func() {
			// Given three VMs with different verdict mixtures
			// When a filter targets a counted column and a sort orders by another
			// Then the filter runs on the counts and the order follows the field
			It("should filter and sort on the counted columns", func() {
				// Arrange
				insertVM("vm-1", "alpha")
				insertVM("vm-2", "beta")
				insertVM("vm-3", "gamma")

				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
					resultWithStatus(models.NoMatchStatus, "vm-1", 2, notMatched("disk_500", "disk_geometry_exact")),
					resultWithStatus(models.NoMatchStatus, "vm-1", 3, notMatched("mount", "MountPrefix = '/data'")),
					newResult("vm-2", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
					resultWithStatus(models.NoMatchStatus, "vm-2", 2, notMatched("disk_500", "disk_geometry_exact")),
					skippedResult("vm-3", 1),
				})).To(Succeed())

				// Act
				unmatched, err := s.ApplianceResults().ListRuleEvaluationSummaries(ctx,
					sq.Gt{"unmatched_rule_count": 0},
					store.WithRuleEvaluationSort([]store.SortParam{{Field: "unmatchedRuleCount", Desc: true}}),
				)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(unmatched).To(HaveLen(2))
				Expect(unmatched[0].VirtualMachineID).To(Equal("vm-1"))
				Expect(unmatched[0].UnmatchedRuleCount).To(Equal(2))
				Expect(unmatched[1].VirtualMachineID).To(Equal("vm-2"))
				Expect(unmatched[1].UnmatchedRuleCount).To(Equal(1))

				// Act
				skipped, err := s.ApplianceResults().ListRuleEvaluationSummaries(ctx, sq.Eq{"skipped_rule_count": 1})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(skipped).To(HaveLen(1))
				Expect(skipped[0].VirtualMachineID).To(Equal("vm-3"))

				// Act
				byName, err := s.ApplianceResults().ListRuleEvaluationSummaries(ctx, nil,
					store.WithRuleEvaluationSort([]store.SortParam{{Field: "name", Desc: true}}),
				)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(byName).To(HaveLen(3))
				Expect(byName[0].VirtualMachineID).To(Equal("vm-3"))
				Expect(byName[2].VirtualMachineID).To(Equal("vm-1"))
			})
		})

		When("rule evaluation summaries are sorted by an unknown field", func() {
			// Given three VMs
			// When the sort field is not in the whitelist
			// Then the sort is ignored and the default order is kept
			It("should ignore the unknown field", func() {
				// Arrange
				insertVM("vm-2", "beta")
				insertVM("vm-1", "alpha")

				// Act
				summaries, err := s.ApplianceResults().ListRuleEvaluationSummaries(ctx, nil,
					store.WithRuleEvaluationSort([]store.SortParam{{Field: "notAField"}}),
				)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(summaries).To(HaveLen(2))
				Expect(summaries[0].VirtualMachineID).To(Equal("vm-1"))
				Expect(summaries[1].VirtualMachineID).To(Equal("vm-2"))
			})
		})

		When("rule evaluation summaries are paginated", func() {
			// Given three VMs
			// When a page is requested and the same rows are counted
			// Then the page holds the requested rows and the count covers every row
			It("should paginate and count the same rows", func() {
				// Arrange
				insertVM("vm-1", "alpha")
				insertVM("vm-2", "beta")
				insertVM("vm-3", "gamma")

				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					newResult("vm-1", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
					newResult("vm-2", 1, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`)),
					skippedResult("vm-3", 1),
				})).To(Succeed())

				// Act
				total, err := s.ApplianceResults().CountRuleEvaluationSummaries(ctx, nil)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(total).To(Equal(3))

				// Act
				filtered, err := s.ApplianceResults().CountRuleEvaluationSummaries(ctx, sq.Eq{"matching_rule_count": 1})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(filtered).To(Equal(2))

				// Act
				page, err := s.ApplianceResults().ListRuleEvaluationSummaries(ctx, nil,
					store.WithLimit(1),
					store.WithOffset(2),
				)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(page).To(HaveLen(1))
				Expect(page[0].VirtualMachineID).To(Equal("vm-3"))
			})
		})

		When("the snapshot is grouped into appliances", func() {
			// rule is a snapshot row of a rule with the attributes the appliance is
			// built from.
			rule := func(vmID string, ruleID int64, name, vendor string, verdict models.OsvVerdict, confidence models.ConfidenceLevel) models.DetectionResult {
				result := newResult(vmID, ruleID, matched("os_rhel", `OsName = "Red Hat Enterprise Linux"`))
				result.RuleName = name
				result.RuleVendor = vendor
				result.RuleOsvVerdict = verdict
				result.Confidence = confidence
				return result
			}

			// Given three rules across three VMs
			It("should group the rows into one appliance per rule", func() {
				// Arrange
				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					rule("vm-1", 1, "DataSync", "AWS", models.OsvSupported, models.ConfidenceMediumLevel),
					rule("vm-2", 1, "DataSync", "AWS", models.OsvSupported, models.ConfidenceHighLevel),
					rule("vm-1", 2, "BIG-IP", "F5", models.OsvBlocked, models.ConfidenceLowerLevel),
					rule("vm-3", 3, "Oracle DB", "Oracle", models.OsvConditional, models.ConfidenceHighLevel),
				})).To(Succeed())

				// Act
				appliances, err := s.ApplianceResults().ListAppliances(ctx, nil)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(appliances).To(HaveLen(3))

				Expect(appliances[0].RuleID).To(Equal(int64(1)))
				Expect(appliances[0].Name).To(Equal("DataSync"))
				Expect(appliances[0].Vendor).To(Equal("AWS"))
				Expect(appliances[0].Category).To(Equal("category"))
				Expect(appliances[0].OsvVerdict).To(Equal(models.OsvSupported))
				Expect(appliances[0].Confidence).To(Equal(models.ConfidenceHighLevel))
				Expect(appliances[0].VMCount).To(Equal(2))
				Expect(appliances[0].VMs).To(HaveLen(2))
				Expect(appliances[0].VMs[0].VMID).To(Equal("vm-1"))
				Expect(appliances[0].VMs[0].VMName).To(Equal("vm-1-name"))
				Expect(appliances[0].VMs[0].Confidence).To(Equal(models.ConfidenceMediumLevel))
				Expect(appliances[0].VMs[1].VMID).To(Equal("vm-2"))
				Expect(appliances[0].VMs[1].Confidence).To(Equal(models.ConfidenceHighLevel))

				Expect(appliances[1].RuleID).To(Equal(int64(2)))
				Expect(appliances[1].VMCount).To(Equal(1))
				Expect(appliances[1].Confidence).To(Equal(models.ConfidenceLowerLevel))
				Expect(appliances[1].VMs).To(HaveLen(1))
				Expect(appliances[1].VMs[0].VMID).To(Equal("vm-1"))

				Expect(appliances[2].VMs).To(HaveLen(1))
				Expect(appliances[2].VMs[0].VMID).To(Equal("vm-3"))

				// The VMs listed are exactly the ones counted.
				for _, appliance := range appliances {
					Expect(appliance.VMs).To(HaveLen(appliance.VMCount))
				}
			})

			// Given a rule that matched one VM and did not match another
			It("should build the appliance from the rows the filter selects", func() {
				// Arrange
				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					rule("vm-1", 1, "DataSync", "AWS", models.OsvSupported, models.ConfidenceHighLevel),
					resultWithStatus(models.NoMatchStatus, "vm-2", 1, notMatched("os_rhel", `OsName = "Other Linux"`)),
					rule("vm-1", 2, "BIG-IP", "F5", models.OsvBlocked, models.ConfidenceLowerLevel),
				})).To(Succeed())

				// Act
				appliances, err := s.ApplianceResults().ListAppliances(ctx, sq.Eq{"r.result": models.MatchedStatus})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(appliances).To(HaveLen(2))
				Expect(appliances[0].RuleID).To(Equal(int64(1)))
				Expect(appliances[0].VMCount).To(Equal(1))
				Expect(appliances[0].VMs).To(HaveLen(1))
				Expect(appliances[0].VMs[0].VMID).To(Equal("vm-1"))
				Expect(appliances[1].RuleID).To(Equal(int64(2)))
				Expect(appliances[1].VMCount).To(Equal(1))
			})

			// Given three rules with different vendors and verdicts
			It("should sort by the aggregated fields", func() {
				// Arrange
				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					rule("vm-1", 1, "DataSync", "AWS", models.OsvSupported, models.ConfidenceMediumLevel),
					rule("vm-2", 1, "DataSync", "AWS", models.OsvSupported, models.ConfidenceHighLevel),
					rule("vm-1", 2, "BIG-IP", "F5", models.OsvBlocked, models.ConfidenceLowerLevel),
					rule("vm-3", 3, "Oracle DB", "Oracle", models.OsvConditional, models.ConfidenceHighLevel),
				})).To(Succeed())

				// Act
				byName, err := s.ApplianceResults().ListAppliances(ctx, nil,
					store.WithApplianceSort([]store.SortParam{{Field: "name"}}),
				)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(byName).To(HaveLen(3))
				Expect(byName[0].Name).To(Equal("BIG-IP"))
				Expect(byName[1].Name).To(Equal("DataSync"))
				Expect(byName[2].Name).To(Equal("Oracle DB"))

				// Act
				byVMCount, err := s.ApplianceResults().ListAppliances(ctx, nil,
					store.WithApplianceSort([]store.SortParam{{Field: "vmCount", Desc: true}}),
				)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(byVMCount[0].Name).To(Equal("DataSync"))
				Expect(byVMCount[0].VMCount).To(Equal(2))
				Expect(byVMCount[0].VMs).To(HaveLen(2))
				// Equal counts fall back to the rule id, so the page stays stable.
				Expect(byVMCount[1].Name).To(Equal("BIG-IP"))
				Expect(byVMCount[2].Name).To(Equal("Oracle DB"))

				// Act
				byConfidence, err := s.ApplianceResults().ListAppliances(ctx, nil,
					store.WithApplianceSort([]store.SortParam{{Field: "confidence", Desc: true}}),
				)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(byConfidence[0].Name).To(Equal("DataSync"))
				Expect(byConfidence[1].Name).To(Equal("Oracle DB"))
				Expect(byConfidence[2].Name).To(Equal("BIG-IP"))

				// Act
				byReadiness, err := s.ApplianceResults().ListAppliances(ctx, nil,
					store.WithApplianceSort([]store.SortParam{{Field: "migrationReadiness"}}),
				)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(byReadiness[0].Name).To(Equal("DataSync"))
				Expect(byReadiness[0].OsvVerdict).To(Equal(models.OsvSupported))
				Expect(byReadiness[1].Name).To(Equal("Oracle DB"))
				Expect(byReadiness[1].OsvVerdict).To(Equal(models.OsvConditional))
				Expect(byReadiness[2].Name).To(Equal("BIG-IP"))
				Expect(byReadiness[2].OsvVerdict).To(Equal(models.OsvBlocked))

				// Act
				byVendor, err := s.ApplianceResults().ListAppliances(ctx, nil,
					store.WithApplianceSort([]store.SortParam{{Field: "vendor", Desc: true}}),
				)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(byVendor[0].Vendor).To(Equal("Oracle"))
				Expect(byVendor[1].Vendor).To(Equal("F5"))
				Expect(byVendor[2].Vendor).To(Equal("AWS"))

				// Act
				byRuleID, err := s.ApplianceResults().ListAppliances(ctx, nil,
					store.WithApplianceSort([]store.SortParam{{Field: "ruleId", Desc: true}}),
				)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(byRuleID[0].RuleID).To(Equal(int64(3)))
				Expect(byRuleID[2].RuleID).To(Equal(int64(1)))
			})

			// Given an unknown field and an appliance
			It("should ignore the unknown field", func() {
				// Arrange
				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					rule("vm-1", 2, "BIG-IP", "F5", models.OsvBlocked, models.ConfidenceLowerLevel),
					rule("vm-1", 1, "DataSync", "AWS", models.OsvSupported, models.ConfidenceHighLevel),
				})).To(Succeed())

				// Act
				appliances, err := s.ApplianceResults().ListAppliances(ctx, nil,
					store.WithApplianceSort([]store.SortParam{{Field: "notAField"}}),
				)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(appliances).To(HaveLen(2))
				Expect(appliances[0].RuleID).To(Equal(int64(1)))
				Expect(appliances[1].RuleID).To(Equal(int64(2)))
			})

			// Given three appliances, one of them with two VMs
			It("should paginate over the sorted appliances", func() {
				// Arrange
				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					rule("vm-1", 1, "DataSync", "AWS", models.OsvSupported, models.ConfidenceHighLevel),
					rule("vm-2", 1, "DataSync", "AWS", models.OsvSupported, models.ConfidenceHighLevel),
					rule("vm-1", 2, "BIG-IP", "F5", models.OsvBlocked, models.ConfidenceLowerLevel),
					rule("vm-3", 3, "Oracle DB", "Oracle", models.OsvConditional, models.ConfidenceHighLevel),
				})).To(Succeed())

				sorts := store.WithApplianceSort([]store.SortParam{{Field: "vmCount", Desc: true}})

				// Act: the three pages the sort splits the appliances into
				first, err := s.ApplianceResults().ListAppliances(ctx, nil, sorts, store.WithLimit(1))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(first).To(HaveLen(1))
				Expect(first[0].Name).To(Equal("DataSync"))
				Expect(first[0].VMs).To(HaveLen(2))

				// Act
				second, err := s.ApplianceResults().ListAppliances(ctx, nil, sorts, store.WithLimit(1), store.WithOffset(1))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(second).To(HaveLen(1))
				// Equal counts fall back to the rule id, so a page boundary never
				// repeats or skips an appliance.
				Expect(second[0].Name).To(Equal("BIG-IP"))
				Expect(second[0].VMs).To(HaveLen(1))

				// Act
				third, err := s.ApplianceResults().ListAppliances(ctx, nil, sorts, store.WithLimit(1), store.WithOffset(2))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(third).To(HaveLen(1))
				Expect(third[0].Name).To(Equal("Oracle DB"))

				// Act: past the last appliance
				beyond, err := s.ApplianceResults().ListAppliances(ctx, nil, sorts, store.WithLimit(1), store.WithOffset(3))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(beyond).To(BeEmpty())

				// Act
				total, err := s.ApplianceResults().CountAppliances(ctx, nil)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(total).To(Equal(3))
			})

			// Given a filter that only some rows match
			It("should count the appliances the filter selects", func() {
				// Arrange
				Expect(s.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
					rule("vm-1", 1, "DataSync", "AWS", models.OsvSupported, models.ConfidenceHighLevel),
					rule("vm-2", 1, "DataSync", "AWS", models.OsvSupported, models.ConfidenceHighLevel),
					rule("vm-1", 2, "BIG-IP", "F5", models.OsvBlocked, models.ConfidenceLowerLevel),
					resultWithStatus(models.NoMatchStatus, "vm-3", 3, notMatched("os_rhel", `OsName = "Other Linux"`)),
				})).To(Succeed())

				// Act
				matched, err := s.ApplianceResults().CountAppliances(ctx, sq.Eq{"r.result": models.MatchedStatus})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(matched).To(Equal(2))

				// Act
				single, err := s.ApplianceResults().CountAppliances(ctx, sq.Eq{"r.vm_id": "vm-3", "r.result": models.NoMatchStatus})

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(single).To(Equal(1))

				// Act
				page, err := s.ApplianceResults().ListAppliances(ctx, sq.Eq{"r.vm_id": "vm-1"},
					store.WithApplianceSort([]store.SortParam{{Field: "vmCount", Desc: true}}),
				)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(page).To(HaveLen(2))
				// Both appliances have one VM once the filter narrows the rows, so the
				// rule id decides the order.
				Expect(page[0].Name).To(Equal("DataSync"))
				Expect(page[0].VMCount).To(Equal(1))
				Expect(page[0].VMs).To(HaveLen(1))
				Expect(page[0].VMs[0].VMID).To(Equal("vm-1"))
				Expect(page[1].Name).To(Equal("BIG-IP"))
			})

			// Given a snapshot without rows
			It("should return nothing", func() {
				// Act
				appliances, err := s.ApplianceResults().ListAppliances(ctx, nil)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(appliances).To(BeEmpty())

				// Act
				total, err := s.ApplianceResults().CountAppliances(ctx, nil)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(total).To(Equal(0))
			})
		})
	})
})
