package store_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"

	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	"github.com/kubev2v/assisted-migration-agent/test"
)

var _ = Describe("ApplianceRulesDetectStore", func() {
	var (
		ctx    context.Context
		s      *store.Store
		pool   *store.Pool
		tmpDir string
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		tmpDir, err = os.MkdirTemp("", "appliance-rules-detect-store-test-*")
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

	Describe("Push", func() {
		It("should add a rule to the queue", func() {
			Expect(s.ApplianceRulesDetect().Push(ctx, 7)).To(Succeed())

			ruleID, found, err := s.ApplianceRulesDetect().Pop(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(ruleID).To(Equal(int64(7)))
		})

		It("should queue every push as its own request", func() {
			Expect(s.ApplianceRulesDetect().Push(ctx, 7)).To(Succeed())
			Expect(s.ApplianceRulesDetect().Push(ctx, 7)).To(Succeed())

			_, found, err := s.ApplianceRulesDetect().Pop(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())

			_, found, err = s.ApplianceRulesDetect().Pop(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())

			_, found, err = s.ApplianceRulesDetect().Pop(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeFalse())
		})

		It("should participate in transactions", func() {
			Expect(s.WithTx(ctx, func(txCtx context.Context) error {
				return s.ApplianceRulesDetect().Push(txCtx, 7)
			})).To(Succeed())

			_, found, err := s.ApplianceRulesDetect().Pop(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
		})
	})

	Describe("Pop", func() {
		It("should report an empty queue", func() {
			ruleID, found, err := s.ApplianceRulesDetect().Pop(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeFalse())
			Expect(ruleID).To(BeZero())
		})

		It("should pop rules in push order", func() {
			Expect(s.ApplianceRulesDetect().Push(ctx, 9)).To(Succeed())
			Expect(s.ApplianceRulesDetect().Push(ctx, 3)).To(Succeed())
			Expect(s.ApplianceRulesDetect().Push(ctx, 5)).To(Succeed())

			var popped []int64
			for {
				ruleID, found, err := s.ApplianceRulesDetect().Pop(ctx)
				Expect(err).NotTo(HaveOccurred())
				if !found {
					break
				}
				popped = append(popped, ruleID)
			}

			Expect(popped).To(Equal([]int64{9, 3, 5}))
		})

		It("should remove the popped rule from the queue", func() {
			Expect(s.ApplianceRulesDetect().Push(ctx, 7)).To(Succeed())

			_, found, err := s.ApplianceRulesDetect().Pop(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())

			var count int
			Expect(s.Querier().QueryRowContext(ctx, "SELECT count(*) FROM appliance_rules_detect").Scan(&count)).To(Succeed())
			Expect(count).To(BeZero())
		})

		It("should participate in transactions", func() {
			Expect(s.ApplianceRulesDetect().Push(ctx, 7)).To(Succeed())

			errRollback := errors.New("rollback")
			err := s.WithTx(ctx, func(txCtx context.Context) error {
				_, found, popErr := s.ApplianceRulesDetect().Pop(txCtx)
				Expect(popErr).NotTo(HaveOccurred())
				Expect(found).To(BeTrue())

				return errRollback
			})
			Expect(err).To(MatchError(errRollback))

			_, found, err := s.ApplianceRulesDetect().Pop(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
		})
	})
})
