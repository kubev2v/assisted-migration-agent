package migrations

import (
	"errors"
	"fmt"
	"path/filepath"
)

// CheckAgainstBase rejects a newly added up migration if the base branch
// already uses its version. Registry validation checks numbering within one
// branch; this check catches collisions with the target branch.
func CheckAgainstBase(kind SchemaKind, added, base []string) error {
	baseVersions := make(map[int]string, len(base))

	for _, path := range base {
		name := filepath.Base(path)
		version, _, err := parseMigrationName(name)
		if err != nil {
			return fmt.Errorf("%s base: %w", kind, err)
		}
		baseVersions[version] = name
	}

	var violations []error
	for _, path := range added {
		name := filepath.Base(path)
		version, _, err := parseMigrationName(name)
		if err != nil {
			violations = append(violations, fmt.Errorf("%s candidate: %w", kind, err))
			continue
		}

		if owner, exists := baseVersions[version]; exists {
			violations = append(violations, fmt.Errorf("%s migration %s reuses version %03d, already owned by %s on the base branch", kind, name, version, owner))
		}
	}

	return errors.Join(violations...)
}
