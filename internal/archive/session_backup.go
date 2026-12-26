package archive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"foldport/internal/promptstats"
)

const sessionBackupID = 0x46504231
const sessionBackupVersion = 1
const backupManifest = `CREATE TABLE backup_manifest (session, storage_group, profile)`

var ErrInvalidBackup = errors.New("invalid Foldport session backup")
var ErrBackupConflict = errors.New("session already contains different data")

type SessionBackup struct {
	Session   string
	Group     string
	Profile   string
	Exclusive bool
}

type backupTable struct {
	name, columns string
	metrics       bool
	optional      bool
	ordered       bool
	extension     bool // omitted from portable backups with no rows for this session
}

// Keep the portable format independent of physical IDs, FTS tables and triggers.
// The two rowid scans preserve the order used by archive and Jev search.
var backupTables = [...]backupTable{
	{name: "archive_entries", columns: "session, ref, kind, body, expires", ordered: true},
	{name: "history_offers", columns: "session, first, past, start_ref, end_ref, separator, body, expires"},
	{name: "history_summaries", columns: "session, ref, topic, summary, start_ref, end_ref"},
	{name: "history_summary_audits", columns: "session, start_ref, end_ref, original_hash", optional: true, extension: true},
	{name: "history_pending_folds", columns: "session, start_ref, end_ref, submitted_at", optional: true, extension: true},
	{name: "history_fold_grants", columns: "session, id, first, past, start_ref, end_ref, body, batch, expires, source_expiry, reason"},
	{name: "history_offer_notices", columns: "session, profile, body, expires", optional: true, extension: true},
	{name: "jev_views", columns: "session, call_id, proof, ref, expires"},
	{name: "jev_search_originals", columns: "session, ref, title", ordered: true},
	{name: "bili_import_refs", columns: "session, ref, clean", optional: true},
	{name: "prompt_metrics", columns: "storage_group, session, first_at, latest_at, requests, total_saved_tokens, snapshot", metrics: true},
	{name: "prompt_steps", columns: "storage_group, session, at, request_id, snapshot, signals, detail", metrics: true, optional: true, extension: true},
	{name: "prompt_replays", columns: "storage_group, session, request_id, at, digest", metrics: true, optional: true, extension: true},
	{name: "prompt_replay_bodies", columns: "storage_group, session, digest, body", metrics: true, optional: true, extension: true},
	{name: "omp_handoff_sources", columns: "storage_group, session, boundary, forwarded_at, source", metrics: true},
	{name: "prompt_savings", columns: "storage_group, session, first_saved_tokens, replay_saved_tokens", metrics: true, optional: true, extension: true},
	{name: "prompt_replacement_seen", columns: "storage_group, session, lineage, kind, fingerprint, original_weight, replacement_weight", metrics: true, optional: true, extension: true},
}

func (t backupTable) ddl() string { return "CREATE TABLE " + t.name + " (" + t.columns + ")" }

func (t backupTable) scope(b SessionBackup) (string, []any) {
	if t.metrics {
		return "storage_group = ? AND session = ?", []any{b.Group, b.Session}
	}
	return "session = ?", []any{b.Session}
}

func backupURI(path, mode string) string {
	return (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=" + mode}).String()
}

func openBackupDB(path, mode string) (*sql.DB, error) {
	return sql.Open("sqlite3", backupURI(path, mode)+"&_busy_timeout=5000&_synchronous=FULL")
}

func backupArchivePath(state string, b SessionBackup) (string, error) {
	if !groupName.MatchString(b.Group) || b.Session == "" || b.Profile == "" {
		return "", ErrInvalidBackup
	}
	if b.Exclusive {
		return filepath.Abs(exclusiveArchivePath(state, b.Session))
	}
	return filepath.Abs(filepath.Join(state, "groups", b.Group, "archive.sqlite"))
}

func attachBackupMetrics(ctx context.Context, conn *sql.Conn, state, mode string) (bool, error) {
	path, err := filepath.Abs(filepath.Join(state, promptstats.Filename))
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	_, err = conn.ExecContext(ctx, "ATTACH DATABASE ? AS metrics", backupURI(path, mode))
	return err == nil, err
}

func archiveTableExists(ctx context.Context, tx *sql.Tx, schema, name string) (bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+schema+".sqlite_schema WHERE type='table' AND name=?)", name).Scan(&exists)
	return exists, err
}

