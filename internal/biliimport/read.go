// Package biliimport reads one OMP conversation from Bili's unified SQLite store.
package biliimport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"foldport/internal/archive"
	_ "github.com/mattn/go-sqlite3"
)

// Stats contains counts only. MessageRows includes retired generations. Entries
// counts distinct archive keys, including the sequence-addressed source records.
type Stats struct {
	Entries             int `json:"entries"`
	MessageRows         int `json:"message_rows"`
	RetiredMessages     int `json:"retired_messages"`
	MessageRefs         int `json:"message_refs"`
	RetiredMessageRefs  int `json:"retired_message_refs"`
	LedgerRefs          int `json:"ledger_refs"`
	BlockedRefs         int `json:"blocked_refs"`
	UnresolvedRefs      int `json:"unresolved_refs"`
	CCRRefs             int `json:"ccr_refs"`
	CCRShadowedMessages int `json:"ccr_shadowed_messages"`
	CCRStubs            int `json:"ccr_stubs"`
	CCROrphanBodies     int `json:"ccr_orphan_bodies"`
	Blocks              int `json:"blocks"`
	OrphanBlocks        int `json:"orphan_blocks"`
	FullViews           int `json:"full_views"`
	OneViews            int `json:"one_views"`
	ReconstructedViews  int `json:"reconstructed_views"`
	MissingFullViews    int `json:"missing_full_views"`
	MediaLinks          int `json:"media_links"`
	MediaObjects        int `json:"media_objects"`
	RecoveredRetiredMedia int `json:"recovered_retired_media"`
	MissingRetiredMedia int `json:"missing_retired_media"`
}

var (
	messageRef = regexp.MustCompile(`^m[0-9]+$`)
	blockRef   = regexp.MustCompile(`^b[0-9]+$`)
	digest     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type reader struct {
	ctx     context.Context
	tx      *sql.Tx
	session string
	yield   func(archive.Entry) error
	stats   Stats
	// byRef is the first writer in refs.ord order, as in LegacyViewBuilder.
	byRef   map[string]string
	byRaw   map[string]string
	claimed map[string]bool
	media   map[int64][]string
	live map[string]bool
	// An empty hash marks raw IDs shared by multiple generations.
	unique map[string]messageRow
}

// Read yields entries from a single WAL-aware read transaction. The caller must
// roll back its destination transaction on any error, including callback errors.
func Read(ctx context.Context, sourcePath, conversation string, yield func(archive.Entry) error) (Stats, error) {
	if strings.TrimSpace(sourcePath) == "" || strings.TrimSpace(conversation) == "" || yield == nil {
		return Stats{}, errors.New("Bili import requires a database path, OMP conversation, and destination")
	}
	path, err := filepath.Abs(sourcePath)
	if err != nil {
		return Stats{}, err
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro&_query_only=on&_busy_timeout=5000"}
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return Stats{}, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Stats{}, err
	}
	defer tx.Rollback()
	r := reader{
		ctx: ctx, tx: tx, yield: yield,
		byRef: make(map[string]string), byRaw: make(map[string]string),
		claimed: make(map[string]bool), media: make(map[int64][]string),
		live: make(map[string]bool), unique: make(map[string]messageRow),
	}
	var meta []byte
	var ccr sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT s.session_id, s.metadata_json, s.ccr_json FROM conversations AS c
		JOIN sessions AS s ON s.session_id=c.session_id AND s.namespace=c.namespace
		WHERE c.namespace='omp' AND c.conversation_id=?`, conversation).Scan(&r.session, &meta, &ccr)
	if errors.Is(err, sql.ErrNoRows) {
		return Stats{}, errors.New("OMP conversation has no matching session in the Bili index")
	}
	if err != nil {
		return Stats{}, err
	}
	var metadata struct { EgressAuthority bool `json:"egressAuthority"` }
	if err := object(meta, &metadata); err != nil {
		return Stats{}, fmt.Errorf("Bili session metadata: %w", err)
	}
	hasFlow, err := r.column("egress_flow", "created_at")
	if err != nil {
		return Stats{}, err
	}
	if hasFlow && !metadata.EgressAuthority {
		// A rolled-back egress lane may retain an old baseline. Only a flow
		// newer than the unified snapshot makes that snapshot incomplete.
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM egress_flow f
			JOIN sessions s ON s.session_id=f.session_id WHERE f.session_id=? AND f.created_at>s.updated_at)`, r.session).Scan(&metadata.EgressAuthority)
		if err != nil {
			return Stats{}, err
		}
	}
	if metadata.EgressAuthority {
		return Stats{}, errors.New("Bili egress-authoritative session requires the egress ledger reader; unified projection may be stale")
	}
	for _, step := range []struct { name string; run func() error }{
		{"CCR", func() error { return r.ccr(ccr) }}, {"refs", r.refs}, {"media", r.mediaObjects}, {"messages", r.messages}, {"blocks", r.blocks},
	} {
		if err := step.run(); err != nil {
			return Stats{}, fmt.Errorf("read Bili %s: %w", step.name, err)
		}
	}
	for ref := range r.byRef {
		if !r.claimed[ref] {
			r.stats.UnresolvedRefs++
		}
	}
	if err := tx.Commit(); err != nil {
		return Stats{}, err
	}
	return r.stats, nil
}

func (r *reader) emit(ref, kind, text string) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if r.claimed[ref] {
		return errors.New("duplicate destination reference")
	}
	if err := r.yield(archive.Entry{Ref: ref, Kind: "bili-" + kind, Text: text}); err != nil {
		return err
	}
	r.claimed[ref] = true
	r.stats.Entries++
	return nil
}

func (r *reader) each(query string, scan func(*sql.Rows) error) error {
	rows, err := r.tx.QueryContext(r.ctx, query, r.session)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (r *reader) column(table, column string) (bool, error) {
	var found bool
	err := r.tx.QueryRowContext(r.ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name=?)`, table, column).Scan(&found)
	return found, err
}

// Only hashes obtained from rows owned by this session reach the shared CAS.
func (r *reader) blob(hash string) ([]byte, error) {
	if !digest.MatchString(hash) {
		return nil, errors.New("invalid content digest")
	}
	var body []byte
	var size int64
	var algo string
	if err := r.tx.QueryRowContext(r.ctx, `SELECT bytes, byte_len, algo FROM content WHERE hash=?`, hash).Scan(&body, &size, &algo); err != nil {
		return nil, fmt.Errorf("load referenced content: %w", err)
	}
	if algo != "sha256" || size != int64(len(body)) || !validDigest(hash, body) || !utf8.Valid(body) {
		return nil, errors.New("invalid content digest, length, algorithm, or UTF-8")
	}
	return body, nil
}

func validDigest(hash string, body []byte) bool {
	sum := sha256.Sum256(body)
	var encoded [64]byte
	hex.Encode(encoded[:], sum[:])
	return hash == string(encoded[:])
}

func object(data []byte, v any) error {
	// Unmarshal accepts null for a struct and replaces invalid UTF-8 by U+FFFD.
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' || !utf8.Valid(data) || json.Unmarshal(data, v) != nil {
		return errors.New("invalid UTF-8 JSON object")
	}
	return nil
}
