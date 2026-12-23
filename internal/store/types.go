package store

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"

	duckdb "github.com/duckdb/duckdb-go/v2"
	duckdbmodels "github.com/kubev2v/migration-planner/pkg/duckdb_parser/models"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
)

// rowScanner is satisfied by both *sql.Row and *sql.Rows, allowing scanXxx
// functions to work with both single-row and multi-row query results.
type rowScanner interface {
	Scan(dest ...any) error
}

type vmDetailDisk struct {
	duckdbmodels.Disk
	storageArrays      duckdbmodels.StorageArrays
	storageContainerID string
	members            sharedDiskMembers
}

type vmDetailDisks []vmDetailDisk

func (d *vmDetailDisks) Scan(src any) error {
	if src == nil {
		*d = nil
		return nil
	}

	rows, ok := src.([]any)
	if !ok {
		return fmt.Errorf("scanning VM detail disks: expected []any, got %T", src)
	}

	var disks duckdbmodels.Disks
	err := disks.Scan(rows)
	if err != nil {
		return err
	}

	result := make(vmDetailDisks, 0, len(disks))
	// Planner's scanner preserves the order of the disk structs and skips non-struct entries.
	for _, row := range rows {
		fields, ok := row.(map[string]any)
		if !ok {
			continue
		}
		disk := vmDetailDisk{
			Disk:               disks[len(result)],
			storageContainerID: toString(fields["DatastoreStorageContainerID"]),
		}
		err = disk.storageArrays.Scan(fields["DatastoreStorageArrays"])
		if err != nil {
			return fmt.Errorf("scanning disk datastore storage arrays: %w", err)
		}

		err = disk.members.Scan(fields["Members"])
		if err != nil {
			return err
		}

		result = append(result, disk)
	}
	*d = result
	return nil
}

type sharedDiskMembers []models.SharedDiskMember

func (m *sharedDiskMembers) Scan(src any) error {
	if src == nil {
		*m = nil
		return nil
	}

	rows, ok := src.([]any)
	if !ok {
		return fmt.Errorf("scanning shared disk members: expected list, got %T", src)
	}

	members := make(sharedDiskMembers, 0, len(rows))
	for _, row := range rows {
		fields, ok := row.(map[string]any)
		if !ok {
			return fmt.Errorf("scanning shared disk member: expected struct, got %T", row)
		}

		members = append(members, models.SharedDiskMember{
			VMID:       toString(fields["VMID"]),
			Name:       toString(fields["Name"]),
			Cluster:    toString(fields["Cluster"]),
			PowerState: toString(fields["PowerState"]),
			File:       toString(fields["File"]),
			Bus:        toString(fields["Bus"]),
			Mode:       toString(fields["Mode"]),
		})
	}

	*m = members
	return nil
}

// StringArray is a scanner for DuckDB VARCHAR[] arrays.
// DuckDB returns arrays as []interface{}, this converts them to []string.
type StringArray []string

// Scan implements sql.Scanner for DuckDB VARCHAR[] arrays.
func (s *StringArray) Scan(src any) error {
	if src == nil {
		*s = []string{}
		return nil
	}

	switch v := src.(type) {
	case []interface{}:
		result := make([]string, len(v))
		for i, elem := range v {
			if elem == nil {
				result[i] = ""
			} else if str, ok := elem.(string); ok {
				result[i] = str
			} else {
				result[i] = fmt.Sprintf("%v", elem)
			}
		}
		*s = result
		return nil
	case []string:
		*s = v
		return nil
	default:
		return fmt.Errorf("unsupported type for StringArray: %T", src)
	}
}

// IntArray is a scanner for DuckDB BIGINT[] arrays.
// DuckDB returns arrays as []any of int64 values.
type IntArray []int64

// Scan implements sql.Scanner for DuckDB BIGINT[] arrays.
func (a *IntArray) Scan(src any) error {
	if src == nil {
		*a = []int64{}
		return nil
	}

	values, ok := src.([]any)
	if !ok {
		return fmt.Errorf("unsupported type for IntArray: %T", src)
	}

	result := make([]int64, 0, len(values))
	for _, elem := range values {
		number, ok := elem.(int64)
		if !ok {
			return fmt.Errorf("unsupported element for IntArray: %T", elem)
		}

		result = append(result, number)
	}

	*a = result
	return nil
}

// BoolArray is a scanner for DuckDB BOOLEAN[] arrays.
type BoolArray []bool

func (a *BoolArray) Scan(src any) error {
	if src == nil {
		*a = []bool{}
		return nil
	}

	switch v := src.(type) {
	case []interface{}:
		result := make([]bool, 0, len(v))

		for _, elem := range v {
			switch b := elem.(type) {
			case nil:
				continue
			case bool:
				result = append(result, b)
			default:
				return fmt.Errorf("unsupported element for BoolArray: %T", elem)
			}
		}

		*a = result
		return nil
	case []bool:
		*a = v
		return nil
	default:
		return fmt.Errorf("unsupported type for BoolArray: %T", src)
	}
}