// ExportSession writes to an empty local file provided by the caller. The
// source databases are attached read-only and the output uses a rollback journal.
func ExportSession(ctx context.Context, state, destination string, b SessionBackup) error {
	path, err := backupArchivePath(state, b)
	if err != nil {
		return err
	}
	db, err := openBackupDB(destination, "rw")
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "ATTACH DATABASE ? AS archive", backupURI(path, "ro")); err != nil {
		return err
	}
	hasMetrics, err := attachBackupMetrics(ctx, conn, state, "ro")
	if err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id=%d; PRAGMA user_version=%d; %s", sessionBackupID, sessionBackupVersion, backupManifest)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO backup_manifest VALUES (?, ?, ?)", b.Session, b.Group, b.Profile); err != nil {
		return err
	}
	for _, t := range backupTables {
		if !t.extension {
			if _, err := tx.ExecContext(ctx, t.ddl()); err != nil {
				return err
			}
		}
		source := "archive"
		if t.metrics {
			if !hasMetrics {
				continue
			}
			source = "metrics"
		}
		if t.optional {
			if exists, err := archiveTableExists(ctx, tx, source, t.name); err != nil {
				return err
			} else if !exists {
				continue
			}
		}
		where, args := t.scope(b)
		if t.extension {
			var hasRows bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+source+"."+t.name+" WHERE "+where+")", args...).Scan(&hasRows); err != nil {
				return err
			}
			if !hasRows {
				continue
			}
			if _, err := tx.ExecContext(ctx, t.ddl()); err != nil {
				return err
			}
		}
		query := "INSERT INTO main." + t.name + " SELECT " + t.columns + " FROM " + source + "." + t.name + " WHERE " + where
		if t.ordered {
			query += " ORDER BY rowid"
		}
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("export %s: %w", t.name, err)
		}
	}
	return tx.Commit()
}

// InspectSessionBackup validates the exact versioned schema before the uploaded
// file is attached to a live database. Only ordinary tables emitted by export
// are allowed, so the input never supplies SQL to execute during restore.
func InspectSessionBackup(ctx context.Context, path string) (SessionBackup, error) {
	var b SessionBackup
	db, err := sql.Open("sqlite3", backupURI(path, "ro")+"&_query_only=1")
	if err != nil {
		return b, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	fail := func(err error) (SessionBackup, error) {
		return SessionBackup{}, fmt.Errorf("%w: %v", ErrInvalidBackup, err)
	}
	if _, err := db.ExecContext(ctx, "PRAGMA trusted_schema=OFF"); err != nil {
		return fail(err)
	}
	var app, version int
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&app); err != nil {
		return fail(err)
	}
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fail(err)
	}
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return fail(err)
	}
	if app != sessionBackupID || version != sessionBackupVersion || mode != "delete" {
		return fail(errors.New("unrecognized backup format"))
	}
	want := map[string]string{"backup_manifest": backupManifest}
	optional := make(map[string]string)
	for _, t := range backupTables {
		if t.extension {
			optional[t.name] = t.ddl()
		} else {
			want[t.name] = t.ddl()
		}
	}
	rows, err := db.QueryContext(ctx, "SELECT name, sql FROM sqlite_schema")
	if err != nil {
		return fail(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, definition string
		if err := rows.Scan(&name, &definition); err != nil {
			return fail(err)
		}
		expected, known := want[name]
		if !known {
			expected, known = optional[name]
		}
		if !known || definition != expected {
			return fail(errors.New("unexpected backup schema"))
		}
		delete(want, name)
	}
	if err := rows.Err(); err != nil {
		return fail(err)
	}
	if len(want) != 0 {
		return fail(errors.New("incomplete backup schema"))
	}
	if err := db.QueryRowContext(ctx, `SELECT session, storage_group, profile FROM backup_manifest
		WHERE (SELECT count(*) FROM backup_manifest) = 1`).Scan(&b.Session, &b.Group, &b.Profile); err != nil {
		return fail(err)
	}
	if b.Session == "" || b.Profile == "" || !groupName.MatchString(b.Group) {
		return fail(errors.New("invalid backup manifest"))
	}
	var integrity string
	if err := db.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&integrity); err != nil {
		return fail(err)
	}
	if integrity != "ok" {
		return fail(errors.New("SQLite integrity check failed"))
	}
	return b, nil
}

func backupWrite(ctx context.Context, state, source string, b SessionBackup, run func(*sql.Tx, bool) error) error {
	path, err := backupArchivePath(state, b)
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite3", backupURI(path, "rw")+"&_busy_timeout=5000&_synchronous=FULL&_txlock=immediate")
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if source != "" {
		if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS backup", backupURI(source, "ro")); err != nil {
			return err
		}
	}
	hasMetrics, err := attachBackupMetrics(ctx, conn, state, "rw")
	if err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := run(tx, hasMetrics); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteSession removes only the selected session's durable archive and context metrics.
func DeleteSession(ctx context.Context, state string, b SessionBackup) error {
	return backupWrite(ctx, state, "", b, func(tx *sql.Tx, hasMetrics bool) error {
		// Archive triggers update history and Jev rows and can mark Bili refs
		// dirty. Delete those rows after archive_entries so no marker survives.
		for _, t := range backupTables {
			schema := "main"
			if t.metrics {
				if !hasMetrics {
					continue
				}
				schema = "metrics"
			}
			if t.optional {
				if exists, err := archiveTableExists(ctx, tx, schema, t.name); err != nil {
					return err
				} else if !exists {
					continue
				}
			}
			where, args := t.scope(b)
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+schema+"."+t.name+" WHERE "+where, args...); err != nil {
				return fmt.Errorf("delete %s: %w", t.name, err)
			}
		}
		return nil
	})
}

