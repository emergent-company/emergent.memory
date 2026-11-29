package schemaregistry

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestIsDuplicateTypeName pins the mapping that keeps a name collision a 409.
// The create path's pre-check is a read followed by an insert, so two requests
// (or one the caller raced) can both pass it; the insert then fails on the
// case-insensitive uniqueness index, and reporting that as a generic database
// error would surface a user's duplicate name as HTTP 500.
func TestIsDuplicateTypeName(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "the project type-name index",
			err:  &pgconn.PgError{Code: "23505", ConstraintName: "uq_object_schema_registry_project_type_lower"},
			want: true,
		},
		{
			name: "another unique violation is not a name collision",
			err:  &pgconn.PgError{Code: "23505", ConstraintName: "project_object_schema_registry_pkey"},
			want: false,
		},
		{
			name: "a different constraint class is not a name collision",
			err:  &pgconn.PgError{Code: "23503", ConstraintName: "uq_object_schema_registry_project_type_lower"},
			want: false,
		},
		{
			name: "a wrapped non-SQL error is not a name collision",
			err:  fmt.Errorf("context: %w", errors.New("boom")),
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isDuplicateTypeName(tt.err); got != tt.want {
				t.Errorf("isDuplicateTypeName(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
