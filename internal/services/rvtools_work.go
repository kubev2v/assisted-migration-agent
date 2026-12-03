package services

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"uuid"

	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"
	"github.com/kubev2v/migration-planner/pkg/opa"
	"go.uber.org/zap"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	"github.com/kubev2v/assisted-migration-agent/pkg/converters"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
	"github.com/kubev2v/assisted-migration-agent/pkg/work"
)

type rvtoolsWorkFactory struct {
	pool         *store.Pool
	dataDir      string
	validator    *opa.Validator
	rvToolsFiles []string
	updateOp     bool
}

func newRvtoolWorkFactory(pool *store.Pool, rvToolsFiles []string, isUpdateOp bool, dataDir string, validator *opa.Validator) (*rvtoolsWorkFactory, error) {
	return &rvtoolsWorkFactory{
		pool:         pool,
		dataDir:      dataDir,
		validator:    validator,
		rvToolsFiles: rvToolsFiles,
		updateOp:     isUpdateOp,
	}, nil
}

func (f *rvtoolsWorkFactory) Build() work.WorkBuilder[models.CollectorStatus, models.CollectorResult] {
	log := zap.S().Named("collector_service")

	var collectionDb *store.Database
	database := fmt.Sprintf("collection_%d", time.Now().Unix())

	units := []work.WorkUnit[models.CollectorStatus, models.CollectorResult]{}

	// check if we already have a collection
	// if not start normal collection
	updateOp := f.updateOp
	if _, err := f.pool.Latest(); err != nil {
		updateOp = false
	}

	if updateOp {
		units = append(units, work.WorkUnit[models.CollectorStatus, models.CollectorResult]{
			Status: func() models.CollectorStatus {
				return models.CollectorStatus{State: models.CollectorStateCollecting}
			},
			Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
				db, err := f.pool.Latest()
				if err != nil {
					r.Err = err
					return r, err
				}

				cloneDB, err := db.Clone(ctx)
				if err != nil {
					r.Err = err
					return r, err
				}
				defer func() {
					if err := os.Remove(cloneDB.Path); err != nil {
						zap.S().Warnw("failed to remove clone", "path", cloneDB.Path, "error", err)
					}
				}()

				if err := cloneDB.Close(); err != nil {
					r.Err = err
					return r, err
				}

				in, err := os.Open(cloneDB.Path)
				if err != nil {
					r.Err = err
					return r, err
				}
				defer func() { _ = in.Close() }()

				dbPath := filepath.Join(f.dataDir, database+".duckdb")
				hash := sha256.Sum256([]byte(dbPath))
				id := hex.EncodeToString(hash[:])[:6]

				out, err := os.Create(dbPath)
				if err != nil {
					r.Err = err
					return r, err
				}
				defer func() { _ = out.Close() }()

				if _, err := io.Copy(out, in); err != nil {
					r.Err = err
					return r, err
				}

				if err := out.Sync(); err != nil {
					r.Err = err
					return r, err
				}

				var dbError error
				collectionDb, dbError = f.pool.NewDatabase(cloneDB.ID, dbPath, time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
				if dbError != nil {
					r.Err = fmt.Errorf("opening collection database %s: %w", database, dbError)
					return r, r.Err
				}
				collectionDb.ID = id

				if err := ctx.Err(); err != nil {
					r.Err = err
					r.Canceled = true
					return r, err
				}

				return r, nil
			},
		})
	}

	units = append(units, work.WorkUnit[models.CollectorStatus, models.CollectorResult]{
		Status: func() models.CollectorStatus {
			return models.CollectorStatus{State: models.CollectorStateCollecting}
		},
		Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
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

			dbPath := filepath.Join(f.dataDir, database+".duckdb")
			hash := sha256.Sum256([]byte(dbPath))
			id := hex.EncodeToString(hash[:])[:6]

			if collectionDb == nil {
				var dbError error
				collectionDb, dbError = f.pool.NewDatabase(id, dbPath, time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
				if dbError != nil {
					r.Err = &duckdb_parser.RVToolsProcessingError{
						Stage: duckdb_parser.RVToolsStageInitialization,
						Cause: fmt.Errorf("opening collection database %s: %w", database, dbError),
					}
					return r, r.Err
				}
			}

			if err := collectionDb.Migrate(ctx, func(ctx context.Context, sqlDb *sql.DB) error {
				st, err := collectionDb.Store()
				if err != nil {
					return err
				}

				parser := duckdb_parser.New(st.Querier(), f.validator)
				if err := parser.Init(); err != nil {
					return err
				}

				return migrations.RunCollection(ctx, sqlDb, database)
			}); err != nil {
				_ = collectionDb.Close()
				r.Err = &duckdb_parser.RVToolsProcessingError{
					Stage: duckdb_parser.RVToolsStageInitialization,
					Cause: fmt.Errorf("migrating collection database %s: %w", database, err),
				}
				return r, r.Err
			}

			log.Infow("collection database created", "path", collectionDb.Path)

			if err := ctx.Err(); err != nil {
				r.Err = err
				r.Canceled = true
				return r, err
			}

			return r, nil
		},
	})

	// 2. Ingest: parse each RVTools Excel file in the temporary DB, then append
	// its tables to the collection DB before cleaning up for the next file.
	for _, file := range f.rvToolsFiles {
		units = append(units, work.WorkUnit[models.CollectorStatus, models.CollectorResult]{
			Status: func() models.CollectorStatus {
				return models.CollectorStatus{State: models.CollectorStateCollecting}
			},
			Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
				// create temporay db which is used to parse rvtools
				// the result of this db will be appended into the final one
				dbID := fmt.Sprintf("temporary_db_%s", strings.ReplaceAll(uuid.New().String(), "-", "")[:6])
				tempDBPath := filepath.Join(f.dataDir, fmt.Sprintf("%s.duckdb", dbID))

				collectionTemporaryDB, err := f.pool.NewDatabase(uuid.New().String(), tempDBPath, time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
				if err != nil {
					r.Err = &duckdb_parser.RVToolsProcessingError{
						Stage:    duckdb_parser.RVToolsStageInitialization,
						Filename: file,
						Cause:    fmt.Errorf("opening collection database %s: %w", tempDBPath, err),
					}
					return r, r.Err
				}
				defer func() {
					_ = collectionTemporaryDB.Close()
					_ = f.pool.Delete(dbID)
					_ = os.Remove(tempDBPath)
				}()

				if err := collectionTemporaryDB.Migrate(ctx, func(ctx context.Context, sqlDb *sql.DB) error {
					st, err := collectionTemporaryDB.Store()
					if err != nil {
						return err
					}

					parser := duckdb_parser.New(st.Querier(), f.validator)
					if err := parser.Init(); err != nil {
						return err
					}

					err = migrations.RunCollection(ctx, sqlDb, dbID)
					return err
				}); err != nil {
					_ = collectionTemporaryDB.Close()
					r.Err = &duckdb_parser.RVToolsProcessingError{
						Stage: duckdb_parser.RVToolsStageInitialization,
						Cause: fmt.Errorf("migrating collection database %s: %w", database, err),
					}
					return r, r.Err
				}

				log.Infow("temporary collection database created", "path", collectionTemporaryDB.Path)
				tempStore, err := collectionTemporaryDB.Store()
				if err != nil {
					r.Err = fmt.Errorf("getting temporary collection store: %w", err)
					return r, r.Err
				}

				parser := duckdb_parser.New(tempStore.Querier(), f.validator)

				log.Infow("ingesting rvtools file", "file", file)
				result, err := parser.IngestRvTools(ctx, file)
				if err != nil {
					log.Errorw("failed to ingest rvtools file", "file", file, "error", err)
					r.Err = &duckdb_parser.RVToolsProcessingError{
						Stage:    duckdb_parser.RVToolsStageParsing,
						Filename: file,
						Cause:    fmt.Errorf("ingesting rvtools file %s: %w", file, err),
					}
					return r, r.Err
				}

				for _, w := range result.Warnings {
					log.Warnw("rvtools validation warning", "file", file, "code", w.Code, "message", w.Message)
				}

				vCenterID, err := parser.VCenterID(ctx)
				if err != nil {
					r.Err = fmt.Errorf("reading the vCenter ID for %s: %w", file, err)
					return r, r.Err
				}
				vCenterID = strings.ToLower(strings.TrimSpace(vCenterID))
				if vCenterID == "" || vCenterID == "vm" || vCenterID == "aggregated" {
					r.Err = fmt.Errorf("RVTools file %s has no usable vCenter ID", file)
					return r, r.Err
				}

				err = tempStore.WithTx(ctx, func(txCtx context.Context) error {
					return tempStore.Inventory().ScopeRVToolsSource(txCtx, vCenterID)
				})
				if err != nil {
					r.Err = fmt.Errorf("scoping RVTools inventory for %s: %w", file, err)
					return r, r.Err
				}

				collectionStore, err := collectionDb.Store()
				if err != nil {
					r.Err = fmt.Errorf("getting collection store for %s: %w", file, err)
					return r, r.Err
				}

				if updateOp {
					err = copyRVToolsVMSettings(ctx, collectionStore, collectionTemporaryDB)
					if err != nil {
						r.Err = fmt.Errorf("copying local VM settings for %s: %w", file, err)
						return r, r.Err
					}

					tempStore, err = collectionTemporaryDB.Store()
					if err != nil {
						r.Err = fmt.Errorf("reopening temporary collection store for %s: %w", file, err)
						return r, r.Err
					}
					parser = duckdb_parser.New(tempStore.Querier(), f.validator)
				}

				inv, err := parser.BuildInventory(ctx, nil)
				if err != nil {
					r.Err = &duckdb_parser.RVToolsProcessingError{
						Stage:    duckdb_parser.RVToolsStageParsing,
						Filename: file,
						Cause:    fmt.Errorf("error building inventory for %s: %w", file, err),
					}
					return r, r.Err
				}

				invBytes, err := json.Marshal(converters.ToAPI(inv))
				if err != nil {
					r.Err = fmt.Errorf("failed to marshal inventory for %s: %w", file, err)
					return r, r.Err
				}

				err = tempStore.Inventory().SaveSubset(ctx, invBytes)
				if err != nil {
					r.Err = fmt.Errorf("saving the vCenter snapshot for %s: %w", file, err)
					return r, r.Err
				}

				if err := tempStore.Checkpoint(ctx); err != nil {
					log.Errorw("checkpoint failed after ingesting", "file", file, "error", err)
					r.Err = fmt.Errorf("checkpoint after ingesting %s: %w", file, err)
					return r, r.Err
				}

				if err := collectionTemporaryDB.Close(); err != nil {
					r.Err = &duckdb_parser.RVToolsProcessingError{
						Stage:    duckdb_parser.RVToolsStageCleanup,
						Filename: file,
						Cause:    fmt.Errorf("closing temporary collection database after ingesting %s: %w", file, err),
					}
					return r, r.Err
				}

				// DuckDB requires VM child rows to be committed before deleting their parents.
				// Both operations run on the unpublished collection.
				err = collectionStore.VM().DeleteByVCenter(ctx, vCenterID)
				if err != nil {
					r.Err = fmt.Errorf("removing previous VMs for %s: %w", file, err)
					return r, r.Err
				}

				err = collectionStore.WithTx(ctx, func(txCtx context.Context) error {
					return collectionStore.Inventory().DeleteRVToolsSource(txCtx, vCenterID)
				})
				if err != nil {
					r.Err = fmt.Errorf("removing previous inventory for %s: %w", file, err)
					return r, r.Err
				}

				err = collectionDb.AppendRVTools(ctx, collectionTemporaryDB)
				if err != nil {
					r.Err = fmt.Errorf("appending temporary collection database after ingesting %s: %w", file, err)
					return r, r.Err
				}

				log.Infow("rvtools file ingested", "file", file)

				if err := ctx.Err(); err != nil {
					r.Err = err
					r.Canceled = true
					return r, err
				}

				return r, nil
			},
		})
	}

	// 3. Inventory: build the inventory JSON and persist.
	units = append(units, work.WorkUnit[models.CollectorStatus, models.CollectorResult]{
		Status: func() models.CollectorStatus {
			return models.CollectorStatus{State: models.CollectorStateParsing}
		},
		Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
			st, err := collectionDb.Store()
			if err != nil {
				r.Err = fmt.Errorf("getting collection store: %w", err)
				return r, r.Err
			}

			log.Info("building inventory from rvtools data")
			parser := duckdb_parser.New(st.Querier(), f.validator)
			inv, err := parser.BuildInventory(ctx, nil)
			if err != nil {
				r.Err = fmt.Errorf("error building inventory: %w", err)
				return r, r.Err
			}

			// generate a random UUID for this inventory since is the aggregated
			inv.VCenterID = "aggregated"
			// set version to aggregated since this inventory is the aggregated one
			inv.VCenterVersion = "aggregated"

			invBytes, err := json.Marshal(converters.ToAPI(inv))
			if err != nil {
				r.Err = fmt.Errorf("failed to marshal inventory: %w", err)
				return r, r.Err
			}

			if err := st.Inventory().Save(ctx, invBytes); err != nil {
				r.Err = err
				return r, r.Err
			}

			err = NewGroupService(st, parser).RefreshAll(ctx)
			if err != nil {
				r.Err = fmt.Errorf("refreshing group inventories: %w", err)
				return r, r.Err
			}

			log.Info("inventory created from rvtools data")
			r.Inventory = invBytes

			if err := ctx.Err(); err != nil {
				r.Err = err
				r.Canceled = true
				return r, err
			}

			return r, nil
		},
	})

	// 4. Add collection to the pool
	units = append(units, work.WorkUnit[models.CollectorStatus, models.CollectorResult]{
		Status: func() models.CollectorStatus {
			return models.CollectorStatus{State: models.CollectorStateCollected}
		},
		Work: func(ctx context.Context, r models.CollectorResult) (models.CollectorResult, error) {
			st, err := collectionDb.Store()
			if err != nil {
				r.Err = err
				return r, err
			}

			if err := st.Checkpoint(ctx); err != nil {
				r.Err = err
				return r, err
			}

			mainDB, err := f.pool.Get(store.MainDatabaseID)
			if err != nil {
				err := fmt.Errorf("failed to get main database: %w", err)
				r.Err = err
				return r, err
			}

			mainSt, err := mainDB.Store()
			if err != nil {
				err := fmt.Errorf("failed to get main store: %w", err)
				r.Err = err
				return r, err
			}

			if err := ctx.Err(); err != nil {
				r.Canceled = true
				r.Err = err
				return r, err
			}

			if err := mainSt.Collection().Delete(ctx, database); err != nil {
				r.Err = err
				return r, err
			}

			f.pool.Add(collectionDb)
			r.Completed = true

			zap.S().Infow("collection database added to pool", "id", collectionDb.ID, "path", collectionDb.Path)

			return r, nil
		},
	})

	finalize := func(ctx context.Context, result models.CollectorResult) error {
		for _, file := range f.rvToolsFiles {
			if _, err := os.Stat(file); err != nil {
				continue // it could ErrNotExist or any other err so continue
			}
			if err := os.Remove(file); err != nil {
				zap.S().Warnw("failed to remove rvtools file", "file", file, "error", err)
			}
		}

		if result.Completed {
			return nil
		}

		// There are only 2 situations when we can hit this line: cancelation or error
		// For both, we need to remove the collectionDb if present
		mainDB, err := f.pool.Get(store.MainDatabaseID)
		if err != nil {
			zap.S().Errorw("failed to get main database during RVTools finalization", "error", err)
			return fmt.Errorf("failed to get main database: %w", err)
		}

		mainSt, err := mainDB.Store()
		if err != nil {
			zap.S().Errorw("failed to get main store during RVTools finalization", "error", err)
			return fmt.Errorf("failed to get main store: %w", err)
		}

		// Cancelled before publish: drop the marker and the database file.
		// In case of canceling, there's no point in keeping the collection around. We don't need to inspect it.
		if result.Canceled {
			if err := mainSt.Collection().Delete(ctx, database); err != nil {
				zap.S().Warnw("failed to delete collection marker", "error", err)
			}

			if collectionDb == nil {
				return nil
			}

			if err := f.pool.Delete(collectionDb.ID); err != nil {
				zap.S().Warnw("failed to remove collection database from pool", "id", collectionDb.ID, "error", err)
			}

			_ = collectionDb.Close()
			if err := os.Remove(collectionDb.Path); err != nil {
				zap.S().Warnw("failed to remove collection database file", "error", err)
			}

			return nil
		}

		// Process the error
		message := duckdb_parser.RVToolsFailureMessage

		var processing *duckdb_parser.RVToolsProcessingError
		var validation *duckdb_parser.SchemaValidationError
		var input *srvErrors.ValidationError
		var workbook *duckdb_parser.XLSXError

		stage := duckdb_parser.RVToolsStageParsing
		if errors.As(result.Err, &processing) {
			stage = processing.Stage
		}

		switch stage {
		case duckdb_parser.RVToolsStageInitialization:
			message = "Could not start processing the RVTools file"
		case duckdb_parser.RVToolsStageParsing:
			switch {
			case errors.As(result.Err, &validation):
				if text := validation.Error(); text != "" {
					message = text
				}
				zap.S().Errorw("RVTools schema validation failed", "issues", validation.Result.Errors)
			case errors.As(result.Err, &input):
				message = input.Error()
			case errors.As(result.Err, &workbook):
				message = workbook.Error()
				zap.S().Errorw("failed to read RVTools workbook", "error", workbook.Cause)
			}
		}

		if err := mainSt.Collection().MarkFailed(ctx, database, message); err != nil {
			zap.S().Warnw("failed to mark collection as failed", "error", err)
		}

		zap.S().Errorw("pipeline failed", "error", result.Err)

		return nil
	}

	return work.NewSliceWorkBuilder(units, finalize)
}
