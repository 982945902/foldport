package archive

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type ImportCounts struct {
	Inserted  int64 `json:"inserted"`
	Updated   int64 `json:"updated"`
	Unchanged int64 `json:"unchanged"`
}

// A native edit or deletion invalidates the importer's claim. A source update
// renews its own claim in the same transaction. Keeping the claim after deletion
// also catches a local deletion followed by SQLite reusing the same row ID.
const biliImportSchema = `
CREATE TABLE IF NOT EXISTS bili_import_refs (
    session TEXT NOT NULL,
    ref TEXT NOT NULL,
    clean INTEGER NOT NULL,
    PRIMARY KEY (session, ref)
) WITHOUT ROWID;
CREATE TRIGGER IF NOT EXISTS bili_import_edited AFTER UPDATE ON archive_entries
WHEN old.kind GLOB 'bili-*' BEGIN
    UPDATE bili_import_refs SET clean=0 WHERE session=old.session AND ref=old.ref;
END;
CREATE TRIGGER IF NOT EXISTS bili_import_deleted AFTER DELETE ON archive_entries
WHEN old.kind GLOB 'bili-*' BEGIN
    UPDATE bili_import_refs SET clean=0 WHERE session=old.session AND ref=old.ref;
END;`

// ImportBili consumes one source snapshot under the destination writer lock. The
// binding and archive must already exist. Opening in rw mode avoids initializing
// a mistaken path and avoids running the archive's unrelated expiry worker.
func ImportBili(ctx context.Context, stateDir, sourcePath, session string, read func(func(Entry) error) error) (ImportCounts, error) {
	var zero ImportCounts
	if read == nil || strings.TrimSpace(stateDir) == "" || strings.TrimSpace(sourcePath) == "" {
		return zero, errors.New("source, state directory and entry reader are required")
	}
	if session == "" || len(session) > 1024 || strings.TrimSpace(session) != session || strings.ContainsAny(session, "\r\n\x00") {
		return zero, errors.New("invalid conversation ID")
	}
	path, err := boundArchivePath(stateDir, session)
	if err != nil {
		return zero, err
	}
	source, err := os.Stat(sourcePath)
	if err != nil {
		return zero, fmt.Errorf("stat source database: %w", err)
	}
	dest, err := os.Lstat(path)
	if err != nil {
		return zero, fmt.Errorf("stat bound archive: %w", err)
	}
	if !source.Mode().IsRegular() || !dest.Mode().IsRegular() || source.Size() == 0 || dest.Size() == 0 {
		return zero, errors.New("source and bound archive must be existing, nonempty regular files")
	}
	if os.SameFile(source, dest) {
		return zero, errors.New("source and destination refer to the same file")
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=rw&_busy_timeout=5000&_synchronous=FULL&_txlock=immediate"}
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return zero, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	var appID int
	if err := tx.QueryRowContext(ctx, "PRAGMA application_id").Scan(&appID); err != nil {
		return zero, err
	}
	if appID != 0x46505431 {
		return zero, errors.New("destination is not a Foldport archive")
	}
	if _, err := tx.ExecContext(ctx, biliImportSchema); err != nil {
		return zero, err
	}
	lookup, err := tx.PrepareContext(ctx, `SELECT e.id, p.clean, (e.kind=? AND e.body=?) IS TRUE
		FROM (SELECT ? AS session, ? AS ref) k
		LEFT JOIN archive_entries e USING(session,ref) LEFT JOIN bili_import_refs p USING(session,ref)`)
	if err != nil {
		return zero, err
	}
	defer lookup.Close()
	var counts ImportCounts
	err = read(func(e Entry) error {
		if strings.TrimSpace(e.Ref) == "" || strings.ContainsAny(e.Ref, "\r\n\x00") || strings.HasPrefix(e.Ref, "fp_") || !strings.HasPrefix(e.Kind, "bili-") || len(e.Kind) == len("bili-") {
			return errors.New("invalid Bili import ref or kind")
		}
		var id sql.NullInt64
		var clean sql.NullBool
		var identical bool
		if err := lookup.QueryRowContext(ctx, e.Kind, e.Text, session, e.Ref).Scan(&id, &clean, &identical); err != nil {
			return err
		}
		switch {
		case !id.Valid && !clean.Valid:
			if _, err := tx.ExecContext(ctx, `INSERT INTO archive_entries(session,ref,kind,body) VALUES (?,?,?,?)`, session, e.Ref, e.Kind, e.Text); err != nil {
				return err
			}
			counts.Inserted++
		case !id.Valid || !clean.Bool:
			return errors.New("import conflict: destination ref was created, changed or removed outside this importer")
		case identical:
			counts.Unchanged++
			return nil
		default:
			if _, err := tx.ExecContext(ctx, `UPDATE archive_entries SET kind=?,body=? WHERE id=?`, e.Kind, e.Text, id.Int64); err != nil {
				return err
			}
			counts.Updated++
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO bili_import_refs(session,ref,clean) VALUES (?,?,1)
			ON CONFLICT(session,ref) DO UPDATE SET clean=1`, session, e.Ref)
		return err
	})
	if err != nil {
		return zero, err
	}
	if err := tx.Commit(); err != nil {
		return zero, err
	}
	return counts, nil
}

func boundArchivePath(stateDir, session string) (string, error) {
	root, err := filepath.Abs(stateDir)
	if err != nil {
		return "", err
	}
	// The gateway binds a session at sessions/<first two SHA256 hex digits>/<digest>.json.
	digest := sha256.Sum256([]byte(session))
	key := hex.EncodeToString(digest[:])
	data, err := os.ReadFile(filepath.Join(root, "sessions", key[:2], key+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return "", errors.New("missing session binding: first send a gateway request with X-Foldport-Session set to the conversation ID; X-Foldport-Storage-Group can select its initial group")
	}
	if err != nil {
		return "", fmt.Errorf("read session binding: %w", err)
	}
	var binding struct {
		Group     string `json:"group"`
		Exclusive bool   `json:"exclusive,omitempty"`
	}
	if json.Unmarshal(data, &binding) != nil || !groupName.MatchString(binding.Group) {
		return "", errors.New("invalid storage group in session binding")
	}
	if binding.Exclusive {
		return exclusiveArchivePath(root, session), nil
	}
	groups := filepath.Join(root, "groups")
	group := filepath.Join(groups, binding.Group)
	for _, dir := range []string{groups, group} {
		info, err := os.Lstat(dir)
		if err != nil {
			return "", fmt.Errorf("stat bound archive directory: %w", err)
		}
		if !info.IsDir() {
			return "", errors.New("bound archive directory must be a directory and cannot be a symlink")
		}
	}
	return filepath.Join(group, "archive.sqlite"), nil
}
