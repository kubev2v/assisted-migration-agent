package services_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"

	agentapp "github.com/kubev2v/assisted-migration-agent/agent/app"
	"github.com/kubev2v/assisted-migration-agent/internal/config"
	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	"github.com/kubev2v/assisted-migration-agent/pkg/crypto"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
	"github.com/kubev2v/assisted-migration-agent/pkg/work"
)

var _ = Describe("ServiceManager", func() {
	var (
		pool   *store.Pool
		cfg    *config.Configuration
		keyMgr *crypto.KeyManager
		tmpDir string
	)

	BeforeEach(func() {
		var err error
		tmpDir, err = os.MkdirTemp("", "manager-test-*")
		Expect(err).NotTo(HaveOccurred())

		pool = store.NewPool(5 * time.Minute)
		dbPath := filepath.Join(tmpDir, "agent.duckdb")
		mainDB, err := pool.NewDatabase(store.MainDatabaseID, dbPath, time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		Expect(mainDB.Migrate(context.Background(), func(ctx context.Context, db *sql.DB) error {
			return migrations.RunMain(ctx, db)
		})).To(Succeed())
		pool.Add(mainDB)

		keyMgr, err = crypto.NewKeyManager("")
		Expect(err).NotTo(HaveOccurred())

		cfg = config.NewConfigurationWithOptionsAndDefaults(
			config.WithAgent(config.Agent{
				ID:         uuid.New().String(),
				SourceID:   uuid.New().String(),
				Mode:       "disconnected",
				DataFolder: tmpDir,
			}),
		)
	})

	AfterEach(func() {
		if tmpDir != "" {
			_ = os.RemoveAll(tmpDir)
		}
	})

	Describe("NewServiceManager", func() {
		It("creates a service manager with a data folder and options", func() {
			mgr := services.NewServiceManager(cfg.Agent.DataFolder,
				services.WithPool(pool),
			)
			Expect(mgr).NotTo(BeNil())
		})
	})

	Describe("Agent service initialization", func() {
		It("fails when config is nil", func() {
			_, err := newAgentManager(nil, pool, keyMgr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Equal("config is required"))
		})

		It("fails when pool is nil", func() {
			_, err := newAgentManager(cfg, nil, keyMgr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Equal("pool is required"))
		})

		It("fails when key manager is nil", func() {
			_, err := newAgentManager(cfg, pool, nil)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Equal("key manager is required"))
		})
	})

	Describe("Stop", func() {
		It("does not panic on uninitialized manager", func() {
			mgr := services.NewServiceManager(tmpDir)
			Expect(func() { mgr.Stop(context.Background()) }).NotTo(Panic())
		})
	})

	Describe("GetCollectorStatus", func() {
		var (
			ctx context.Context
			mgr *services.ServiceManager
		)

		BeforeEach(func() {
			ctx = context.Background()
		})

		It("returns ready when no collector and no collection exists", func() {
			var err error
			mgr, err = newAgentManager(cfg, pool, keyMgr)
			Expect(err).NotTo(HaveOccurred())
			defer mgr.Stop(ctx)

			status := mgr.GetCollectorStatus()
			Expect(status.State).To(Equal(models.CollectorStateReady))
		})

		It("returns collected when no collector but persisted inventory exists", func() {
			collPath := filepath.Join(tmpDir, "collection_status.duckdb")
			collDB, err := pool.NewDatabase("coll-status", collPath, time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
			Expect(err).NotTo(HaveOccurred())
			Expect(collDB.Migrate(ctx, func(ctx context.Context, db *sql.DB) error {
				s, err := collDB.Store()
				if err != nil {
					return err
				}
				parser := duckdb_parser.New(s.Querier(), nil)
				if err := parser.Init(); err != nil {
					return err
				}
				return migrations.RunCollection(ctx, db, "collection_status")
			})).To(Succeed())
			pool.Add(collDB)

			st, err := collDB.Store()
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Inventory().Save(ctx, []byte(`{"vms":1}`))).To(Succeed())

			mgr, err = newAgentManager(cfg, pool, keyMgr)
			Expect(err).NotTo(HaveOccurred())
			defer mgr.Stop(ctx)

			status := mgr.GetCollectorStatus()
			Expect(status.State).To(Equal(models.CollectorStateCollected))
		})

		It("returns ready when collection exists but has no inventory", func() {
			collPath := filepath.Join(tmpDir, "collection_empty.duckdb")
			collDB, err := pool.NewDatabase("coll-empty", collPath, time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
			Expect(err).NotTo(HaveOccurred())
			Expect(collDB.Migrate(ctx, func(ctx context.Context, db *sql.DB) error {
				s, err := collDB.Store()
				if err != nil {
					return err
				}
				parser := duckdb_parser.New(s.Querier(), nil)
				if err := parser.Init(); err != nil {
					return err
				}
				return migrations.RunCollection(ctx, db, "collection_empty")
			})).To(Succeed())
			pool.Add(collDB)

			mgr, err = newAgentManager(cfg, pool, keyMgr)
			Expect(err).NotTo(HaveOccurred())
			defer mgr.Stop(ctx)

			status := mgr.GetCollectorStatus()
			Expect(status.State).To(Equal(models.CollectorStateReady))
		})
	})

	Describe("mutual exclusion", func() {
		var (
			ctx context.Context
			mgr *services.ServiceManager
			st  *store.Store
		)

		BeforeEach(func() {
			ctx = context.Background()

			// Create a collection DB so pool.Latest() works for InspectorService().
			collPath := filepath.Join(tmpDir, "collection.duckdb")
			collDB, err := pool.NewDatabase("collection", collPath, time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
			Expect(err).NotTo(HaveOccurred())
			Expect(collDB.Migrate(ctx, func(ctx context.Context, db *sql.DB) error {
				s, err := collDB.Store()
				if err != nil {
					return err
				}
				parser := duckdb_parser.New(s.Querier(), nil)
				if err := parser.Init(); err != nil {
					return err
				}
				return migrations.RunCollection(ctx, db, "collection")
			})).To(Succeed())
			pool.Add(collDB)

			st, err = collDB.Store()
			Expect(err).NotTo(HaveOccurred())

			// Insert VMs so the inspector has something to inspect.
			for _, vm := range []struct{ id, name string }{
				{"vm-1", "test-vm-1"},
				{"vm-2", "test-vm-2"},
			} {
				_, err := st.Querier().ExecContext(ctx, `
					INSERT INTO vinfo ("VM ID", "VM", "Powerstate", "Cluster", "Memory")
					VALUES (?, ?, 'poweredOn', 'cluster-a', 4096)
				`, vm.id, vm.name)
				Expect(err).NotTo(HaveOccurred())
			}

			// Save credentials pointing to vcsim.
			mainDB, err := pool.Get(store.MainDatabaseID)
			Expect(err).NotTo(HaveOccurred())
			mainSt, err := mainDB.Store()
			Expect(err).NotTo(HaveOccurred())

			credsSvc := services.NewCredentialsService(mainSt)
			credsSvc.WithKeyManager(keyMgr)
			Expect(credsSvc.Save(ctx, keyMgr.Key(), "credentials", models.Credentials{
				URL:      "https://localhost:8989/sdk",
				Username: "user",
				Password: "pass",
				SkipTLS:  true,
			})).To(Succeed())

			mgr, err = newAgentManager(cfg, pool, keyMgr)
			Expect(err).NotTo(HaveOccurred())
		})

		AfterEach(func() {
			mgr.Stop(ctx)
		})

		It("allows StartCollecting when no inspector is running", func() {
			completingMgr, err := newAgentManager(cfg, pool, keyMgr,
				services.WithCollectorWorkBuilder(completingCollectorBuilder()),
			)
			Expect(err).NotTo(HaveOccurred())
			defer completingMgr.Stop(ctx)

			_, err = completingMgr.StartCollecting(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("allows InspectorService when no collectors exist", func() {
			inspector, err := mgr.InspectorService()
			Expect(err).NotTo(HaveOccurred())
			Expect(inspector).NotTo(BeNil())
		})

		It("rejects InspectorService when a collector is running", func() {
			gate := make(chan struct{})
			defer close(gate)

			blockingMgr, err := newBlockingManager(cfg, pool, keyMgr, gate)
			Expect(err).NotTo(HaveOccurred())
			defer blockingMgr.Stop(ctx)

			_, err = blockingMgr.StartCollecting(ctx)
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() bool {
				return blockingMgr.GetCollectorStatus().State.IsRunning()
			}).Should(BeTrue())

			_, err = blockingMgr.InspectorService()
			Expect(err).To(HaveOccurred())
			Expect(srvErrors.IsOperationInProgressError(err)).To(BeTrue())
		})

		It("rejects StartCollecting when inspector is busy", func() {
			inspector, err := mgr.InspectorService()
			Expect(err).NotTo(HaveOccurred())

			builder := newMockInspectionBuilder().withStore(st).withWorkDelay(5 * time.Second)
			inspector.WithInspectionBuilder(builder.builder())
			Expect(inspector.Start(ctx, []string{"vm-1"})).To(Succeed())

			Eventually(func() bool { return inspector.IsBusy() }).Should(BeTrue())

			_, err = mgr.StartCollecting(ctx)
			Expect(err).To(HaveOccurred())
			Expect(srvErrors.IsOperationInProgressError(err)).To(BeTrue())
		})

		It("allows InspectorService after running collector is stopped", func() {
			gate := make(chan struct{})
			defer close(gate)

			blockingMgr, err := newBlockingManager(cfg, pool, keyMgr, gate)
			Expect(err).NotTo(HaveOccurred())
			defer blockingMgr.Stop(ctx)

			_, err = blockingMgr.StartCollecting(ctx)
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() bool {
				return blockingMgr.GetCollectorStatus().State.IsRunning()
			}).Should(BeTrue())

			Expect(blockingMgr.StopCollecting()).To(Succeed())

			inspector, err := blockingMgr.InspectorService()
			Expect(err).NotTo(HaveOccurred())
			Expect(inspector).NotTo(BeNil())
		})

		It("allows StartCollecting after inspector finishes", func() {
			completingMgr, err := newAgentManager(cfg, pool, keyMgr,
				services.WithCollectorWorkBuilder(completingCollectorBuilder()),
			)
			Expect(err).NotTo(HaveOccurred())
			defer completingMgr.Stop(ctx)

			inspector, err := completingMgr.InspectorService()
			Expect(err).NotTo(HaveOccurred())

			builder := newMockInspectionBuilder().withStore(st)
			inspector.WithInspectionBuilder(builder.builder())
			Expect(inspector.Start(ctx, []string{"vm-1"})).To(Succeed())

			Eventually(func() bool { return inspector.IsBusy() }, 10*time.Second).Should(BeFalse())

			_, err = completingMgr.StartCollecting(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("returns same inspector instance while busy", func() {
			inspector1, err := mgr.InspectorService()
			Expect(err).NotTo(HaveOccurred())

			builder := newMockInspectionBuilder().withStore(st).withWorkDelay(5 * time.Second)
			inspector1.WithInspectionBuilder(builder.builder())
			Expect(inspector1.Start(ctx, []string{"vm-1"})).To(Succeed())

			Eventually(func() bool { return inspector1.IsBusy() }).Should(BeTrue())

			inspector2, err := mgr.InspectorService()
			Expect(err).NotTo(HaveOccurred())
			Expect(inspector2).To(BeIdenticalTo(inspector1))
		})

		It("recreates inspector instance when idle", func() {
			inspector1, err := mgr.InspectorService()
			Expect(err).NotTo(HaveOccurred())

			inspector2, err := mgr.InspectorService()
			Expect(err).NotTo(HaveOccurred())
			Expect(inspector2).NotTo(BeIdenticalTo(inspector1))
		})

		It("succeeds when stopping with no collector", func() {
			Expect(mgr.StopCollecting()).To(Succeed())
		})

		It("allows InspectorService after Stop clears running collectors", func() {
			gate := make(chan struct{})
			defer close(gate)

			blockingMgr, err := newBlockingManager(cfg, pool, keyMgr, gate)
			Expect(err).NotTo(HaveOccurred())

			_, err = blockingMgr.StartCollecting(ctx)
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() bool {
				return blockingMgr.GetCollectorStatus().State.IsRunning()
			}).Should(BeTrue())

			blockingMgr.Stop(ctx)

			inspector, err := blockingMgr.InspectorService()
			Expect(err).NotTo(HaveOccurred())
			Expect(inspector).NotTo(BeNil())
		})
	})
})

func newAgentManager(cfg *config.Configuration, pool *store.Pool, keyMgr *crypto.KeyManager, opts ...services.ServiceManagerOption) (*services.ServiceManager, error) {
	return agentapp.NewAgentServiceManager(cfg, pool, nil, keyMgr, opts...)
}

func newBlockingManager(cfg *config.Configuration, pool *store.Pool, keyMgr *crypto.KeyManager, gate chan struct{}) (*services.ServiceManager, error) {
	return newAgentManager(cfg, pool, keyMgr, services.WithCollectorWorkBuilder(blockingCollectorBuilder(gate)))
}

func completingCollectorBuilder() services.CollectorWorkBuilder {
	return &testCollectorWorkBuilder{
		buildFn: func() work.WorkBuilder[models.CollectorStatus, models.CollectorResult] {
			return &mockCollectorWorkBuilder{
				units: []work.WorkUnit[models.CollectorStatus, models.CollectorResult]{
					{
						Status: func() models.CollectorStatus {
							return models.CollectorStatus{State: models.CollectorStateCollecting}
						},
						Work: func(_ context.Context, r models.CollectorResult) (models.CollectorResult, error) {
							return r, nil
						},
					},
				},
			}
		},
	}
}

var _ = Describe("ServiceManager detection", func() {
	var (
		ctx    context.Context
		pool   *store.Pool
		cfg    *config.Configuration
		keyMgr *crypto.KeyManager
		tmpDir string
	)

	BeforeEach(func() {
		ctx = context.Background()

		var err error
		tmpDir, err = os.MkdirTemp("", "manager-detection-test-*")
		Expect(err).NotTo(HaveOccurred())

		pool = store.NewPool(5 * time.Minute)
		mainDB, err := pool.NewDatabase(store.MainDatabaseID, filepath.Join(tmpDir, "agent.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		Expect(mainDB.Migrate(ctx, func(ctx context.Context, db *sql.DB) error {
			return migrations.RunMain(ctx, db)
		})).To(Succeed())
		pool.Add(mainDB)

		keyMgr, err = crypto.NewKeyManager("")
		Expect(err).NotTo(HaveOccurred())

		cfg = config.NewConfigurationWithOptionsAndDefaults(
			config.WithAgent(config.Agent{
				ID:         uuid.New().String(),
				SourceID:   uuid.New().String(),
				Mode:       "disconnected",
				DataFolder: tmpDir,
			}),
		)
	})

	AfterEach(func() {
		pool.Close()
		_ = os.RemoveAll(tmpDir)
	})

	It("returns ready when no detector was started", func() {
		// Given a manager with no detector
		// When the detector status is read
		// Then it is ready

		mgr, err := newAgentManager(cfg, pool, keyMgr)
		Expect(err).NotTo(HaveOccurred())
		defer mgr.Stop(ctx)

		Expect(mgr.GetDetectorStatus().State).To(Equal(models.DetectorStateReady))
	})

	It("fails when there is no latest collection", func() {
		// Given a manager with no collection database
		// When detection is started
		// Then it fails

		mgr, err := newAgentManager(cfg, pool, keyMgr)
		Expect(err).NotTo(HaveOccurred())
		defer mgr.Stop(ctx)

		_, err = mgr.StartDetection(ctx)
		Expect(err).To(HaveOccurred())
	})

	It("removes one appliance rule's saved results from the latest collection", func() {
		collectionIDs := []string{"first", "latest"}
		stores := make(map[string]*store.Store, len(collectionIDs))

		for index, id := range collectionIDs {
			dbPath := filepath.Join(tmpDir, id+".duckdb")
			db, err := pool.NewDatabase(id, dbPath, time.Now().Add(time.Duration(index)*time.Minute), store.EagerConnectionInitilization, store.ReadWriteDatabase)
			Expect(err).NotTo(HaveOccurred())
			pool.Add(db)

			st, err := db.Store()
			Expect(err).NotTo(HaveOccurred())
			Expect(duckdb_parser.New(st.Querier(), nil).Init()).To(Succeed())
			Expect(db.Migrate(ctx, func(mCtx context.Context, sqlDB *sql.DB) error {
				return migrations.RunCollection(mCtx, sqlDB, id)
			})).To(Succeed())

			results := []models.DetectionResult{
				{
					RuleID:           1,
					RuleName:         "removed",
					VirtualMachineID: "vm-1",
					Conditions:       []models.ConditionResult{{Name: "annotation", Status: models.MatchedStatus}},
				},
				{
					RuleID:           2,
					RuleName:         "retained",
					VirtualMachineID: "vm-1",
					Conditions:       []models.ConditionResult{{Name: "annotation", Status: models.MatchedStatus}},
				},
			}
			Expect(st.ApplianceResults().InsertResults(ctx, results)).To(Succeed())
			stores[id] = st
		}

		mgr := services.NewServiceManager(tmpDir, services.WithPool(pool))
		applianceSvc, err := mgr.LatestApplianceService()
		Expect(err).NotTo(HaveOccurred())

		Expect(applianceSvc.DeleteRuleResults(ctx, 1)).To(Succeed())
		Expect(applianceSvc.DeleteRuleResults(ctx, 1)).To(Succeed())

		latestResults, err := stores["latest"].ApplianceResults().ListResults(ctx, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(latestResults).To(HaveLen(1))
		Expect(latestResults[0].RuleID).To(Equal(int64(2)))
		Expect(latestResults[0].Conditions).To(HaveLen(1))

		var remainingConditions int
		err = stores["latest"].Querier().QueryRowContext(ctx, "SELECT count(*) FROM appliance_condition_results").Scan(&remainingConditions)
		Expect(err).NotTo(HaveOccurred())
		Expect(remainingConditions).To(Equal(1))

		olderResults, err := stores["first"].ApplianceResults().ListResults(ctx, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(olderResults).To(HaveLen(2))
	})

	It("starts detection against the latest collection", func() {
		// Given two collection databases
		// When detection is started
		// Then it uses the newest collection

		first, err := pool.NewDatabase("collection-first", filepath.Join(tmpDir, "collection-first.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		Expect(first.Migrate(ctx, func(mCtx context.Context, sqlDB *sql.DB) error {
			firstSt, stErr := first.Store()
			if stErr != nil {
				return stErr
			}
			if parserErr := duckdb_parser.New(firstSt.Querier(), nil).Init(); parserErr != nil {
				return parserErr
			}
			return migrations.RunCollection(mCtx, sqlDB, "collection-first")
		})).To(Succeed())
		pool.Add(first)

		latest, err := pool.NewDatabase("collection-latest", filepath.Join(tmpDir, "collection-latest.duckdb"), time.Now().Add(time.Second), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		Expect(latest.Migrate(ctx, func(mCtx context.Context, sqlDB *sql.DB) error {
			latestSt, stErr := latest.Store()
			if stErr != nil {
				return stErr
			}
			if parserErr := duckdb_parser.New(latestSt.Querier(), nil).Init(); parserErr != nil {
				return parserErr
			}
			return migrations.RunCollection(mCtx, sqlDB, "collection-latest")
		})).To(Succeed())
		pool.Add(latest)

		builder := &mockDetectorBuilder{
			buildFn: func() work.WorkBuilder[models.DetectorStatus, models.DetectorResult] {
				return &mockDetectorWorkBuilder{
					units: []work.WorkUnit[models.DetectorStatus, models.DetectorResult]{
						{
							Status: func() models.DetectorStatus {
								return models.DetectorStatus{State: models.DetectorStateDetecting}
							},
							Work: func(_ context.Context, result models.DetectorResult) (models.DetectorResult, error) {
								return result, nil
							},
						},
						{
							Status: func() models.DetectorStatus {
								return models.DetectorStatus{State: models.DetectorStateDone}
							},
							Work: func(_ context.Context, result models.DetectorResult) (models.DetectorResult, error) {
								return result, nil
							},
						},
					},
				}
			},
		}

		mgr, err := newAgentManager(cfg, pool, keyMgr, services.WithDetectorWorkBuilder(builder))
		Expect(err).NotTo(HaveOccurred())
		defer mgr.Stop(ctx)

		status, err := mgr.StartDetection(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.ID).To(Equal(latest.ID))
	})

	It("starts detection while the collector is running", func() {
		// Given a running collector
		// When detection is started
		// Then it starts, because detection is independent of collection

		collection, err := pool.NewDatabase("collection", filepath.Join(tmpDir, "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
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

		collectorGate := make(chan struct{})
		defer close(collectorGate)

		detectorGate := make(chan struct{})
		defer close(detectorGate)

		mgr, err := newAgentManager(cfg, pool, keyMgr,
			services.WithCollectorWorkBuilder(blockingCollectorBuilder(collectorGate)),
			services.WithDetectorWorkBuilder(blockingDetectorBuilder(detectorGate)),
		)
		Expect(err).NotTo(HaveOccurred())
		defer mgr.Stop(ctx)

		_, err = mgr.StartCollecting(ctx)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() bool {
			return mgr.GetCollectorStatus().State.IsRunning()
		}).Should(BeTrue())

		status, err := mgr.StartDetection(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.ID).To(Equal(collection.ID))
		Eventually(func() models.DetectorStateType {
			return mgr.GetDetectorStatus().State
		}).Should(Equal(models.DetectorStateDetecting))
	})

	It("is idempotent while another detection is running", func() {
		// Given a running detection
		// When detection is started again
		// Then the second call is a no-op on the same detector

		collection, err := pool.NewDatabase("collection", filepath.Join(tmpDir, "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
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

		gate := make(chan struct{})
		defer close(gate)

		mgr, err := newAgentManager(cfg, pool, keyMgr, services.WithDetectorWorkBuilder(blockingDetectorBuilder(gate)))
		Expect(err).NotTo(HaveOccurred())
		defer mgr.Stop(ctx)

		first, err := mgr.StartDetection(ctx)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() models.DetectorStateType {
			return mgr.GetDetectorStatus().State
		}).Should(Equal(models.DetectorStateDetecting))

		second, err := mgr.StartDetection(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(second.ID).To(Equal(first.ID))
		Expect(mgr.GetDetectorStatus().State).To(Equal(models.DetectorStateDetecting))
	})

	It("allows the collector to run while detection is running", func() {
		// Given a running detection
		// When the collector starts
		// Then it is allowed

		collection, err := pool.NewDatabase("collection", filepath.Join(tmpDir, "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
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

		detectorGate := make(chan struct{})
		defer close(detectorGate)

		detectorBuilder := &mockDetectorBuilder{
			buildFn: func() work.WorkBuilder[models.DetectorStatus, models.DetectorResult] {
				return &mockDetectorWorkBuilder{
					units: []work.WorkUnit[models.DetectorStatus, models.DetectorResult]{
						{
							Status: func() models.DetectorStatus {
								return models.DetectorStatus{State: models.DetectorStateDetecting}
							},
							Work: func(ctx context.Context, result models.DetectorResult) (models.DetectorResult, error) {
								select {
								case <-detectorGate:
									return result, nil
								case <-ctx.Done():
									result.Err = ctx.Err()
									return result, nil
								}
							},
						},
					},
				}
			},
		}

		mgr, err := newAgentManager(cfg, pool, keyMgr,
			services.WithDetectorWorkBuilder(detectorBuilder),
			services.WithCollectorWorkBuilder(completingCollectorBuilder()),
		)
		Expect(err).NotTo(HaveOccurred())
		defer mgr.Stop(ctx)

		_, err = mgr.StartDetection(ctx)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() models.DetectorStateType {
			return mgr.GetDetectorStatus().State
		}).Should(Equal(models.DetectorStateDetecting))

		_, err = mgr.StartCollecting(ctx)
		Expect(err).NotTo(HaveOccurred())
	})

	It("stops detection", func() {
		// Given a running detection
		// When detection is stopped
		// Then it returns to ready

		collection, err := pool.NewDatabase("collection", filepath.Join(tmpDir, "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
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

		gate := make(chan struct{})
		defer close(gate)

		builder := &mockDetectorBuilder{
			buildFn: func() work.WorkBuilder[models.DetectorStatus, models.DetectorResult] {
				return &mockDetectorWorkBuilder{
					units: []work.WorkUnit[models.DetectorStatus, models.DetectorResult]{
						{
							Status: func() models.DetectorStatus {
								return models.DetectorStatus{State: models.DetectorStateDetecting}
							},
							Work: func(ctx context.Context, result models.DetectorResult) (models.DetectorResult, error) {
								select {
								case <-gate:
									return result, nil
								case <-ctx.Done():
									result.Err = ctx.Err()
									return result, nil
								}
							},
						},
					},
				}
			},
		}

		mgr, err := newAgentManager(cfg, pool, keyMgr, services.WithDetectorWorkBuilder(builder))
		Expect(err).NotTo(HaveOccurred())
		defer mgr.Stop(ctx)

		_, err = mgr.StartDetection(ctx)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() models.DetectorStateType {
			return mgr.GetDetectorStatus().State
		}).Should(Equal(models.DetectorStateDetecting))

		Expect(mgr.StopDetection()).To(Succeed())
		Expect(mgr.GetDetectorStatus().State).To(Equal(models.DetectorStateReady))
	})

	It("stops detection when the manager stops", func() {
		// Given a running detection
		// When the manager stops
		// Then detection is stopped too

		collection, err := pool.NewDatabase("collection", filepath.Join(tmpDir, "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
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

		gate := make(chan struct{})
		defer close(gate)

		builder := &mockDetectorBuilder{
			buildFn: func() work.WorkBuilder[models.DetectorStatus, models.DetectorResult] {
				return &mockDetectorWorkBuilder{
					units: []work.WorkUnit[models.DetectorStatus, models.DetectorResult]{
						{
							Status: func() models.DetectorStatus {
								return models.DetectorStatus{State: models.DetectorStateDetecting}
							},
							Work: func(ctx context.Context, result models.DetectorResult) (models.DetectorResult, error) {
								select {
								case <-gate:
									return result, nil
								case <-ctx.Done():
									result.Err = ctx.Err()
									return result, nil
								}
							},
						},
					},
				}
			},
		}

		mgr, err := newAgentManager(cfg, pool, keyMgr, services.WithDetectorWorkBuilder(builder))
		Expect(err).NotTo(HaveOccurred())

		_, err = mgr.StartDetection(ctx)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() models.DetectorStateType {
			return mgr.GetDetectorStatus().State
		}).Should(Equal(models.DetectorStateDetecting))

		mgr.Stop(ctx)

		Expect(mgr.GetDetectorStatus().State).To(Equal(models.DetectorStateReady))
	})

	It("starts a new detector after the previous one completed", func() {
		// Given a completed detection
		// When detection starts again
		// Then a new detector runs

		collection, err := pool.NewDatabase("collection", filepath.Join(tmpDir, "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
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

		builder := &mockDetectorBuilder{
			buildFn: func() work.WorkBuilder[models.DetectorStatus, models.DetectorResult] {
				return &mockDetectorWorkBuilder{
					units: []work.WorkUnit[models.DetectorStatus, models.DetectorResult]{
						{
							Status: func() models.DetectorStatus {
								return models.DetectorStatus{State: models.DetectorStateDetecting}
							},
							Work: func(_ context.Context, result models.DetectorResult) (models.DetectorResult, error) {
								return result, nil
							},
						},
						{
							Status: func() models.DetectorStatus {
								return models.DetectorStatus{State: models.DetectorStateDone}
							},
							Work: func(_ context.Context, result models.DetectorResult) (models.DetectorResult, error) {
								return result, nil
							},
						},
					},
				}
			},
		}

		mgr, err := newAgentManager(cfg, pool, keyMgr, services.WithDetectorWorkBuilder(builder))
		Expect(err).NotTo(HaveOccurred())
		defer mgr.Stop(ctx)

		_, err = mgr.StartDetection(ctx)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() models.DetectorStateType {
			return mgr.GetDetectorStatus().State
		}).Should(Equal(models.DetectorStateDone))

		_, err = mgr.StartDetection(ctx)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() models.DetectorStateType {
			return mgr.GetDetectorStatus().State
		}).Should(Equal(models.DetectorStateDone))
	})

	Context("ScheduleRulesDetection", func() {
		addCollection := func(id string) *store.Database {
			coll, err := pool.NewDatabase(id, filepath.Join(tmpDir, id+".duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
			Expect(err).NotTo(HaveOccurred())
			Expect(coll.Migrate(ctx, func(mCtx context.Context, sqlDB *sql.DB) error {
				collSt, stErr := coll.Store()
				if stErr != nil {
					return stErr
				}
				if parserErr := duckdb_parser.New(collSt.Querier(), nil).Init(); parserErr != nil {
					return parserErr
				}
				return migrations.RunCollection(mCtx, sqlDB, id)
			})).To(Succeed())
			pool.Add(coll)

			return coll
		}

		It("does nothing without a latest collection", func() {
			// Given a manager with no collection database
			// When a rule is scheduled for detection
			// Then the request succeeds and no detector starts

			mgr, err := newAgentManager(cfg, pool, keyMgr)
			Expect(err).NotTo(HaveOccurred())
			defer mgr.Stop(ctx)

			Expect(mgr.ScheduleRulesDetection(ctx, 1)).To(Succeed())
			Expect(mgr.GetDetectorStatus().State).To(Equal(models.DetectorStateReady))
		})

		It("queues every rule in order and starts detection", func() {
			// Given the latest collection
			// When two rules are scheduled for detection
			// Then both are queued in order and a detector runs

			coll := addCollection("collection")

			builder := &mockDetectorBuilder{
				buildFn: func() work.WorkBuilder[models.DetectorStatus, models.DetectorResult] {
					return &mockDetectorWorkBuilder{
						units: []work.WorkUnit[models.DetectorStatus, models.DetectorResult]{
							{
								Status: func() models.DetectorStatus {
									return models.DetectorStatus{State: models.DetectorStateDetecting}
								},
								Work: func(_ context.Context, result models.DetectorResult) (models.DetectorResult, error) {
									return result, nil
								},
							},
							{
								Status: func() models.DetectorStatus {
									return models.DetectorStatus{State: models.DetectorStateDone}
								},
								Work: func(_ context.Context, result models.DetectorResult) (models.DetectorResult, error) {
									return result, nil
								},
							},
						},
					}
				},
			}

			mgr, err := newAgentManager(cfg, pool, keyMgr, services.WithDetectorWorkBuilder(builder))
			Expect(err).NotTo(HaveOccurred())
			defer mgr.Stop(ctx)

			Expect(mgr.ScheduleRulesDetection(ctx, 9, 3)).To(Succeed())
			Eventually(func() models.DetectorStateType {
				return mgr.GetDetectorStatus().State
			}).Should(Equal(models.DetectorStateDone))

			st, err := coll.Store()
			Expect(err).NotTo(HaveOccurred())

			ruleID, found, err := st.ApplianceRulesDetect().Pop(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(ruleID).To(Equal(int64(9)))

			ruleID, found, err = st.ApplianceRulesDetect().Pop(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(ruleID).To(Equal(int64(3)))

			_, found, err = st.ApplianceRulesDetect().Pop(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeFalse())
		})

		It("keeps the queued rule when detection cannot start", func() {
			// Given the latest collection and a detector that cannot start
			// When a rule is scheduled for detection
			// Then the error is reported but the rule stays queued for a later run

			coll := addCollection("collection")
			expected := errors.New("build failed")

			mgr, err := newAgentManager(cfg, pool, keyMgr, services.WithDetectorWorkBuilder(&mockDetectorBuilder{buildErr: expected}))
			Expect(err).NotTo(HaveOccurred())
			defer mgr.Stop(ctx)

			err = mgr.ScheduleRulesDetection(ctx, 7)
			Expect(err).To(MatchError(expected))
			Expect(mgr.GetDetectorStatus().State).To(Equal(models.DetectorStateReady))

			st, err := coll.Store()
			Expect(err).NotTo(HaveOccurred())

			ruleID, found, err := st.ApplianceRulesDetect().Pop(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(ruleID).To(Equal(int64(7)))
		})
	})
})

func blockingDetectorBuilder(gate chan struct{}) services.DetectorWorkBuilder {
	return &mockDetectorBuilder{
		buildFn: func() work.WorkBuilder[models.DetectorStatus, models.DetectorResult] {
			return &mockDetectorWorkBuilder{
				units: []work.WorkUnit[models.DetectorStatus, models.DetectorResult]{
					{
						Status: func() models.DetectorStatus {
							return models.DetectorStatus{State: models.DetectorStateDetecting}
						},
						Work: func(ctx context.Context, result models.DetectorResult) (models.DetectorResult, error) {
							select {
							case <-gate:
								return result, nil
							case <-ctx.Done():
								result.Err = ctx.Err()
								return result, nil
							}
						},
					},
				},
			}
		},
	}
}
