// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package helpers_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"gotest.tools/assert"
	pgclass "namespacelabs.dev/foundation/library/database/postgres"
	"namespacelabs.dev/foundation/library/oss/postgres"
	"namespacelabs.dev/foundation/library/oss/postgres/prepare/database/helpers"
	"namespacelabs.dev/foundation/schema"
	universepg "namespacelabs.dev/foundation/universe/db/postgres"
)

func TestCreateMissingIndexes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	testcontainers.SkipIfProviderIsNotHealthy(t)
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:17",
			ExposedPorts: []string{"5432/tcp"},
			Env: map[string]string{
				"POSTGRES_USER":     "test",
				"POSTGRES_PASSWORD": "test",
				"POSTGRES_DB":       "test",
			},
			WaitingFor: wait.ForAll(wait.ForListeningPort("5432/tcp"), wait.ForLog("database system is ready to accept connections").WithOccurrence(2)),
		},
		Started: true,
	})
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, container.Terminate(context.Background())) })
	host, err := container.Host(ctx)
	assert.NilError(t, err)
	port, err := container.MappedPort(ctx, "5432/tcp")
	assert.NilError(t, err)
	db, err := universepg.NewDatabaseFromConnectionUri(ctx, nil, fmt.Sprintf("postgres://test:test@%s:%s/test?sslmode=disable", host, port.Port()), nil, "index-policy-test")
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, db.Close()) })

	_, err = db.Exec(ctx, "CREATE TABLE items(tenant text, id bigint)")
	assert.NilError(t, err)
	for _, tc := range []struct {
		helper string
		unique bool
		create string
	}{
		{helper: "fn_ensure_index", create: "CREATE INDEX CONCURRENTLY"},
		{helper: "fn_ensure_unique_index", unique: true, create: "CREATE UNIQUE INDEX CONCURRENTLY"},
	} {
		t.Run(tc.helper, func(t *testing.T) {
			intent := &postgres.DatabaseIntent{
				ProvisionHelperFunctions: true,
				Schema: []*schema.FileContents{
					{Path: "index.sql", Contents: []byte(fmt.Sprintf("SELECT %s('ItemsTenant', 'items', '(tenant, id DESC)')", tc.helper))},
				},
			}
			assert.ErrorContains(t, helpers.ApplyWithHelpers(ctx, intent, db), "Missing index")
			intent.CreateMissingIndexes = true
			assert.NilError(t, helpers.ApplyWithHelpers(ctx, intent, db))
			var unique bool
			assert.NilError(t, db.QueryRow(ctx, "SELECT indisunique FROM pg_index WHERE indexrelid = 'itemstenant'::regclass").Scan(&unique))
			assert.Equal(t, unique, tc.unique)
			assert.NilError(t, helpers.ApplyWithHelpers(ctx, intent, db))

			intent.CreateMissingIndexes = false
			assert.NilError(t, helpers.ApplyWithHelpers(ctx, intent, db))
			_, err = db.Exec(ctx, "DROP INDEX itemstenant")
			assert.NilError(t, err)
			intent.Schema = append(intent.Schema, &schema.FileContents{
				Path: "after.sql", Contents: []byte("CREATE TABLE after_index(id bigint)"),
			})
			err = helpers.ApplyWithHelpers(ctx, intent, db)
			var pgerr *pgconn.PgError
			assert.Assert(t, errors.As(err, &pgerr), "expected a PostgreSQL error, got %v", err)
			assert.Equal(t, pgerr.Code, "P0001")
			assert.ErrorContains(t, err, "ItemsTenant")
			assert.ErrorContains(t, err, "items")
			var exists bool
			assert.NilError(t, db.QueryRow(ctx, "SELECT to_regclass('itemstenant') IS NOT NULL OR to_regclass('after_index') IS NOT NULL").Scan(&exists))
			assert.Assert(t, !exists, "the failed apply must create neither the index nor the later table")

			_, err = db.Exec(ctx, tc.create+" ItemsTenant ON items(tenant, id DESC)")
			assert.NilError(t, err)
			assert.NilError(t, helpers.ApplyWithHelpers(ctx, intent, db))
			assert.NilError(t, db.QueryRow(ctx, "SELECT to_regclass('after_index') IS NOT NULL").Scan(&exists))
			assert.Assert(t, exists)
			_, err = db.Exec(ctx, "DROP INDEX itemstenant; DROP TABLE after_index")
			assert.NilError(t, err)
		})
	}
}

func TestEnsureDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	testcontainers.SkipIfProviderIsNotHealthy(t)
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:17.7-bookworm@sha256:86e0b703649d7a792bd9243ee28afc9d8f7c6b2b5638077c9d6882d4d472bbfd",
			ExposedPorts: []string{"5432/tcp"},
			Env: map[string]string{
				"POSTGRES_PASSWORD": "test",
			},
			WaitingFor: wait.ForAll(wait.ForListeningPort("5432/tcp"), wait.ForLog("database system is ready to accept connections").WithOccurrence(2)),
		},
		Started: true,
	})
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, container.Terminate(context.Background())) })
	host, err := container.Host(ctx)
	assert.NilError(t, err)
	port, err := container.MappedPort(ctx, "5432/tcp")
	assert.NilError(t, err)
	cluster := &pgclass.ClusterInstance{
		Address:  fmt.Sprintf("%s:%s", host, port.Port()),
		User:     "postgres",
		Password: "test",
		SslMode:  "disable",
	}
	observer, err := pgx.Connect(ctx, postgres.ConnectionUri(cluster, "postgres"))
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, observer.Close(context.Background())) })

	exists, err := helpers.EnsureDatabase(ctx, cluster, "provisioned", "")
	assert.NilError(t, err)
	assert.Assert(t, !exists)
	exists, err = helpers.EnsureDatabase(ctx, cluster, "provisioned", "")
	assert.NilError(t, err)
	assert.Assert(t, exists)

	_, err = observer.Exec(ctx, "CREATE SCHEMA delayed")
	assert.NilError(t, err)
	for _, fault := range []string{"disconnect", "query cancellation", "caller cancellation"} {
		t.Run(fault, func(t *testing.T) {
			// Delay row delivery after statement preparation, when pgx reports failures through Rows.Err.
			_, err := observer.Exec(ctx, `CREATE VIEW delayed.pg_database AS
				SELECT datname FROM pg_catalog.pg_database CROSS JOIN pg_sleep(30);
				ALTER DATABASE postgres SET search_path = delayed, pg_catalog`)
			assert.NilError(t, err)

			operationCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			type result struct {
				exists bool
				err    error
			}
			finished := make(chan result, 1)
			go func() {
				exists, err := helpers.EnsureDatabase(operationCtx, cluster, "provisioned", "")
				finished <- result{exists, err}
			}()

			var pid int32
			for pid == 0 {
				assert.NilError(t, operationCtx.Err(), "existence check did not start")
				assert.NilError(t, observer.QueryRow(ctx, `SELECT COALESCE((
					SELECT pid FROM pg_stat_activity
					WHERE wait_event = 'PgSleep' AND query LIKE '%pg_database%'
					LIMIT 1), 0)`).Scan(&pid))
				if pid == 0 {
					time.Sleep(10 * time.Millisecond)
				}
			}
			if fault == "caller cancellation" {
				cancel()
			} else {
				var signaled bool
				if fault == "disconnect" {
					assert.NilError(t, observer.QueryRow(ctx, "SELECT pg_terminate_backend($1)", pid).Scan(&signaled))
				} else {
					assert.NilError(t, observer.QueryRow(ctx, "SELECT pg_cancel_backend($1)", pid).Scan(&signaled))
				}
				assert.Assert(t, signaled)
			}
			_, err = observer.Exec(ctx, "DROP VIEW delayed.pg_database; ALTER DATABASE postgres RESET search_path")
			assert.NilError(t, err)

			got := <-finished
			switch fault {
			case "disconnect":
				assert.NilError(t, got.err)
				assert.Assert(t, got.exists)
			case "query cancellation":
				var pgerr *pgconn.PgError
				assert.Assert(t, errors.As(got.err, &pgerr), "expected PostgreSQL error, got %v", got.err)
				assert.Equal(t, pgerr.Code, "57014")
				assert.ErrorContains(t, got.err, "failed to check for database")
			case "caller cancellation":
				assert.Assert(t, errors.Is(got.err, context.Canceled), "expected cancellation, got %v", got.err)
			}
		})
	}

	_, err = helpers.EnsureDatabase(ctx, cluster, "invalid_options", "WITH invalid_option = true")
	var pgerr *pgconn.PgError
	assert.Assert(t, errors.As(err, &pgerr), "expected PostgreSQL error, got %v", err)
	assert.Equal(t, pgerr.Code, "42601")
}
