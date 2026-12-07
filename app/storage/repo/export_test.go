// SPDX-FileCopyrightText: Copyright (c) 2016-2026, CloudZero, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package repo

// NewInMemoryResourceRepositoryWithDSN lets tests isolate their database from the DSN that every
// other test in the package keeps alive.
var NewInMemoryResourceRepositoryWithDSN = newInMemoryResourceRepositoryWithDSN
