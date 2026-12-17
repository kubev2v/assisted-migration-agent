package services

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/vmware/govmomi/vapi/rest"
	"github.com/vmware/govmomi/vapi/tags"
	"go.uber.org/zap"

	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"
	"github.com/kubev2v/migration-planner/pkg/inventory"
	"github.com/kubev2v/migration-planner/pkg/opa"

	"github.com/kubev2v/assisted-migration-agent/pkg/converters"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	collector "github.com/kubev2v/assisted-migration-agent/pkg/collector"
	"github.com/kubev2v/assisted-migration-agent/pkg/errors"
	"github.com/kubev2v/assisted-migration-agent/pkg/vmware"
	"github.com/kubev2v/assisted-migration-agent/pkg/work"
)

type vCenterCollectorWorkFactory struct {
	pool           *store.Pool
	dataDir        string
	validator      *opa.Validator
	credentialsSrv *CredentialsService
}

func newVCenterCollectorWorkFactory(credSrv *CredentialsService, pool *store.Pool, dataDir string, validator *opa.Validator) (*vCenterCollectorWorkFactory, error) {
	return &vCenterCollectorWorkFactory{
		pool:           pool,
		dataDir:        dataDir,
		credentialsSrv: credSrv,
		validator:      validator,
	}, nil
}

