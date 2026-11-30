package archive

import (
	"context"
	"testing"

	"foldport/internal/storagecfg"
)

func TestSQLiteOptionsStayWithStorageGroup(t *testing.T) {
	ctx := context.Background()
	groups, err := OpenGroups(t.TempDir(), []string{"work", "scratch"}, map[string]storagecfg.SQLite{
		"scratch": {Synchronous: "NORMAL", CacheKiB: 4096},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := groups.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, want := range []struct {
		group string
		sync  int
		cache int
	}{
		{"work", 2, 0},
		{"scratch", 1, -4096},
	} {
		t.Run(want.group, func(t *testing.T) {
			store, ok := groups.Store(want.group)
			if !ok {
				t.Fatal("storage group missing")
			}
			// Hold connections simultaneously to check both the schema initializer
			// and connections opened later by database/sql.
			for range 2 {
				conn, err := store.db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				var mode string
				var sync, cache int
				if err := conn.QueryRowContext(ctx, "SELECT journal_mode, synchronous, cache_size FROM pragma_journal_mode(), pragma_synchronous(), pragma_cache_size()").Scan(&mode, &sync, &cache); err != nil {
					t.Fatal(err)
				}
				if mode != "wal" || sync != want.sync || (want.cache != 0 && cache != want.cache) || (want.cache == 0 && cache == -4096) {
					t.Fatalf("journal mode=%s, synchronous=%d, cache_size=%d", mode, sync, cache)
				}
			}
		})
	}
}
