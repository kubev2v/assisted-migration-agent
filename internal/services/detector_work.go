package services

import (
	"context"
	"fmt"

	"go.uber.org/zap"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
	"github.com/kubev2v/assisted-migration-agent/pkg/work"
)

// detectorWorkFactory builds one detector pipeline per detection run. The run
// consumes the collection's detection queue, one rule at a time.
type detectorWorkFactory struct {
	collectionDB *store.Database
	mainDB       *store.Database
}

func newDetectorWorkFactory(collectionDB *store.Database, mainDB *store.Database) *detectorWorkFactory {
	return &detectorWorkFactory{collectionDB: collectionDB, mainDB: mainDB}
}

// Build opens the collection and main stores and wires the appliance services
// before the pipeline starts.
func (f *detectorWorkFactory) Build() (work.WorkBuilder[models.DetectorStatus, models.DetectorResult], error) {
	collectionStore, err := f.collectionDB.Store()
	if err != nil {
		return nil, fmt.Errorf("getting collection store for appliance detection: %w", err)
	}

	mainStore, err := f.mainDB.Store()
	if err != nil {
		return nil, fmt.Errorf("getting main store for appliance detection: %w", err)
	}

	rulesSrv, err := NewApplianceRulesService(mainStore)
	if err != nil {
		return nil, fmt.Errorf("creating appliance rules service: %w", err)
	}

	applianceSrv, err := NewApplianceService(collectionStore, rulesSrv)
	if err != nil {
		return nil, fmt.Errorf("creating appliance service: %w", err)
	}

	return &detectorWorkBuilder{
		store:        collectionStore,
		applianceSrv: applianceSrv,
	}, nil
}

// detectorWorkBuilder turns the detection queue into one work unit per rule.
// The queue is read through the appliance service, so the builder owns no
// queue state of its own.
type detectorWorkBuilder struct {
	store        *store.Store
	applianceSrv *ApplianceService
	done         bool
}

func (b *detectorWorkBuilder) Next() (work.WorkUnit[models.DetectorStatus, models.DetectorResult], bool) {
	if b.done {
		return work.WorkUnit[models.DetectorStatus, models.DetectorResult]{}, false
	}

	// The builder has no context of its own; queue access must not inherit the
	// request context that started the detector.
	ruleID, found, err := b.applianceSrv.NextRuleToDetect(context.Background())
	if err != nil {
		b.done = true

		return work.WorkUnit[models.DetectorStatus, models.DetectorResult]{
			Status: func() models.DetectorStatus {
				return models.DetectorStatus{State: models.DetectorStateDetecting}
			},
			Work: func(_ context.Context, result models.DetectorResult) (models.DetectorResult, error) {
				result.Err = err
				return result, err
			},
		}, true
	}

	if !found {
		b.done = true

		// This is needed because the last status is stored in DetectorService
		return work.WorkUnit[models.DetectorStatus, models.DetectorResult]{
			Status: func() models.DetectorStatus {
				return models.DetectorStatus{State: models.DetectorStateDone}
			},
			Work: func(_ context.Context, result models.DetectorResult) (models.DetectorResult, error) {
				return result, nil
			},
		}, true
	}

	return work.WorkUnit[models.DetectorStatus, models.DetectorResult]{
		Status: func() models.DetectorStatus {
			return models.DetectorStatus{State: models.DetectorStateDetecting}
		},
		Work: func(ctx context.Context, result models.DetectorResult) (models.DetectorResult, error) {
			ruleFilter := fmt.Sprintf("id = %d", ruleID)

			results, err := b.applianceSrv.Detect(ctx, "", ruleFilter)
			// It can happen the rule to be deleted while waiting
			if srvErrors.IsNoRulesError(err) {
				zap.S().Infow("skipping appliance detection; rule no longer exists", "rule_id", ruleID)
				return result, nil
			}
			if err != nil {
				result.Err = err
				return result, err
			}

			err = b.store.WithTx(ctx, func(txCtx context.Context) error {
				if err := b.store.ApplianceResults().DeleteResults(txCtx, ruleID); err != nil {
					return err
				}

				return b.store.ApplianceResults().InsertResults(txCtx, results)
			})
			if err != nil {
				result.Err = err
				return result, err
			}

			return result, nil
		},
	}, true
}

func (b *detectorWorkBuilder) Finalize(_ context.Context, _ models.DetectorResult) error {
	return nil
}
