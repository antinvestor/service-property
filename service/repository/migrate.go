package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/antinvestor/service-property/service/models"
	"github.com/pitabwire/frame/v3/datastore"
)

// Migrate applies the SQL migrations under migrationPath and AutoMigrates the
// gorm models on the migration pool, falling back to the default pool.
//
// Models are passed as pointers: tenancy enrollment looks for the
// pointer-receiver tenancy.Tenanted interface, so value models would silently
// skip row-level security policy installation.
func Migrate(ctx context.Context, dbManager datastore.Manager, migrationPath string) error {
	migrationPool := dbManager.GetPool(ctx, datastore.DefaultMigrationPoolName)
	if migrationPool == nil {
		migrationPool = dbManager.GetPool(ctx, datastore.DefaultPoolName)
	}
	if migrationPool == nil {
		return errors.New("migrate: datastore pool is not initialised")
	}

	if err := dbManager.Migrate(ctx, migrationPool, migrationPath,
		&models.PropertyType{}, &models.Locality{}, &models.PropertyState{},
		&models.Property{}, &models.Subscription{}); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	return nil
}
