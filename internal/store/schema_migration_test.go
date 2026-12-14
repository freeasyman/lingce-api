package store

import (
	"testing"
)

func TestLoadEmbeddedSchemaMigrations(t *testing.T) {
	t.Parallel()

	migrations, err := loadEmbeddedSchemaMigrations("")
	if err != nil {
		t.Fatalf("load embedded schema migrations: %v", err)
	}
	if len(migrations) == 0 {
		t.Fatalf("expected embedded migrations")
	}

	prev := ""
	seen := map[string]struct{}{}
	for i, migration := range migrations {
		if migration.Version == "" {
			t.Fatalf("migration %d has empty version", i)
		}
		if migration.Name == "" {
			t.Fatalf("migration %s has empty name", migration.Version)
		}
		if migration.Path == "" {
			t.Fatalf("migration %s has empty path", migration.Version)
		}
		if migration.SQL == "" {
			t.Fatalf("migration %s has empty SQL", migration.Version)
		}
		if migration.Checksum == "" {
			t.Fatalf("migration %s has empty checksum", migration.Version)
		}
		if prev != "" && migration.Version < prev {
			t.Fatalf("migrations not sorted: %s before %s", prev, migration.Version)
		}
		if _, ok := seen[migration.Version]; ok {
			t.Fatalf("duplicate migration version %s", migration.Version)
		}
		seen[migration.Version] = struct{}{}
		prev = migration.Version
	}

	if _, ok := seen["20260807_001"]; !ok {
		t.Fatalf("expected baseline migration 20260807_001")
	}
}

func TestMigrationUpSQLExcludesDownSections(t *testing.T) {
	t.Parallel()

	sql := "-- +goose Up\nCREATE TABLE example (id BIGINT);\n-- +goose Down\nDROP TABLE example;"
	if got := migrationUpSQL(sql); got != "CREATE TABLE example (id BIGINT);" {
		t.Fatalf("unexpected up migration SQL: %q", got)
	}

	withoutMarkers := "SELECT 1;"
	if got := migrationUpSQL(withoutMarkers); got != withoutMarkers {
		t.Fatalf("migration without goose markers changed: %q", got)
	}
}

func TestFilterSchemaMigrationsAfterBaseline(t *testing.T) {
	t.Parallel()
	migrations := []schemaMigration{
		{Version: "20260820_004"},
		{Version: "20261113_016"},
		{Version: "20261211_005"},
		{Version: "20261213_008"},
	}
	got := filterSchemaMigrationsAfter(migrations, "20261113_016")
	if len(got) != 2 || got[0].Version != "20261211_005" || got[1].Version != "20261213_008" {
		t.Fatalf("unexpected tail after baseline: %#v", got)
	}
	if all := filterSchemaMigrationsAfter(migrations, ""); len(all) != len(migrations) {
		t.Fatalf("empty baseline should keep all migrations, got %d", len(all))
	}
}

func TestFilterSchemaMigrationsForVersions(t *testing.T) {
	t.Parallel()
	migrations := []schemaMigration{
		{Version: "20261123_004"},
		{Version: "20261211_005"},
		{Version: "20261213_008"},
	}
	got, err := filterSchemaMigrationsForVersions(migrations, "20261213_008, 20261211_005")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Version != "20261211_005" || got[1].Version != "20261213_008" {
		t.Fatalf("unexpected allowlist result: %#v", got)
	}
	if _, err := filterSchemaMigrationsForVersions(migrations, "20990101_001"); err == nil {
		t.Fatal("unknown version was accepted")
	}
}
