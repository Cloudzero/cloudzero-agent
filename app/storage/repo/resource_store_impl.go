// SPDX-FileCopyrightText: Copyright (c) 2016-2026, CloudZero, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

// Package repo provides concrete repository implementations for CloudZero Agent resource metadata storage.
// This package implements the Secondary Adapter layer in the hexagonal architecture, providing
// persistent storage for Kubernetes resource metadata essential for cost allocation and billing operations.
//
// The repository implementations bridge the gap between domain services and database storage,
// handling the persistence of resource metadata collected during webhook admission processing
// and enabling cost allocation analysis across the CloudZero platform.
//
// Key responsibilities:
//   - Resource metadata persistence: Store Kubernetes resource cost allocation information
//   - CRUD operations: Complete Create, Read, Update, Delete operations for resource data
//   - Query support: Flexible querying capabilities for resource discovery and analysis
//   - Transaction management: Atomic operations for data consistency during complex workflows
//   - Error handling: Comprehensive error translation and operational monitoring
//
// Architecture:
//   - resourceRepoImpl: Concrete implementation of ResourceStore interface
//   - In-memory repositories: SQLite-based storage for testing and lightweight deployments
//   - Metrics integration: Prometheus monitoring for storage operation tracking
//   - Database abstraction: GORM-based implementation supporting multiple database backends
//
// The repository layer is essential for CloudZero Agent cost allocation functionality,
// persisting resource metadata that enables billing attribution and cost optimization
// analysis across Kubernetes deployments.
//
// Integration points:
//   - Webhook handlers: Store resource metadata during admission processing
//   - Cost allocation services: Query resource data for billing calculations
//   - Monitoring systems: Track resource metadata volume and storage health
//   - Configuration management: Support dynamic policy updates and resource classification
package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/cloudzero/cloudzero-agent/app/storage/core"
	"github.com/cloudzero/cloudzero-agent/app/storage/sqlite"
	"github.com/cloudzero/cloudzero-agent/app/types"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

var (
	// remoteWriteStatsOnce ensures that Prometheus metrics are registered only once during initialization.
	// This sync.Once prevents duplicate metric registration errors when repository instances
	// are created multiple times during application startup, testing, or service restarts.
	//
	// Thread-safe initialization is critical for proper Prometheus metrics collection
	// in environments where multiple repository instances may be created concurrently.
	remoteWriteStatsOnce sync.Once

	// StorageWriteFailures tracks repository operation failures across all resource types and operations.
	// This Prometheus counter vector enables operational monitoring of storage layer health
	// and provides detailed failure analysis for troubleshooting and capacity planning.
	//
	// Labels provide comprehensive failure analysis:
	//   - "resource_type": Kubernetes resource type ID for failure categorization
	//   - "namespace": Resource namespace for scope-based analysis
	//   - "resource_name": Specific resource name for detailed troubleshooting
	//   - "action": Operation type (create, update, delete) for failure pattern analysis
	//
	// Operational use cases:
	//   - Alerting: Trigger alerts when failure rates exceed acceptable thresholds
	//   - Troubleshooting: Identify specific resources or operations causing storage issues
	//   - Capacity planning: Monitor storage load and failure patterns over time
	//   - Cost allocation impact: Track storage failures that may affect billing accuracy
	//
	// Example queries:
	//   - Total failure rate: rate(storage_write_failure_total[5m])
	//   - Failures by namespace: sum by (namespace) (storage_write_failure_total)
	//   - Create operation failures: storage_write_failure_total{action="create"}
	StorageWriteFailures = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "storage_write_failure_total",
			Help: "Total number of storage write failures.",
		},
		[]string{"resource_type", "namespace", "resource_name", "action"},
	)
)

// createDBErrorEvent returns a logger event with the appropriate level based on the error type.
// Fatal errors (like missing tables) will cause the application to exit.
func createDBErrorEvent(logger *zerolog.Logger, translatedErr error) *zerolog.Event {
	if errors.Is(translatedErr, types.ErrTableMissing) {
		return logger.Fatal() //nolint:zerologlint // Caller will dispatch the event
	}
	return logger.Warn() //nolint:zerologlint // Caller will dispatch the event
}

// NewInMemoryResourceRepository creates a new in-memory resource repository.
func NewInMemoryResourceRepository(clock types.TimeProvider) (types.ResourceStore, error) {
	return newInMemoryResourceRepositoryWithDSN(clock, sqlite.MemorySharedCached)
}

func newInMemoryResourceRepositoryWithDSN(clock types.TimeProvider, dsn string) (types.ResourceStore, error) {
	remoteWriteStatsOnce.Do(func() {
		prometheus.MustRegister(
			StorageWriteFailures,
		)
	})

	db, err := sqlite.NewSQLiteDriver(dsn)
	if err != nil {
		return nil, core.TranslateError(err)
	}

	sqlDB, err := db.DB()
	if err != nil {
		return nil, core.TranslateError(err)
	}
	// Special configuration needed for in-memory, concurrent access, and shared cache
	// REFS:
	// https://github.com/mattn/go-sqlite3/issues/204
	// https://gorm.io/docs/connecting_to_the_database.html#Connection-Pool
	//
	// SQLite deletes a shared-cache in-memory database when its last connection closes, so the
	// database lives only as long as this pool's single connection. database/sql discards a
	// connection when a transaction's context is cancelled unless the driver implements
	// driver.SessionResetter and driver.Validator; go-sqlite3 does from v1.14.55. Before that, every
	// admission request the apiserver abandoned wiped the resource_tags table (CP-51867).
	// TestResourceRepoImpl_CancelledTxKeepsDatabase guards this.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	// 5000 milliseconds
	if _, err := sqlDB.Exec("PRAGMA busy_timeout = 5000;"); err != nil {
		return nil, core.TranslateError(err)
	}

	return NewResourceRepository(clock, db)
}