// HasSessionArchive checks whether a shared archive can be switched without
// leaving any session rows behind. Metrics retain their logical group key.
func HasSessionArchive(ctx context.Context, state string, b SessionBackup) (bool, error) {
	path, err := backupArchivePath(state, b)
	if err != nil {
		return false, err
	}
	db, err := openBackupDB(path, "ro")
	if err != nil {
		return false, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	for _, t := range backupTables {
		if t.metrics {
			continue
		}
		if t.optional {
			exists, err := archiveTableExists(ctx, tx, "main", t.name)
			if err != nil {
				return false, err
			}
			if !exists {
				continue
			}
		}
		var found bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+t.name+" WHERE session=?)", b.Session).Scan(&found); err != nil || found {
			return found, err
		}
	}
	return false, nil
}

// ImportSession takes an inspected, private backup file. Existing identical
// tables may be reused after a retry, including if only one WAL database was
// committed before an interruption. Any differing data aborts the import.
func ImportSession(ctx context.Context, state, source string, b SessionBackup) error {
	input, err := openBackupDB(source, "ro")
	if err != nil {
		return err
	}
	var needsMetrics, hasExtensions, hasReplay bool
	err = input.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM prompt_metrics) OR EXISTS(SELECT 1 FROM omp_handoff_sources),
		EXISTS(SELECT 1 FROM sqlite_schema WHERE name IN ('prompt_savings','prompt_replacement_seen','prompt_steps','prompt_replays','prompt_replay_bodies')),
		EXISTS(SELECT 1 FROM sqlite_schema WHERE name='prompt_replays')`).Scan(&needsMetrics, &hasExtensions, &hasReplay)
	input.Close()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidBackup, err)
	}
	if b.Exclusive {
		path, err := backupArchivePath(state, b)
		if err != nil {
			return err
		}
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			if err := groupDir(filepath.Dir(path)); err != nil {
				return err
			}
			store, err := Open(path)
			if err != nil {
				return err
			}
			if err := store.Close(); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	if needsMetrics || hasExtensions {
		path := filepath.Join(state, promptstats.Filename)
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) || (err == nil && hasExtensions) {
			metrics, err := promptstats.Open(path)
			if err != nil {
				return err
			}
			if err := metrics.Close(); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	return backupWrite(ctx, state, source, b, func(tx *sql.Tx, hasMetrics bool) error {
		if _, err := tx.ExecContext(ctx, biliImportSchema); err != nil {
			return err
		}
		for _, t := range backupTables {
			where, args := t.scope(b)
			input := "backup." + t.name
			if t.extension {
				exists, err := archiveTableExists(ctx, tx, "backup", t.name)
				if err != nil {
					return err
				}
				if !exists {
					if hasMetrics {
						if err := requireEmptyBackupTable(ctx, tx, t.name, where, args); err != nil {
							return err
						}
					}
					continue
				}
			}
			var foreign bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+input+" WHERE ("+where+") IS NOT TRUE)", args...).Scan(&foreign); err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidBackup, err)
			}
			if foreign {
				return fmt.Errorf("%w: %s contains rows for another session or group", ErrInvalidBackup, t.name)
			}
			schema := "main"
			if t.metrics {
				if !hasMetrics {
					continue
				}
				schema = "metrics"
			}
			if err := importBackupTable(ctx, tx, t, schema, where, args); err != nil {
				return fmt.Errorf("restore %s: %w", t.name, err)
			}
		}
		if hasReplay {
			return promptstats.PruneReplay(ctx, tx, "metrics", b.Group, b.Session)
		}
		return nil
	})
}

func requireEmptyBackupTable(ctx context.Context, tx *sql.Tx, name, where string, args []any) error {
	exists, err := archiveTableExists(ctx, tx, "metrics", name)
	if err != nil || !exists {
		return err
	}
	var occupied bool
	query := "SELECT EXISTS(SELECT 1 FROM metrics." + name + " WHERE " + where + ")"
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&occupied); err != nil {
		return err
	}
	if occupied {
		return ErrBackupConflict
	}
	return nil
}

func importBackupTable(ctx context.Context, tx *sql.Tx, t backupTable, schema, where string, args []any) error {
	dest, source := schema+"."+t.name, "backup."+t.name
	var occupied bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+dest+" WHERE "+where+")", args...).Scan(&occupied); err != nil {
		return err
	}
	if occupied {
		// Compare existing rows only on retry. The normal empty-destination path
		// never sorts or materializes the archived bodies in a temp table.
		live := "SELECT " + t.columns + " FROM " + dest + " WHERE " + where
		saved := "SELECT " + t.columns + " FROM " + source
		var differs bool
		params := append(append([]any(nil), args...), args...)
		q := "SELECT EXISTS(" + live + " EXCEPT " + saved + ") OR EXISTS(" + saved + " EXCEPT " + live + ")"
		if err := tx.QueryRowContext(ctx, q, params...).Scan(&differs); err != nil {
			return err
		}
		if differs {
			return ErrBackupConflict
		}
		return nil
	}
	query := strings.Join([]string{"INSERT INTO ", dest, " (", t.columns, ") SELECT ", t.columns, " FROM ", source}, "")
	if t.ordered {
		query += " ORDER BY rowid"
	}
	_, err := tx.ExecContext(ctx, query)
	return err
}
