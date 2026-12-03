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
	rvtoolsSourceColumn    = "rvtools_source_id"
)

// rvtoolsSourceTables are the storage tables that carry no native vCenter
// identity, so the agent stamps them with rvtools_source_id at import time.
var rvtoolsSourceTables = []struct {
	table   string
	rowKey  string
	hostKey string
}{
	{table: "vhba", rowKey: `"Host ID"`, hostKey: `"Object ID"`},
	{table: "vhostscsi", rowKey: `"Host ID"`, hostKey: `"Object ID"`},
}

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
	query, args, err := sq.Select("data", "created_at", "updated_at").
		From("inventory").
		Where(sq.Eq{"id": vcenterID}).
		ToSql()
	if err != nil {
		return models.Inventory{}, err
	}

	row := s.db.QueryRowContext(ctx, query, args...)
	var inv models.Inventory

	err = row.Scan(&inv.Data, &inv.CreatedAt, &inv.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return models.Inventory{}, srvErrors.NewInventoryNotFoundError()
	}
	if err != nil {
		return models.Inventory{}, err
	}

	return inv, nil
}

func (s *InspectionStore) GetVCenterIDs(ctx context.Context) ([]string, error) {
	query, args, err := sq.Select("id").
		From("inventory").
		Where(sq.Eq{"is_subset": true}).
		ToSql()
	if err != nil {
		return []string{}, err
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return []string{}, err
	}
	defer func() { _ = rows.Close() }()

	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return []string{}, err
		}

		ids = append(ids, id)
	}

	if err := rows.Err(); err != nil {
		return []string{}, err
	}

	return ids, nil
}

func (s *InventoryStore) Save(ctx context.Context, data []byte) error {
	return s.save(ctx, data, false)
}

func (s *InventoryStore) SaveSubset(ctx context.Context, data []byte) error {
	return s.save(ctx, data, true)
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

// DeleteVCenterSnapshot removes saved subsets matching the vCenter ID.
func (s *InventoryStore) DeleteVCenterSnapshot(ctx context.Context, vCenterID string) error {
	source := strings.ToLower(strings.TrimSpace(vCenterID))
	return s.Delete(ctx, sq.Eq{"LOWER(TRIM(id))": source, "is_subset": true})
}

// DeleteHostStorage removes multipath and NVMe observations for the provided sources.
func (s *InventoryStore) DeleteHostStorage(ctx context.Context, vcenterIDs []string) error {
	ids := make([]string, 0, len(vcenterIDs))
	for _, id := range vcenterIDs {
		id = strings.ToLower(strings.TrimSpace(id))
		if id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}

	return s.deleteInventoryRows(ctx, sq.Eq{hostStorageOwnerSource: ids}, hostPathTable, hostMultipathTable, hostNVMeTable)
}

// ScopeRVToolsSource prepares a staging database for a single vCenter snapshot.
func (s *InventoryStore) ScopeRVToolsSource(ctx context.Context, source string) error {
	var mixedSources bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM (
				SELECT "InstanceUuid" AS source FROM about
				UNION ALL
				SELECT "VI SDK UUID" FROM vhost
			) AS sources
			WHERE LOWER(TRIM(source)) NOT IN ('', 'vm', ?)
		)
	`, source).Scan(&mixedSources)
	if err != nil {
		return fmt.Errorf("checking RVTools vCenter ownership: %w", err)
	}
	if mixedSources {
		return srvErrors.NewValidationError("Each RVTools Excel file must contain data from one vCenter. Upload a separate file for each vCenter.")
	}

	for _, table := range rvtoolsSourceTables {
		query, args, err := sq.Update(table.table).Set(rvtoolsSourceColumn, source).ToSql()
		if err != nil {
			return err
		}

		_, err = s.db.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("recording RVTools source in %s: %w", table.table, err)
		}
	}

	for _, table := range []struct{ name, column string }{
		{"vinfo", `"VI SDK UUID"`},
		{"vhost", `"VI SDK UUID"`},
		{"about", `"InstanceUuid"`},
	} {
		query, args, err := sq.Update(table.name).Set(table.column, source).ToSql()
		if err != nil {
			return err
		}

		_, err = s.db.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("normalizing RVTools vCenter ID in %s: %w", table.name, err)
		}
	}
	return nil
}

// DeleteRVToolsSource removes the saved snapshot and storage infrastructure for a
// vCenter. VM rows and their dependents are removed separately to respect DuckDB
// foreign keys. Non-storage infrastructure keeps the append behavior.
func (s *InventoryStore) DeleteRVToolsSource(ctx context.Context, vCenterID string) error {
	source := strings.ToLower(strings.TrimSpace(vCenterID))
	if source == "" {
		return fmt.Errorf("missing RVTools vCenter ID")
	}

	// Older multi-vCenter collections lack source IDs for the storage tables.
	// Only remove old rows when their owner can be established.
	var onlySource bool
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT source) = 1 AND MIN(source) = ?
		FROM (
			SELECT LOWER(TRIM(id)) AS source FROM inventory WHERE is_subset
			UNION SELECT LOWER(TRIM("InstanceUuid")) FROM about
			UNION SELECT LOWER(TRIM("VI SDK UUID")) FROM vhost
			UNION SELECT LOWER(TRIM("VI SDK UUID")) FROM vinfo
		) sources
		WHERE source NOT IN ('', 'vm')
	`, source).Scan(&onlySource)
	if err != nil {
		return fmt.Errorf("checking legacy RVTools sources: %w", err)
	}

	for _, table := range rvtoolsSourceTables {
		scope := sq.Or{sq.Eq{rvtoolsSourceColumn: source}}
		unowned := sq.Eq{rvtoolsSourceColumn: nil}
		if onlySource {
			scope = append(scope, unowned)
		} else if table.hostKey != "" {
			hostColumn := table.hostKey
			owners := sq.Select(hostColumn).From("vhost").
				Where(sq.NotEq{hostColumn: ""}).
				GroupBy(hostColumn).
				Having("COUNT(*) FILTER (WHERE "+hostStorageOwnerSource+" = ?) = COUNT(*)", source)
			scope = append(scope, sq.And{unowned, sq.Expr(table.rowKey+" IN (?)", owners)})
		}

		err = s.deleteInventoryRows(ctx, scope, table.table)
		if err != nil {
			return err
		}
	}

	var hostScope sq.Sqlizer = sq.Eq{hostStorageOwnerSource: source}
	if onlySource {
		hostScope = sq.Or{
			sq.Eq{hostStorageOwnerSource: []string{"", "vm", source}},
			sq.Eq{`"VI SDK UUID"`: nil},
		}
	}

	err = s.deleteInventoryRows(ctx, hostScope, "vhost")
	if err != nil {
		return err
	}

	err = s.deleteInventoryRows(ctx, sq.Eq{`LOWER(TRIM("InstanceUuid"))`: source}, "about")
	if err != nil {
		return err
	}

	err = s.DeleteHostStorage(ctx, []string{source})
	if err != nil {
		return err
	}

	return s.DeleteVCenterSnapshot(ctx, source)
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

func (s *InventoryStore) deleteInventoryRows(ctx context.Context, scope sq.Sqlizer, tables ...string) error {
	for _, table := range tables {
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

func (s *InventoryStore) save(ctx context.Context, data []byte, isSubset bool) error {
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
		Columns("id", "data", "updated_at", "is_subset").
		Values(inventory.VCenterID, data, sq.Expr("now()"), isSubset).
		Suffix("ON CONFLICT (id) DO UPDATE SET data = EXCLUDED.data, updated_at = now()").
		ToSql()
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, query, args...)
	return err
}
