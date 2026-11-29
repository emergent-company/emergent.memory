package schemaregistry_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
)

// newRegistryRepository builds a registry repository over the shipped catalogue,
// which is what the fx container provides in production.
func newRegistryRepository(t *testing.T, db bun.IDB) *schemaregistry.Repository {
	t.Helper()
	return schemaregistry.NewRepository(db, shippedCatalogue(t))
}

// shippedCatalogue is the embedded vocabulary the fx container provides.
func shippedCatalogue(t *testing.T) schemaregistry.Catalogue {
	t.Helper()
	catalogue, err := schemaregistry.NewShippedCatalogue()
	require.NoError(t, err)
	return catalogue
}
