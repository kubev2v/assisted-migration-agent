package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckAgainstBase(t *testing.T) {
	for _, tc := range []struct {
		name        string
		kind        SchemaKind
		added       []string
		base        []string
		errContains []string
	}{
		{
			name: "no new migrations passes",
			kind: MainSchema,
			base: []string{"001_initial.sql", "002_appliance_rules.sql"},
		},
		{
			name:  "next version passes",
			kind:  MainSchema,
			added: []string{"003_add_tags.sql"},
			base:  []string{"001_initial.sql", "002_appliance_rules.sql"},
		},
		{
			name:  "reused version fails",
			kind:  MainSchema,
			added: []string{"002_add_tags.sql"},
			base:  []string{"001_initial.sql", "002_appliance_rules.sql"},
			errContains: []string{
				"002_add_tags.sql reuses version 002, already owned by 002_appliance_rules.sql",
			},
		},
		{
			name:  "gap above latest base version passes this check",
			kind:  MainSchema,
			added: []string{"004_add_tags.sql"},
			base:  []string{"001_initial.sql"},
		},
		{
			name:  "first migration passes with empty base",
			kind:  CollectionSchema,
			added: []string{"001_initial.sql"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckAgainstBase(tc.kind, tc.added, tc.base)

			if len(tc.errContains) == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, substr := range tc.errContains {
				require.ErrorContains(t, err, substr)
			}
		})
	}
}
