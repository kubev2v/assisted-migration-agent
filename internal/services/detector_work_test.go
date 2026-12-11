package services

import (
	"context"
	"database/sql"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
)

var _ = Describe("detector work builder", func() {
	var (
		ctx        context.Context
		tmpDir     string
		pool       *store.Pool
		mainDB     *store.Database
		mainSt     *store.Store
		collection *store.Database
		st         *store.Store
		factory    *detectorWorkFactory
		rule       models.Rule
	)

	BeforeEach(func() {
		ctx = context.Background()
		tmpDir = GinkgoT().TempDir()

		pool = store.NewPool(5 * time.Minute)
		DeferCleanup(pool.Close)

		var err error
		mainDB, err = pool.NewDatabase(store.MainDatabaseID, filepath.Join(tmpDir, "agent.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		pool.Add(mainDB)
		Expect(mainDB.Migrate(ctx, migrations.RunMain)).To(Succeed())

		mainSt, err = mainDB.Store()
		Expect(err).NotTo(HaveOccurred())

		collection, err = pool.NewDatabase("collection", filepath.Join(tmpDir, "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		Expect(collection.Migrate(ctx, func(mCtx context.Context, sqlDB *sql.DB) error {
			collSt, stErr := collection.Store()
			if stErr != nil {
				return stErr
			}
			if parserErr := duckdb_parser.New(collSt.Querier(), nil).Init(); parserErr != nil {
				return parserErr
			}
			return migrations.RunCollection(mCtx, sqlDB, "collection")
		})).To(Succeed())
		pool.Add(collection)

		st, err = collection.Store()
		Expect(err).NotTo(HaveOccurred())

		_, err = st.Querier().ExecContext(ctx, `
			INSERT INTO vinfo ("VM ID", "VM", "Powerstate", "Cluster", "Memory")
			VALUES ('vm-1', 'web-01', 'poweredOn', 'cluster-a', 4096)
		`)
		Expect(err).NotTo(HaveOccurred())

		rulesSrv, err := NewApplianceRulesService(mainSt)
		Expect(err).NotTo(HaveOccurred())

		rule, err = rulesSrv.Create(ctx, models.Rule{
			Name:       "rule",
			Vendor:     "Test",
			Category:   "Test",
			Active:     true,
			OsvVerdict: models.OsvUnknown,
			Confidence: models.ConfidenceHighLevel,
			MinMatches: 1,
			Conditions: []any{
				models.ConditionInput{Name: "annotation", Expression: `Name = "web-01"`},
			},
		})
		Expect(err).NotTo(HaveOccurred())

		factory = newDetectorWorkFactory(collection, mainDB)
	})

	It("returns one done unit for an empty queue", func() {
		// Given an empty detection queue
		// When the builder is asked for work
		// Then it returns one done unit and then stops

		// Arrange
		builder, err := factory.Build()
		Expect(err).NotTo(HaveOccurred())

		// Act
		unit, ok := builder.Next()

		// Assert
		Expect(ok).To(BeTrue())
		Expect(unit.Status().State).To(Equal(models.DetectorStateDone))

		_, err = unit.Work(ctx, models.DetectorResult{})
		Expect(err).NotTo(HaveOccurred())

		_, ok = builder.Next()
		Expect(ok).To(BeFalse())
	})

	It("detects a queued rule and consumes it", func() {
		// Given a collection with a queued rule
		// When the detector work unit runs
		// Then the rule is consumed and its results are persisted

		// Arrange
		Expect(st.ApplianceRulesDetect().Push(ctx, rule.ID)).To(Succeed())

		builder, err := factory.Build()
		Expect(err).NotTo(HaveOccurred())

		// Act
		unit, ok := builder.Next()
		Expect(ok).To(BeTrue())
		Expect(unit.Status().State).To(Equal(models.DetectorStateDetecting))

		_, err = unit.Work(ctx, models.DetectorResult{})

		// Assert
		Expect(err).NotTo(HaveOccurred())

		_, found, err := st.ApplianceRulesDetect().Pop(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeFalse())

		var count int
		Expect(st.Querier().QueryRowContext(ctx,
			"SELECT count(*) FROM appliance_rule_results WHERE rule_id = ?", rule.ID,
		).Scan(&count)).To(Succeed())
		Expect(count).To(Equal(1))
	})

	It("replaces the previous results of the rule", func() {
		// Given a rule with stored results
		// When the rule is detected again
		// Then its old results are replaced

		// Arrange
		Expect(st.ApplianceResults().InsertResults(ctx, []models.DetectionResult{
			{
				VirtualMachineID:   "vm-1",
				VirtualMachineName: "web-01",
				RuleID:             rule.ID,
				RuleName:           "old-name",
				RuleVendor:         "Old",
				RuleCategory:       "Old",
				RuleKind:           models.CustomRule,
				RuleMinMatches:     1,
				RuleOsvVerdict:     models.OsvUnknown,
				RuleConfidence:     models.ConfidenceHighLevel,
				Confidence:         models.NoConfidence,
				Status:             models.NoMatchStatus,
			},
		})).To(Succeed())

		Expect(st.ApplianceRulesDetect().Push(ctx, rule.ID)).To(Succeed())

		builder, err := factory.Build()
		Expect(err).NotTo(HaveOccurred())

		// Act
		unit, ok := builder.Next()
		Expect(ok).To(BeTrue())
		_, err = unit.Work(ctx, models.DetectorResult{})

		// Assert
		Expect(err).NotTo(HaveOccurred())

		var name string
		Expect(st.Querier().QueryRowContext(ctx,
			"SELECT rule_name FROM appliance_rule_results WHERE rule_id = ? LIMIT 1", rule.ID,
		).Scan(&name)).To(Succeed())
		Expect(name).To(Equal(rule.Name))
	})

	It("skips a rule that no longer exists", func() {
		// Given a queued rule that was deleted from the main database
		// When the detector work unit runs
		// Then it skips the rule without an error or results

		// Arrange
		Expect(st.ApplianceRulesDetect().Push(ctx, 9999)).To(Succeed())

		builder, err := factory.Build()
		Expect(err).NotTo(HaveOccurred())

		// Act
		unit, ok := builder.Next()
		Expect(ok).To(BeTrue())

		_, err = unit.Work(ctx, models.DetectorResult{})

		// Assert
		Expect(err).NotTo(HaveOccurred())

		var count int
		Expect(st.Querier().QueryRowContext(ctx,
			"SELECT count(*) FROM appliance_rule_results WHERE rule_id = ?", 9999,
		).Scan(&count)).To(Succeed())
		Expect(count).To(BeZero())
	})

	It("returns a nil finalize error", func() {
		// Given a detector builder
		// When finalize runs
		// Then it returns no error

		// Arrange
		builder, err := factory.Build()
		Expect(err).NotTo(HaveOccurred())

		// Act
		err = builder.Finalize(ctx, models.DetectorResult{})

		// Assert
		Expect(err).NotTo(HaveOccurred())
	})
})