// Build creates the collector work pipeline for a single collection run.
//
// The pipeline executes sequential work units against a dedicated collection
// DuckDB database (one per run). On completion, Finalize either promotes the
// collection DB into the pool (success), marks it failed (error), or cleans it
// up (cancelled).
//
// Pipeline stages:
//  1. Provision — record a collection marker, create and migrate the collection DB.
//  2. Verify — validate vCenter credentials and open a govmomi client for rightsizing.
//  3. Collect — run the vSphere collector, producing a SQLite database of raw inventory.
//     3b. Tag categories — resolve and save category names before ingestion.
//  4. Ingest — import the SQLite output into the collection DuckDB, validate schema.
//  5. Applications — match guest processes against known application definitions.
//  6. Appliances - detect appliances based on the stored rules.
//  7. Rightsizing:
//     7a. Rightsizing: create report — read VMs from inventory, create the report shell.
//     7b. Rightsizing: query + persist — query vCenter metrics, persist batches in a loop.
//     7c. Rightsizing: warnings — persist VMs that returned no metrics data.
//     7d. Rightsizing: utilization — compute per-VM utilization percentages.
//  8. Sync with the previous collection — copy groups, labels and exclusions from the previous collection.
//  9. Inventory — build the inventory JSON with embedded cluster utilization and persist.
//  10. Publish — write an inventory-update event to the outbox.
//
// 11. Add to pool — add the collection DB to the pool and mark as completed. DB is now available for queries.
// 12. Mark collected — transition status to "collected" only after the DB is in the pool.
func (f *vCenterCollectorWorkFactory) Build() work.WorkBuilder[models.CollectorStatus, models.CollectorResult] {
	log := zap.S().Named("collector_service")

	var collectionDb *store.Database
	var parser *duckdb_parser.Parser
	database := fmt.Sprintf("collection_%d", time.Now().Unix())
	var credentials models.Credentials

	var rsReportID string
	var rsVMs []VMInfo
	var rsVMResults map[string]VMReport
	var rsSvc *RightsizingService
	var rsWindowStart, rsWindowEnd time.Time

	units := []work.WorkUnit[models.CollectorStatus, models.CollectorResult]{
		// 1. Provision: record collection marker, create and migrate the collection DB.
		{
			Status: func() models.CollectorStatus {
				return models.CollectorStatus{State: models.CollectorStateConnecting}
			},
			Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
				creds, err := f.credentialsSrv.Resolve(ctx)
				if err != nil {
					r.Err = err
					return r, err
				}

				url, err := vmware.NormalizeAndValidateURL(creds.URL)
				if err != nil {
					r.Err = err
					return r, err
				}
				creds.URL = url
				credentials = creds

				mainDB, err := f.pool.Get(store.MainDatabaseID)
				if err != nil {
					r.Err = fmt.Errorf("getting main database: %w", err)
					return r, r.Err
				}
				mainStore, err := mainDB.Store()
				if err != nil {
					r.Err = fmt.Errorf("getting main store: %w", err)
					return r, r.Err
				}

				if _, err := mainStore.Collection().Create(ctx, database); err != nil {
					r.Err = fmt.Errorf("creating collection marker for %s: %w", database, err)
					return r, r.Err
				}

				log.Infow("creating collection database", "name", database)
				dbPath := filepath.Join(f.dataDir, database+".duckdb")

				hash := sha256.Sum256([]byte(dbPath))
				id := hex.EncodeToString(hash[:])[:6]

				var dbError error
				collectionDb, dbError = f.pool.NewDatabase(id, dbPath, time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
				if dbError != nil {
					r.Err = fmt.Errorf("opening collection database %s: %w", database, dbError)
					return r, r.Err
				}

				if err := collectionDb.Migrate(ctx, func(ctx context.Context, sqlDb *sql.DB) error {
					st, err := collectionDb.Store()
					if err != nil {
						return err
					}

					parser = duckdb_parser.New(st.Querier(), f.validator)
					if err := parser.Init(); err != nil {
						return err
					}

					return migrations.RunCollection(ctx, sqlDb, database)
				}); err != nil {
					_ = collectionDb.Close()
					r.Err = fmt.Errorf("migrating collection database %s: %w", database, err)
					return r, r.Err
				}

				log.Infow("collection database ready", "name", database)
				return r, nil
			},
		},
		// 2. Verify: validate vCenter credentials before committing to a full collection.
		{
			Status: func() models.CollectorStatus {
				return models.CollectorStatus{State: models.CollectorStateConnecting}
			},
			Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
				dbPath := filepath.Join(f.dataDir, fmt.Sprintf("%s.db", uuid.New()))
				vc := collector.NewVSphereCollector(dbPath)
				defer vc.Close()

				log.Info("verifying vCenter credentials")
				if err := vc.VerifyCredentials(ctx, &credentials); err != nil {
					log.Errorw("credential verification failed", "error", err)
					r.Err = err
					return r, err
				}
				log.Info("vCenter credentials verified")

				// Forklift does not expose its client; reuse this one for metadata and rightsizing.
				client, err := vmware.Connect(ctx, &credentials)
				if err != nil {
					r.Err = err
					return r, err
				}

				r.Client = client
				return r, nil
			},
		},
		// 3. Collect: run the vSphere collector, producing a SQLite database of raw inventory.
		{
			Status: func() models.CollectorStatus {
				return models.CollectorStatus{State: models.CollectorStateCollecting}
			},
			Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
				if r.Err != nil {
					return r, nil
				}

				dbPath := path.Join(f.dataDir, fmt.Sprintf("%s.db", uuid.New()))
				vc := collector.NewVSphereCollector(dbPath)
				defer vc.Close()

				log.Info("starting vSphere inventory collection")
				if err := vc.Collect(ctx, &credentials); err != nil {
					log.Errorw("vSphere collection failed", "error", err)
					r.Err = err
					return r, err
				}
				log.Info("vSphere inventory collection completed")

				r.SQLitePath = dbPath
				return r, nil
			},
		},
		// 3b. Tag categories: resolve categories used by collected VM tags before ingestion, which requires category names.
		{
			Status: func() models.CollectorStatus {
				return models.CollectorStatus{State: models.CollectorStateCollecting}
			},
			Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
				st, err := collectionDb.Store()
				if err != nil {
					r.Err = fmt.Errorf("getting collection store: %w", err)
					return r, r.Err
				}

				ids, err := st.Metadata().ListUsedTagCategoryIDs(ctx, r.SQLitePath)
				if err != nil {
					r.Err = err
					return r, r.Err
				}
				if len(ids) == 0 {
					return r, nil
				}

				rc := rest.NewClient(r.Client.Client)
				if err := rc.Login(ctx, url.UserPassword(credentials.Username, credentials.Password)); err != nil {
					log.Warnw("tag category login failed; tags without category names will be skipped", "error", err)
					return r, nil
				}
				defer func() {
					logoutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					defer cancel()
					if err := rc.Logout(logoutCtx); err != nil {
						log.Warnw("tag category logout failed", "error", err)
					}
				}()

				manager := tags.NewManager(rc)
				names := make(map[string]string, len(ids))
				for _, id := range ids {
					if ctx.Err() != nil {
						break
					}

					category, err := manager.GetCategory(ctx, id)
					if err != nil || strings.TrimSpace(category.Name) == "" {
						log.Warnw("tag category lookup failed or returned an empty name; tags in this category will be skipped", "category_id", id, "error", err)
						continue
					}
					names[id] = category.Name
				}

				if err := st.Metadata().SaveTagCategories(ctx, names); err != nil {
					r.Err = err
					return r, err
				}
				return r, nil
			},
		},
		// 4. Ingest: import the SQLite output into the collection DuckDB and validate schema.
		{
			Status: func() models.CollectorStatus {
				return models.CollectorStatus{State: models.CollectorStateCollecting}
			},
			Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
				st, err := collectionDb.Store()
				if err != nil {
					r.Err = fmt.Errorf("getting collection store: %w", err)
					return r, r.Err
				}

				log.Info("ingesting sqlite data into duckdb")

				if _, err := os.Stat(r.SQLitePath); err != nil {
					log.Errorw("sqlite file not accessible", "path", r.SQLitePath, "error", err)
					r.Err = err
					return r, err
				}

				result, err := parser.IngestSqlite(ctx, r.SQLitePath)
				if err != nil {
					log.Errorw("failed to ingest sqlite data", "error", err)
					r.Err = err
					return r, err
				}

				if err := st.Inventory().SetCollectionTime(ctx, collectionDb.CreatedAt); err != nil {
					r.Err = fmt.Errorf("recording collection time: %w", err)
					return r, r.Err
				}

				if err := st.Checkpoint(ctx); err != nil {
					log.Warnw("checkpoint after ingest failed", "error", err)
					r.Err = fmt.Errorf("checkpoint failed: %w", err)
					return r, err
				}

				if result.HasErrors() {
					log.Errorw("schema validation errors", "errors", result.Errors)
					r.Err = result.Error()
					for _, e := range result.Errors {
						if e.Code == duckdb_parser.CodeMissingCluster || e.Code == duckdb_parser.CodeNoVMs {
							r.Err = fmt.Errorf("%w — this may indicate insufficient vCenter permissions; VMware can return incomplete inventory without an explicit permission error; verify your vCenter user has read-only access to all clusters and hosts", r.Err)
							break
						}
					}
					return r, r.Err
				}

				if len(result.Warnings) > 0 {
					for _, w := range result.Warnings {
						if w.Code == "EMPTY_NETWORKS" || w.Code == "EMPTY_HOSTS" || w.Code == "EMPTY_DATASTORES" {
							log.Warnw("schema validation warning (may indicate insufficient permissions)", "code", w.Code, "message", w.Message)
						} else {
							log.Warnw("schema validation warning", "code", w.Code, "message", w.Message)
						}
					}
				}

				appSrv, err := NewApplicationService(st)
				if err != nil {
					r.Err = fmt.Errorf("failed to ingest vm products: %w", err)
					return r, err
				}

				if err := appSrv.InsertProducts(ctx, r.SQLitePath); err != nil {
					r.Err = err
					return r, err
				}

				if err := st.Checkpoint(ctx); err != nil {
					log.Warnw("checkpoint after ingest failed", "error", err)
					r.Err = fmt.Errorf("checkpoint failed: %w", err)
					return r, err
				}

				log.Info("sqlite data successfully ingested into duckdb")

				if err := os.Remove(r.SQLitePath); err != nil {
					log.Warnw("failed to remove sqlite file", "path", r.SQLitePath, "error", err)
				}

				return r, nil
			},
		},
		// 5. Applications: match guest processes against known application definitions.
		{
			Status: func() models.CollectorStatus {
				return models.CollectorStatus{State: models.CollectorStateCollecting}
			},
			Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
				st, err := collectionDb.Store()
				if err != nil {
					r.Err = fmt.Errorf("getting collection store: %w", err)
					return r, r.Err
				}
				appSrv, err := NewApplicationService(st)
				if err != nil {
					log.Warnw("skipping application detection", "error", err)
					r.Err = fmt.Errorf("failed to initiate application service: %w", err)
					return r, err
				}
				if err := appSrv.MatchApplications(ctx); err != nil {
					r.Err = err
					return r, err
				}
				return r, nil
			},
		},
		// 6. Appliance detection
		{
			Status: func() models.CollectorStatus {
				return models.CollectorStatus{State: models.CollectorStateApplianceDetection}
			},
			Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
				st, err := collectionDb.Store()
				if err != nil {
					r.Err = fmt.Errorf("failed to get collection store for appliance detection: %w", err)
					return r, r.Err
				}

				mainDB, err := f.pool.Get(store.MainDatabaseID)
				if err != nil {
					r.Err = fmt.Errorf("failed to get main database for appliance detection: %w", err)
					return r, r.Err
				}

				mainStore, err := mainDB.Store()
				if err != nil {
					r.Err = fmt.Errorf("failed to get main store for appliance detection: %w", err)
					return r, r.Err
				}

				rulesSrv, err := NewApplianceRulesService(mainStore)
				if err != nil {
					r.Err = fmt.Errorf("failed to create appliance rules service: %w", err)
					return r, r.Err
				}

				applianceSrv, err := NewApplianceService(st, rulesSrv)
				if err != nil {
					r.Err = fmt.Errorf("failed to create appliance service: %w", err)
					return r, r.Err
				}

				results, err := applianceSrv.Detect(ctx, "", "")
				if errors.IsNoRulesError(err) {
					log.Info("skipping appliance detection; no appliance rules configured")
					return r, nil
				}
				if err != nil {
					log.Warnw("appliance detection failed", "error", err)
					return r, nil
				}

				if len(results) == 0 {
					log.Info("appliance detection returned no results")
					return r, nil
				}

				err = applianceSrv.SaveDetectionResults(ctx, collectionDb, results)
				if err != nil {
					r.Err = fmt.Errorf("failed to persist appliance detection results: %w", err)
					return r, r.Err
				}

				log.Infow("appliance detection completed", "results", len(results))
				return r, nil
			},
		},
		// 7a. Rightsizing — create report shell.
		{
			Status: func() models.CollectorStatus {
				return models.CollectorStatus{State: models.CollectorStateMetricsCollecting}
			},
			Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
				st, err := collectionDb.Store()
				if err != nil {
					return r, fmt.Errorf("getting collection store: %w", err)
				}
				rsSvc = NewRightsizingService(st)

				id, vms, start, end, err := rsSvc.CreateReportFromInventory(ctx)
				if err != nil {
					return r, err
				}
				rsReportID = id
				rsVMs = vms
				rsWindowStart = start
				rsWindowEnd = end
				return r, nil
			},
		},
		// 7b. Rightsizing — query metrics, persist batches.
		{
			Status: func() models.CollectorStatus {
				return models.CollectorStatus{State: models.CollectorStateMetricsCollecting}
			},
			Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
				results, err := rsSvc.QueryMetrics(ctx, r.Client, rsVMs, rsWindowStart, rsWindowEnd)
				if err != nil {
					return r, err
				}
				rsVMResults = results

				if err := rsSvc.PersistMetrics(ctx, rsVMs, rsVMResults, rsReportID); err != nil {
					return r, err
				}
				return r, nil
			},
		},
		// 7c. Rightsizing — persist VM warnings.
		{
			Status: func() models.CollectorStatus {
				return models.CollectorStatus{State: models.CollectorStateMetricsCollecting}
			},
			Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
				if err := rsSvc.PersistVMWarnings(ctx, rsVMs, rsVMResults, rsReportID); err != nil {
					return r, err
				}
				return r, nil
			},
		},
		// 7d. Rightsizing — compute per-VM utilization.
		{
			Status: func() models.CollectorStatus {
				return models.CollectorStatus{State: models.CollectorStateMetricsCollecting}
			},
			Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
				if err := rsSvc.ComputeUtilization(ctx, rsReportID); err != nil {
					return r, err
				}
				return r, nil
			},
		},
		// 8. Sync user data from the previous collection into the new one.
		// Clone the previous collection to a temp DB, close the new collection DB,
		// attach it onto the clone, run cross-DB SQL to copy groups, labels, and
		// exclusion flags, then detach, discard the clone, and reopen the new DB.
		// If no previous collection exists, this stage is a no-op.
		// Any failure here fails the collection — a collection without user data
		// (groups, labels, exclusion flags) is considered invalid and should not
		// be published.
		//
		// This runs before the Inventory stage so that the persisted/published
		// inventory (which embeds per-VM MigrationExcluded and Labels) reflects
		// the synced data instead of the new collection's pre-sync defaults.
		{
			Status: func() models.CollectorStatus {
				return models.CollectorStatus{State: models.CollectorStateCollecting}
			},
			Work: func(ctx context.Context, result models.CollectorResult) (models.CollectorResult, error) {
				prevDB, err := f.pool.Latest()
				if err != nil {
					if errors.IsResourceNotFoundError(err) {
						log.Info("no previous collection found, skipping sync")
						return result, nil
					}
					result.Err = err
					return result, err
				}

				log.Infow("syncing user data from previous collection", "previous_id", prevDB.ID)
				now := time.Now()

				cloneDB, err := prevDB.Clone(ctx)
				if err != nil {
					result.Err = fmt.Errorf("sync: failed to clone previous collection: %w", err)
					return result, result.Err
				}
				defer func() {
					if err := cloneDB.Close(); err != nil {
						zap.S().Errorw("failed to close clone db", "id", cloneDB.ID, "error", err)
						return
					}
					if err := os.Remove(cloneDB.Path); err != nil {
						zap.S().Errorw("failed to remove clone from disk", "id", cloneDB.ID, "error", err)
						return
					}
					zap.S().Infow("clone closed and removed", "id", cloneDB.ID)
				}()

				cloneSt, err := cloneDB.Store()
				if err != nil {
					result.Err = fmt.Errorf("sync: failed to get clone store: %w", err)
					return result, result.Err
				}

				const attachedSchema = "new_col"

				if err := collectionDb.Close(); err != nil {
					result.Err = fmt.Errorf("sync: failed to close collection database before attach: %w", err)
					return result, result.Err
				}

				if err := cloneSt.AttachDatabase(ctx, collectionDb, attachedSchema, store.ReadWriteDatabase); err != nil {
					result.Err = fmt.Errorf("sync: failed to attach collection database: %w", err)
					return result, result.Err
				}

				syncErr := SyncAttached(ctx, cloneSt, attachedSchema, now)

				if detachErr := cloneSt.DetachDatabase(ctx, attachedSchema); detachErr != nil {
					log.Errorw("failed to detach collection database", "error", detachErr)
					if syncErr == nil {
						syncErr = fmt.Errorf("sync: failed to detach collection database: %w", detachErr)
					}
				}

				if syncErr != nil {
					result.Err = syncErr
					return result, result.Err
				}

				newSt, err := collectionDb.Store()
				if err != nil {
					result.Err = fmt.Errorf("sync: failed to reopen collection database for group refresh: %w", err)
					return result, result.Err
				}

				parser = duckdb_parser.New(newSt.Querier(), f.validator)

				changedGroups, err := RefreshGroupInventories(ctx, newSt, NewGroupService(newSt, parser))
				if err != nil {
					result.Err = fmt.Errorf("sync: failed to refresh group inventories: %w", err)
					return result, result.Err
				}
				result.ChangedGroups = changedGroups

				log.Info("collection sync completed")
				return result, nil
			},
		},
		// 9. Inventory: build the inventory JSON with embedded cluster utilization and persist.
		{
			Status: func() models.CollectorStatus {
				return models.CollectorStatus{State: models.CollectorStateParsing}
			},
			Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
				st, err := collectionDb.Store()
				if err != nil {
					r.Err = fmt.Errorf("getting collection store: %w", err)
					return r, r.Err
				}

				log.Info("building inventory with utilization from duckdb")

				inv, err := parser.BuildInventory(ctx, nil)
				if err != nil {
					log.Errorw("failed to build inventory", "error", err)
					r.Err = fmt.Errorf("error building inventory: %w", err)
					return r, err
				}

				_, clusters, clErr := st.RightSizing().ListLatestClusterUtilization(ctx, "")
				if clErr != nil {
					log.Warnw("failed to fetch cluster utilization, continuing without it", "error", clErr)
				} else if len(clusters) > 0 {
					utilizationByClusterID := make(map[string]*inventory.ClusterUtilization, len(clusters))
					for _, c := range clusters {
						utilizationByClusterID[c.ClusterID] = &inventory.ClusterUtilization{
							// Values are already safe: the SQL query uses NULLIF to avoid division-by-zero,
							// and sql.NullFloat64 maps NULL to 0.
							CpuAvg:     c.CpuAvg,
							CpuP95:     c.CpuP95,
							CpuMax:     c.CpuMax,
							MemAvg:     min(c.MemAvg, 100),
							MemP95:     min(c.MemP95, 100),
							MemMax:     min(c.MemMax, 100),
							Confidence: c.Confidence,
						}
					}
					embeddedCount := 0
					for clusterID := range inv.Clusters {
						if util, exists := utilizationByClusterID[clusterID]; exists {
							clusterData := inv.Clusters[clusterID]
							clusterData.ClusterUtilization = util
							inv.Clusters[clusterID] = clusterData
							embeddedCount++
						}
					}
					log.Infow("embedded cluster utilization into inventory", "embedded_count", embeddedCount, "total_clusters", len(inv.Clusters))
				}

				invBytes, err := json.Marshal(converters.ToAPI(inv))
				if err != nil {
					r.Err = fmt.Errorf("failed to marshal the inventory: %w", err)
					return r, err
				}

				if err := st.Inventory().Save(ctx, invBytes); err != nil {
					r.Err = err
					return r, err
				}

				log.Info("successfully created inventory with clusters")
				r.Inventory = invBytes
				return r, nil
			},
		},
		// 10. Publish: write an inventory-update event to this collection's own outbox, plus an
		// upsert/delete event for every group whose inventory changed during stage 8's refresh.
		// The outbox lives per-collection (not in main) — mutations only ever happen against
		// the latest collection (see ServiceManager.Latest*Service()), and Console reads/clears
		// events via ServiceManager.LatestEventService(), which always resolves to this same DB.
		{
			Status: func() models.CollectorStatus {
				return models.CollectorStatus{State: models.CollectorStateParsing}
			},
			Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
				st, err := collectionDb.Store()
				if err != nil {
					r.Err = fmt.Errorf("getting collection store: %w", err)
					return r, r.Err
				}
				eventSrv := NewEventService(st)
				if err := eventSrv.AddInventoryUpdateEvent(ctx, r.Inventory); err != nil {
					r.Err = err
					return r, err
				}

				for i := range r.ChangedGroups {
					g := &r.ChangedGroups[i]
					if g.Inventory == nil {
						data, err := buildGroupInventoryDeleteEventData(g)
						if err != nil {
							r.Err = fmt.Errorf("building inventory delete event data for group %s: %w", g.ID, err)
							return r, r.Err
						}
						if err := eventSrv.AddGroupInventoryDeleteEvent(ctx, data); err != nil {
							r.Err = fmt.Errorf("adding group delete event for group %s: %w", g.ID, err)
							return r, r.Err
						}
						continue
					}

					data, err := buildGroupInventoryEventData(g)
					if err != nil {
						r.Err = fmt.Errorf("building inventory event data for group %s: %w", g.ID, err)
						return r, r.Err
					}
					if err := eventSrv.AddGroupInventoryEvent(ctx, data); err != nil {
						r.Err = fmt.Errorf("adding group inventory event for group %s: %w", g.ID, err)
						return r, r.Err
					}
				}

				if err := st.Checkpoint(ctx); err != nil {
					r.Err = err
					return r, err
				}

				return r, nil
			},
		},
		// 10. Add to pool: add the collection DB to the pool and mark as completed.
		// DB is now available for queries, but status remains "parsing" until the final step.
		{
			Status: func() models.CollectorStatus {
				return models.CollectorStatus{State: models.CollectorStateParsing}
			},
			Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
				// Get the previous DB before adding the new one
				prevDB, prevErr := f.pool.Latest()

				// Add the new collection to the pool - DB is now available for queries
				f.pool.Add(collectionDb)

				// Close the previous DB after adding the new one
				if prevErr == nil {
					if err := prevDB.Close(); err != nil {
						log.Warnw("failed to close previous collection database", "db_id", prevDB.ID, "error", err)
					}
				}

				log.Infow("collection database added to pool", "id", collectionDb.ID, "path", collectionDb.Path)

				return r, nil
			},
		},
		// 11. Mark collected: transition status to "collected" now that all work is complete
		// and the DB is available in the pool.
		{
			Status: func() models.CollectorStatus {
				return models.CollectorStatus{State: models.CollectorStateCollected}
			},
			Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
				r.Completed = true
				return r, nil
			},
		},
	}

	finalize := func(ctx context.Context, result models.CollectorResult) error {
		// Cleanup: logout client, delete collection marker, handle errors and cancellations.
		if result.Client != nil {
			_ = result.Client.Logout(context.Background())
		}

		if database == "" {
			return nil
		}

		if collectionDb != nil {
			st, err := collectionDb.Store()
			if err == nil {
				if err := st.Checkpoint(ctx); err != nil {
					zap.S().Warnw("failed to checkpoint", "error", err)
				}
			}
		}

		mainDB, err := f.pool.Get(store.MainDatabaseID)
		if err != nil {
			return fmt.Errorf("failed to get main database: %w", err)
		}
		mainSt, err := mainDB.Store()
		if err != nil {
			return fmt.Errorf("failed to get main store: %w", err)
		}

		switch {
		case result.Completed:
			// Success: pool.Add already happened in work unit 10, just cleanup the marker
			if err := mainSt.Collection().Delete(ctx, database); err != nil {
				zap.S().Warnw("failed to delete collection marker", "error", err)
			}
			return nil
		case result.Err != nil:
			zap.S().Infow("collection failed", "error", result.Err)
			if err := mainSt.Collection().MarkFailed(ctx, database, result.Err.Error()); err != nil {
				zap.S().Warnw("failed to mark collection as failed", "error", err)
			}
			if collectionDb != nil {
				_ = collectionDb.Close()
				if err := os.Remove(collectionDb.Path); err != nil {
					zap.S().Warnw("failed to remove collection database file", "error", err)
				}
			}
		default:
			// Cancelled: cleanup the collection DB and marker
			if collectionDb != nil {
				_ = collectionDb.Close()
				if err := os.Remove(collectionDb.Path); err != nil {
					zap.S().Warnw("failed to remove collection database file", "error", err)
				}
			}
			if err := mainSt.Collection().Delete(ctx, database); err != nil {
				zap.S().Warnw("failed to delete collection marker", "error", err)
			}
		}
		return nil
	}

	return work.NewSliceWorkBuilder(units, finalize)
}
