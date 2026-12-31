package services

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"uuid"

	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"
	"github.com/kubev2v/migration-planner/pkg/inventory"
	"go.uber.org/zap"

	"github.com/kubev2v/assisted-migration-agent/internal/filter"
	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/pkg/converters"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
)

type InventoryService struct {
	store *store.Store
}

func NewInventoryService(st *store.Store) *InventoryService {
	srv := &InventoryService{
		store: st,
	}

	return srv
}

// GetInventory retrieves the stored aggregated inventory.
func (s *InventoryService) GetInventory(ctx context.Context) (*models.Inventory, error) {
	return s.store.Inventory().Get(ctx)
}

// GetAggregatedInventory returns the stored aggregate and its vCenter subsets.
func (s *InventoryService) GetAggregatedInventory(ctx context.Context) (models.VCenterInventory, error) {
	inv, err := s.store.Inventory().Get(ctx)
	if err != nil {
		return models.VCenterInventory{}, err
	}

	vcenters, err := s.store.Inventory().ListSubsets(ctx)
	if err != nil {
		return models.VCenterInventory{}, err
	}

	return models.VCenterInventory{
		Data:      inv.Data,
		CreatedAt: inv.CreatedAt,
		UpdatedAt: inv.UpdatedAt,
		Vcenters:  vcenters,
	}, nil
}

func (s *InventoryService) GetVCenterInventory(ctx context.Context, vcenterID string) (models.Inventory, error) {
	return s.store.Inventory().GetByID(ctx, vcenterID)
}

// BuildInventory uses current source rows; an empty VM list includes all VMs.
func (s *InventoryService) BuildInventory(ctx context.Context, vmIDs []string) (*inventory.Inventory, error) {
	inv, err := s.buildInventory(ctx, vmIDs)
	if err != nil {
		return nil, err
	}

	if len(vmIDs) == 0 && inv.VCenterID == "" {
		// Verify the collection exists by checking for vCenter metadata.
		// An empty collection with metadata is valid and should return an aggregated inventory.
		var vcenterID string
		if err := s.store.Querier().QueryRowContext(ctx, `SELECT "InstanceUuid" FROM about LIMIT 1`).Scan(&vcenterID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, srvErrors.NewInventoryNotFoundError()
			}
			return nil, err
		}
		inv.VCenterID = "aggregated"
		inv.VCenterVersion = "aggregated"
	}

	return inv, nil
}

func (s *InventoryService) BuildAggregatedInventory(ctx context.Context) (models.VCenterInventory, error) {
	stored, err := s.store.Inventory().Get(ctx)
	if err != nil {
		return models.VCenterInventory{}, err
	}

	vcenters, err := s.store.Inventory().ListSubsets(ctx)
	if err != nil {
		return models.VCenterInventory{}, err
	}

	inv, err := s.buildInventory(ctx, nil)
	if err != nil {
		return models.VCenterInventory{}, err
	}
	inv.VCenterID = "aggregated"
	inv.VCenterVersion = "aggregated"

	invBytes, err := json.Marshal(converters.ToAPI(inv))
	if err != nil {
		return models.VCenterInventory{}, fmt.Errorf("marshaling aggregated inventory: %w", err)
	}

	return models.VCenterInventory{
		Data:      invBytes,
		CreatedAt: stored.CreatedAt,
		UpdatedAt: stored.UpdatedAt,
		Vcenters:  vcenters,
	}, nil
}

// DeleteVCenterInventory removes the saved subset and source facts, then refreshes the aggregate.
func (s *InventoryService) DeleteVCenterInventory(ctx context.Context, vCenterID uuid.UUID) error {
	if _, err := s.store.Inventory().GetByID(ctx, vCenterID.String()); err != nil {
		return err
	}

	expression := fmt.Sprintf("vcenter_id = %q", vCenterID.String())
	// DuckDB cannot delete FK parents and children in the same transaction.
	// https://github.com/duckdb/duckdb/issues/13819
	if err := NewVMService(s.store, s).Delete(ctx, expression); err != nil {
		return fmt.Errorf("deleting VMs for vCenter %s: %w", vCenterID, err)
	}

	if err := NewRightsizingService(s.store).DeleteByVCenter(ctx, vCenterID.String()); err != nil {
		return fmt.Errorf("deleting rightsizing data for vCenter %s: %w", vCenterID, err)
	}

	return s.store.WithTx(ctx, func(txCtx context.Context) error {
		inventoryFilter, err := filter.ParseWithInventoryMap([]byte(expression))
		if err != nil {
			return fmt.Errorf("parsing filter expression: %w", err)
		}

		if err := s.store.Inventory().DeleteVCenterInfra(txCtx, vCenterID.String()); err != nil {
			return fmt.Errorf("deleting infrastructure for vCenter %s: %w", vCenterID, err)
		}

		if err := s.store.Inventory().Delete(txCtx, inventoryFilter); err != nil {
			return fmt.Errorf("deleting inventories: %w", err)
		}

		inv, err := s.buildInventory(txCtx, nil)
		if err != nil {
			return fmt.Errorf("rebuilding main inventory: %w", err)
		}
		inv.VCenterID = "aggregated"
		inv.VCenterVersion = "aggregated"

		invBytes, err := json.Marshal(converters.ToAPI(inv))
		if err != nil {
			return fmt.Errorf("marshaling main inventory: %w", err)
		}

		if err := s.store.Inventory().Save(txCtx, invBytes); err != nil {
			return fmt.Errorf("saving main inventory: %w", err)
		}

		if err := NewGroupService(s.store, s).RefreshAll(txCtx); err != nil {
			return fmt.Errorf("refreshing group inventories: %w", err)
		}

		return nil
	})
}

func (s *InventoryService) buildInventory(ctx context.Context, vmIDs []string) (*inventory.Inventory, error) {
	inv, err := duckdb_parser.New(s.store.Querier(), nil).BuildInventory(ctx, vmIDs)
	if err != nil {
		return nil, fmt.Errorf("building inventory: %w", err)
	}
	if len(vmIDs) > 0 {
		return inv, nil
	}

	_, clusters, err := s.store.RightSizing().ListLatestClusterUtilization(ctx, "")
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		zap.S().Named("inventory_service").Warnw("failed to fetch cluster utilization, continuing without it", "error", err)
		return inv, nil
	}

	for _, cluster := range clusters {
		data, exists := inv.Clusters[cluster.ClusterID]
		if !exists {
			continue
		}
		data.ClusterUtilization = &inventory.ClusterUtilization{
			CpuAvg:     cluster.CpuAvg,
			CpuP95:     cluster.CpuP95,
			CpuMax:     cluster.CpuMax,
			MemAvg:     min(cluster.MemAvg, 100),
			MemP95:     min(cluster.MemP95, 100),
			MemMax:     min(cluster.MemMax, 100),
			Confidence: cluster.Confidence,
		}
		inv.Clusters[cluster.ClusterID] = data
	}

	return inv, nil
}
