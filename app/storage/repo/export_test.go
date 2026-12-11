// SPDX-FileCopyrightText: Copyright (c) 2016-2026, CloudZero, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package repo

import (
	"context"

	"github.com/cloudzero/cloudzero-agent/app/types"
)

// NewInMemoryResourceRepositoryWithDSN lets tests isolate their database from the DSN that every
// other test in the package keeps alive.
var NewInMemoryResourceRepositoryWithDSN = newInMemoryResourceRepositoryWithDSN

// OpenPoolConnections reports how many connections the store's main pool has open, which tests
// use to see when database/sql has discarded a cancelled transaction's connection.
func OpenPoolConnections(store types.ResourceStore) int {
	sqlDB, err := store.(*resourceRepoImpl).DB(context.Background()).DB()
	if err != nil {
		panic(err)
	}
	return sqlDB.Stats().OpenConnections
}
