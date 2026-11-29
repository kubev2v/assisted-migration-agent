package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	sq "github.com/Masterminds/squirrel"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
)

const (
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

func (s *InventoryStore) ListSubsets(ctx context.Context) (map[string]*string, error) {
	query, args, err := sq.Select(inventoryColID, inventoryColFilename).
		From(inventoryTable).
		Where(sq.Eq{inventoryColIsSubset: true}).
		ToSql()
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	filenames := make(map[string]*string)
	for rows.Next() {
		var id string
		var filename *string
		if err := rows.Scan(&id, &filename); err != nil {
			return nil, err
		}
		filenames[id] = filename
	}
	return filenames, rows.Err()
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

func (s *InventoryStore) DeleteVCenterInfra(ctx context.Context, vcenterID string) error {
	owner := sq.Eq{`"VI SDK UUID"`: vcenterID}
	hostIDs := sq.Select(`"Object ID"`).
		From("vhost").
		Where(owner).
		Where(`"Object ID" IN (` + singleSourceHostIDsQuery + `)`)
	hostFilter := sq.Expr(`"Host ID" IN (?)`, hostIDs)

	// Resolve host ownership before deleting vhost rows, while collisions are still visible.
	tables := []struct {
		name   string
		filter sq.Sqlizer
	}{
		{name: "vnic", filter: hostFilter},
		{name: "vhba", filter: hostFilter},
		{name: "vhostscsi", filter: hostFilter},
		{name: "physical_nic_connections", filter: hostFilter},
		{name: "host_network_policies", filter: hostFilter},
		{name: "vport", filter: owner},
		{name: "dvport", filter: owner},
		{name: "vhostmultipath", filter: owner},
		{name: "vhostpath", filter: owner},
		{name: "vhostnvme", filter: owner},
		{name: "vhost", filter: owner},
		{name: "dvswitch", filter: owner},
		{name: "vdatastore", filter: owner},
		{name: "vcluster", filter: owner},
		{name: "about", filter: sq.Eq{`"InstanceUuid"`: vcenterID}},
	}

	for _, table := range tables {
		query, args, err := sq.Delete(table.name).Where(table.filter).ToSql()
		if err != nil {
			return fmt.Errorf("building delete query for %s: %w", table.name, err)
		}

		if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("deleting from %s: %w", table.name, err)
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