type AppProducts []models.AppProduct

func (n *AppProducts) Scan(value interface{}) error {
	if value == nil {
		*n = nil
		return nil
	}
	slice, ok := value.([]interface{})
	if !ok {
		return fmt.Errorf("NICs.Scan: expected []interface{}, got %T", value)
	}
	result := make([]models.AppProduct, 0, len(slice))
	for _, item := range slice {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		p := models.AppProduct{
			Key:         m["key"].(int32),
			ClassId:     toString(m["classId"]),
			InstanceId:  toString(m["instanceId"]),
			Name:        toString(m["name"]),
			Vendor:      toString(m["vendor"]),
			Version:     toString(m["version"]),
			FullVersion: toString(m["fullVersion"]),
			VendorUrl:   toString(m["vendorUrl"]),
			ProductUrl:  toString(m["productUrl"]),
			AppUrl:      toString(m["appUrl"]),
		}
		result = append(result, p)
	}
	*n = result
	return nil
}

func (n AppProducts) Value() (driver.Value, error) {
	return n, nil
}

type metadataMap map[string][]string

func (m *metadataMap) Scan(src any) error {
	var entries duckdb.OrderedMap
	err := entries.Scan(src)
	if err != nil {
		return err
	}

	keys, values := entries.Keys(), entries.Values()
	result := make(metadataMap, len(keys))
	for i, key := range keys {
		name, ok := key.(string)
		if !ok {
			return fmt.Errorf("expected metadata key to be string, got %T", key)
		}

		var tags StringArray
		err = tags.Scan(values[i])
		if err != nil {
			return fmt.Errorf("scanning metadata values for %q: %w", name, err)
		}
		result[name] = tags
	}

	*m = result
	return nil
}

func toString(v interface{}) string {
	if v == nil {
		return ""
	}

	if s, ok := v.(string); ok {
		return s
	}

	return fmt.Sprintf("%v", v)
}

// toInt64 converts a numeric value reported by the driver into an int64. The
// width depends on the column type, so every integer width is accepted.
func toInt64(v any) (int64, error) {
	switch n := v.(type) {
	case int8:
		return int64(n), nil
	case int16:
		return int64(n), nil
	case int32:
		return int64(n), nil
	case int64:
		return n, nil
	case uint8:
		return int64(n), nil
	case uint16:
		return int64(n), nil
	case uint32:
		return int64(n), nil
	case uint64:
		return int64(n), nil
	}

	return 0, fmt.Errorf("expected an integer, got %T", v)
}

// applianceResultConditions scans the packed condition list of one (vm, rule)
// pair.
type applianceResultConditions []models.ConditionResult

func (c *applianceResultConditions) Scan(src any) error {
	if src == nil {
		*c = nil
		return nil
	}

	rows, ok := src.([]any)
	if !ok {
		return fmt.Errorf("scanning appliance result conditions: expected []any, got %T", src)
	}

	scanned := make(applianceResultConditions, 0, len(rows))

	for _, row := range rows {
		fields, ok := row.(map[string]any)
		if !ok {
			return fmt.Errorf("scanning appliance result condition: expected a struct, got %T", row)
		}

		name := toString(fields[resultsColConditionName])

		status, err := toInt64(fields[resultsColConditionResult])
		if err != nil {
			return fmt.Errorf("scanning appliance result condition %q status: %w", name, err)
		}

		condition := models.ConditionResult{
			Name:        name,
			Description: toString(fields[resultsColConditionDescription]),
			Status:      models.StatusType(status),
		}

		tier, err := toInt64(fields[resultsColConditionTier])
		if err != nil {
			return fmt.Errorf("scanning appliance result condition %q tier: %w", name, err)
		}

		condition.Tier = int(tier)

		value := toString(fields[resultsColVMValue])
		if value != "" {
			err := json.Unmarshal([]byte(value), &condition.VMValue)
			if err != nil {
				return fmt.Errorf("decoding appliance result condition %q vm value: %w", name, err)
			}
		}

		scanned = append(scanned, condition)
	}

	*c = scanned
	return nil
}

// ApplianceAggregate is one appliance as the snapshot groups it: a rule with the
// VMs it covers. Confidence is the best one among those VMs.
type ApplianceAggregate struct {
	RuleID     int64
	Name       string
	Vendor     string
	Category   string
	OsvVerdict models.OsvVerdict
	Confidence models.ConfidenceLevel
	VMCount    int
	VMs        []ApplianceVM
}

// ApplianceVM is a virtual machine behind an appliance.
type ApplianceVM struct {
	VMID       string
	VMName     string
	Confidence models.ConfidenceLevel
}
