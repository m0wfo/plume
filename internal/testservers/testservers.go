// Package testservers gives tests a real database and object store. The script
// scripts/integration starts them and says where they are.
//
// Everything reads the environment while a test runs. If that happened before the
// tests start, Go would reuse old results after the environment changes.
package testservers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/m0wfo/plume/internal/store"
	"github.com/m0wfo/plume/internal/store/memory"
	"github.com/m0wfo/plume/internal/store/mongodb"
	"github.com/m0wfo/plume/internal/store/s3"
)

const (
	databaseVariable = "PLUME_TEST_DATABASE_URI"
	bucketVariable   = "PLUME_TEST_S3_BUCKET"
	endpointVariable = "PLUME_TEST_S3_ENDPOINT"
	// requiredVariable makes tests fail instead of skip if something is missing.
	requiredVariable = "PLUME_TEST_REQUIRE_ALL"
)

// Each runs a test in memory, and also on the servers.
func Each(t *testing.T, test func(t *testing.T, backend store.Backend)) {
	t.Parallel()
	t.Run("memory", func(t *testing.T) { test(t, memory.New()) })
	t.Run("servers", func(t *testing.T) { test(t, Connect(t, DatabaseURI(t), Prefix(t, DatabaseURI(t)))) })
}

// Missing skips a test that lacks something, or fails it in the integration suite.
func Missing(t *testing.T, what string) {
	t.Helper()
	if os.Getenv(requiredVariable) != "" {
		t.Fatalf("%s is missing", what)
	}
	t.Skipf("%s is missing: use scripts/integration", what)
}

// Variable returns an environment variable that the test can't do without.
func Variable(t *testing.T, name string) string {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		Missing(t, name)
	}
	return value
}

// DatabaseURI returns where the database is.
func DatabaseURI(t *testing.T) string {
	t.Helper()
	return Variable(t, databaseVariable)
}

// Bucket returns where the object store is.
func Bucket(t *testing.T) (name, endpoint string) {
	t.Helper()
	return Variable(t, bucketVariable), Variable(t, endpointVariable)
}

// Prefix returns a prefix for the names of one test's databases, and deletes them
// when the test ends.
func Prefix(t *testing.T, databaseURI string) string {
	t.Helper()
	prefix := fmt.Sprintf("plumetest%d", time.Now().UnixNano())
	t.Cleanup(func() {
		ctx := context.Background()
		client, err := mongo.Connect(options.Client().ApplyURI(databaseURI))
		if err != nil {
			t.Error(err)
			return
		}
		defer client.Disconnect(ctx)
		names, err := client.ListDatabaseNames(ctx, bson.D{})
		for _, name := range names {
			if name == prefix || strings.HasPrefix(name, prefix+"_") {
				err = errors.Join(err, client.Database(name).Drop(ctx))
			}
		}
		if err != nil {
			t.Error("can't delete the databases:", err)
		}
	})
	return prefix
}

// Connect connects to the servers until the test ends.
func Connect(t *testing.T, databaseURI, prefix string) store.Backend {
	t.Helper()
	Bucket(t)
	backend, stop, err := Dial(t.Context(), databaseURI, prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return backend
}

// Dial is Connect for a process that a test started. Call the function when done.
func Dial(ctx context.Context, databaseURI, prefix string) (store.Backend, func(), error) {
	bucket, err := s3.Open(ctx, os.Getenv(bucketVariable), os.Getenv(endpointVariable))
	if err != nil {
		return store.Backend{}, nil, err
	}
	db, err := mongodb.Connect(ctx, databaseURI, prefix)
	if err != nil {
		return store.Backend{}, nil, err
	}
	backend := store.Backend{Directory: db.Directory(), Meta: db.Meta(), Blobs: bucket}
	return backend, func() { db.Close(context.Background()) }, nil
}
