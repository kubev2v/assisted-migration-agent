package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
)

const (
	hostStorageOwnerSource = `LOWER(TRIM("VI SDK UUID"))`
	hostMultipathTable     = "vhostmultipath"
	hostPathTable          = "vhostpath"
	hostNVMeTable          = "vhostnvme"

	inventoryTable       = "inventory"
	inventoryColID       = "id"
	inventoryColIsSubset = "is_subset"
	inventoryColFilename = "filename"
)

type InventoryStore struct {
	db QueryInterceptor
}

func NewInventoryStore(db QueryInterceptor) *InventoryStore {
	return &InventoryStore{db: db}
}

func (s *InventoryStore) Get(ctx context.Context) (*models.Inventory, error) {
	query, args, err := sq.Select("data", "created_at", "updated_at").
		From("inventory").
		Where(sq.Eq{"is_subset": false}).
		ToSql()
	if err != nil {
		return nil, err
	}

	row := s.db.QueryRowContext(ctx, query, args...)
	var inv models.Inventory

	err = row.Scan(&inv.Data, &inv.CreatedAt, &inv.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, srvErrors.NewInventoryNotFoundError()
	}
	if err != nil {
		return nil, err
	}

	return &inv, nil
}

func (s *InventoryStore) GetByID(ctx context.Context, vcenterID string) (models.Inventory, error) {
	query, args, err := sq.Select(inventoryColID, "data", "created_at", "updated_at", inventoryColFilename).
		From("inventory").
		Where(sq.Eq{"id": vcenterID}).
		ToSql()
	if err != nil {
		return models.Inventory{}, err
	}

	row := s.db.QueryRowContext(ctx, query, args...)
	var inv models.Inventory

	err = row.Scan(&inv.VCenterID, &inv.Data, &inv.CreatedAt, &inv.UpdatedAt, &inv.Filename)
	if errors.Is(err, sql.ErrNoRows) {
		return models.Inventory{}, srvErrors.NewInventoryNotFoundError()
	}
	if err != nil {
		return models.Inventory{}, err
	}

	return inv, nil
}

func (s *InventoryStore) ListSubsets(ctx context.Context) ([]models.Inventory, error) {
	query, args, err := sq.Select(inventoryColID, inventoryColFilename).
		From(inventoryTable).
		Where(sq.Eq{inventoryColIsSubset: true}).
		OrderBy(inventoryColID).
		ToSql()
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	inventories := make([]models.Inventory, 0)
	for rows.Next() {
		var inv models.Inventory
		if err := rows.Scan(&inv.VCenterID, &inv.Filename); err != nil {
			return nil, err
		}
		inventories = append(inventories, inv)
	}
	return inventories, rows.Err()
}

func (s *InventoryStore) Save(ctx context.Context, data []byte) error {
	return s.save(ctx, data, false, nil)
}

func (s *InventoryStore) SaveSubset(ctx context.Context, data []byte, filename string) error {
	if filename == "" {
		return s.save(ctx, data, true, nil)
	}
	return s.save(ctx, data, true, &filename)
}

func (s *InventoryStore) Delete(ctx context.Context, filter sq.Sqlizer) error {
	builder := sq.Delete("inventory")

	if filter != nil {
		builder = builder.Where(filter)
	}

	query, args, err := builder.ToSql()
	if err != nil {
		return err
	}

	if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
		return err
	}

	return nil
}

// DeleteHostStorage removes multipath and NVMe observations for a vCenter.
func (s *InventoryStore) DeleteHostStorage(ctx context.Context, vcenterID string) error {
	source := strings.ToLower(strings.TrimSpace(vcenterID))
	for _, table := range []string{hostPathTable, hostMultipathTable, hostNVMeTable} {
		scope := sq.Eq{hostStorageOwnerSource: source}
		query, args, err := sq.Delete(table).Where(scope).ToSql()
		if err != nil {
			return err
		}

		_, err = s.db.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("deleting inventory rows from %s: %w", table, err)
		}
	}
	return nil
}

func (s *InventoryStore) save(ctx context.Context, data []byte, isSubset bool, filename *string) error {
	// Remark:
	// Inventory is passed as bytes to keep backwards compability with the services
	// but, the schema changed to allow storing inventories for multi vcenter, therefore
	// we need to unmashal it here to extract vcenter id.
	// Because I only need the vcenterid and I dont want to bind the api model,
	// the unmashal is done into anonymous struct.
	// 27.10.2026 Cosmin

	var inventory = struct {
		VCenterID string `json:"vcenter_id"`
	}{}

	if err := json.Unmarshal(data, &inventory); err != nil {
		return err
	}

	query, args, err := sq.Insert("inventory").
		Columns("id", "data", "updated_at", "is_subset", inventoryColFilename).
		Values(inventory.VCenterID, data, sq.Expr("now()"), isSubset, filename).
		Suffix("ON CONFLICT (id) DO UPDATE SET data = EXCLUDED.data, updated_at = now(), filename = COALESCE(EXCLUDED.filename, inventory.filename)").
		ToSql()
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, query, args...)
	return err
}

func (s *InventoryStore) SetCollectionTime(ctx context.Context, collectedAt time.Time) error {
	query, args, err := sq.Update("about").
		Set(`"CollectionTime"`, collectedAt.UTC()).
		ToSql()
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, query, args...)
	return err
}