// NewResourceRepository creates a new resource repository with the given clock and database connection.
func NewResourceRepository(clock types.TimeProvider, db *gorm.DB) (types.ResourceStore, error) {
	if err := db.AutoMigrate(&types.ResourceTags{}); err != nil {
		return nil, core.TranslateError(err)
	}

	return &resourceRepoImpl{
		clock: clock,
		BaseRepoImpl: core.NewBaseRepoImpl(
			db, &resourceRepoImpl{},
		),
	}, nil
}

// resourceRepoImpl is the concrete implementation of the ResourceRepository interface.
type resourceRepoImpl struct {
	core.BaseRepoImpl
	clock types.TimeProvider
}

// countWriteFailure increments StorageWriteFailures. Cluster-scoped records have a nil Namespace,
// which is reported as an empty label.
func countWriteFailure(action string, it *types.ResourceTags) {
	namespace := ""
	if it.Namespace != nil {
		namespace = *it.Namespace
	}
	StorageWriteFailures.With(prometheus.Labels{
		"action":        action,
		"resource_type": fmt.Sprintf("%d", it.Type),
		"namespace":     namespace,
		"resource_name": it.Name,
	}).Inc()
}

// Create inserts a new resource tag instance with the ID and RecordCreated fields set.
func (r *resourceRepoImpl) Create(ctx context.Context, it *types.ResourceTags) error {
	it.ID = core.NewID()
	ct := r.clock.GetCurrentTime()
	it.RecordCreated, it.RecordUpdated = ct, ct

	err := r.DB(ctx).
		Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "type"}, {Name: "name"}, {Name: "namespace"}},
			DoNothing: true,
		}).Create(it).Error
	if err != nil {
		translatedErr := core.TranslateError(err)

		// Create log entry with appropriate level
		createDBErrorEvent(log.Ctx(ctx), translatedErr).Msg("storage write create failure")

		countWriteFailure("create", it)
		return translatedErr
	}
	return nil
}

// Delete removes a resource tag instance by its ID.
func (r *resourceRepoImpl) Delete(ctx context.Context, id string) error {
	if err := r.DB(ctx).Delete(&types.ResourceTags{}, "id = ?", id).Error; err != nil {
		return core.TranslateError(err)
	}
	return nil
}

// Get retrieves a resource tag instance by its ID.
func (r *resourceRepoImpl) Get(ctx context.Context, id string) (*types.ResourceTags, error) {
	it := &types.ResourceTags{}
	if err := r.DB(ctx).First(it, "id = ?", id).Error; err != nil {
		return nil, core.TranslateError(err)
	}
	return it, nil
}

// Update modifies an existing resource tag instance.
func (r *resourceRepoImpl) Update(ctx context.Context, it *types.ResourceTags) error {
	if it.ID == "" {
		return types.ErrMissingKey
	}
	it.RecordUpdated = r.clock.GetCurrentTime()

	// Serialize MetricLabels
	var metricLabelsJSON []byte
	if it.MetricLabels != nil {
		var err error
		metricLabelsJSON, err = json.Marshal(it.MetricLabels)
		if err != nil {
			return fmt.Errorf("failed to serialize MetricLabels: %w", err)
		}
	}

	// Serialize Labels
	var labelsJSON []byte
	if it.Labels != nil {
		var err error
		labelsJSON, err = json.Marshal(it.Labels)
		if err != nil {
			return fmt.Errorf("failed to serialize Labels: %w", err)
		}
	}

	// Serialize Annotations
	var annotationsJSON []byte
	if it.Annotations != nil {
		var err error
		annotationsJSON, err = json.Marshal(it.Annotations)
		if err != nil {
			return fmt.Errorf("failed to serialize Annotations: %w", err)
		}
	}

	// Prepare the updates map with serialized JSON
	updates := map[string]interface{}{
		"metric_labels":  string(metricLabelsJSON),
		"labels":         string(labelsJSON),
		"annotations":    string(annotationsJSON),
		"sent_at":        it.SentAt,
		"record_updated": it.RecordUpdated,
	}

	// Perform the update
	if err := r.DB(ctx).Model(it).
		Where("id = ?", it.ID).
		Updates(updates).Error; err != nil {
		translatedErr := core.TranslateError(err)

		// Create log entry with appropriate level
		createDBErrorEvent(log.Ctx(ctx), translatedErr).Msg("storage write update failure")

		countWriteFailure("update", it)
		return translatedErr
	}
	return nil
}

// FindFirstBy returns the first record that matches the provided conditions.
func (r *resourceRepoImpl) FindFirstBy(ctx context.Context, conds ...interface{}) (*types.ResourceTags, error) {
	it := &types.ResourceTags{}
	if err := r.DB(ctx).First(it, conds...).Error; err != nil {
		return nil, core.TranslateError(err)
	}
	return it, nil
}

// FindAllBy returns all records that match the provided conditions.
func (r *resourceRepoImpl) FindAllBy(ctx context.Context, conds ...interface{}) ([]*types.ResourceTags, error) {
	it := []*types.ResourceTags{}
	if err := r.DB(ctx).Find(&it, conds...).Error; err != nil {
		return nil, core.TranslateError(err)
	}
	return it, nil
}
