package tickets

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mattn/go-sqlite3"
)

const (
	OpenStatus       = "open"
	InProgressStatus = "in_progress"
	ResolvedStatus   = "resolved"

	IncidentKind = "incident"
	RequestKind  = "request"

	maxSessionBytes = 1024
	pageSize        = 50
)

var (
	ErrInvalid  = errors.New("invalid ticket input")
	ErrNotFound = errors.New("ticket not found")
	ErrConflict = errors.New("an active ticket already exists for this report")
)

type Report struct {
	Session, Profile, Group, Kind, Operation, Summary, Details, Source string
}

type Ticket struct {
	ID        int64     `json:"id"`
	Session   string    `json:"session"`
	Profile   string    `json:"profile"`
	Group     string    `json:"group"`
	Kind      string    `json:"kind"`
	Operation string    `json:"operation"`
	Summary   string    `json:"summary"`
	Details   string    `json:"details,omitempty"`
	Source    string    `json:"source"`
	Status    string    `json:"status"`
	Count     int64     `json:"count"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Note      string    `json:"note,omitempty"`
}

type Filter struct {
	Status, Session, Kind string
	Before                int64
}

type Page struct {
	Tickets    []Ticket   `json:"tickets"`
	NextBefore int64      `json:"next_before,omitempty"`
	ToolErrors ToolErrors `json:"tool_errors"`
}

type Store struct {
	db  *sql.DB
	now func() time.Time
}

const schema = `
CREATE TABLE IF NOT EXISTS tickets (
    id INTEGER PRIMARY KEY,
    session TEXT NOT NULL,
    profile TEXT NOT NULL,
    storage_group TEXT NOT NULL,
    operation TEXT NOT NULL,
    summary TEXT NOT NULL,
    details TEXT NOT NULL,
    source TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'in_progress', 'resolved')),
    count INTEGER NOT NULL DEFAULT 1,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    note TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS tickets_active_report
    ON tickets(source, session, storage_group, profile, operation, summary) WHERE status <> 'resolved';
CREATE INDEX IF NOT EXISTS tickets_session ON tickets(session, id DESC);
CREATE INDEX IF NOT EXISTS tickets_status ON tickets(status, id DESC);` + toolMisuseSchema

const columns = `id, session, profile, storage_group, operation, summary, details, source, status, count, created_at, updated_at, note`

func Open(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("ticket database path is empty")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("ticket database path is not a regular file: %s", path)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// SQLite uses this file's permissions for the journal files.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	query := url.Values{"_busy_timeout": {"5000"}, "_journal_mode": {"WAL"}, "_synchronous": {"FULL"}}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: query.Encode()}
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		return nil, errors.Join(fmt.Errorf("initialize ticket database: %w", err), db.Close())
	}
	return &Store{db: db, now: time.Now}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Report(ctx context.Context, input Report) (Ticket, error) {
	for _, field := range []struct {
		name, value string
		maxBytes    int
	}{
		{"session", input.Session, maxSessionBytes},
		{"profile", input.Profile, 1024},
		{"group", input.Group, 64},
		{"operation", input.Operation, 512},
		{"summary", input.Summary, 1024},
		{"details", input.Details, 4096},
		{"source", input.Source, 64},
	} {
		if !validText(field.value, field.maxBytes) {
			return Ticket{}, fmt.Errorf("%w: %s must be valid UTF-8 and at most %d bytes", ErrInvalid, field.name, field.maxBytes)
		}
	}
	input.Operation = strings.TrimSpace(input.Operation)
	input.Summary = strings.TrimSpace(input.Summary)
	input.Source = strings.TrimSpace(input.Source)
	if strings.TrimSpace(input.Details) == "" {
		input.Details = ""
	}
	if input.Summary == "" || input.Source == "" {
		return Ticket{}, fmt.Errorf("%w: summary and source are required", ErrInvalid)
	}
	// Feature requests have no failing operation. Existing incident reports
	// always have one, so their stored representation remains valid.
	switch input.Kind {
	case "", IncidentKind:
		if input.Operation == "" {
			return Ticket{}, fmt.Errorf("%w: incident operation is required", ErrInvalid)
		}
	case RequestKind:
		if input.Details == "" || input.Operation != "" {
			return Ticket{}, fmt.Errorf("%w: a feature request requires details and has no failing operation", ErrInvalid)
		}
	default:
		return Ticket{}, fmt.Errorf("%w: unknown ticket kind", ErrInvalid)
	}
	now := time.Now().UnixMilli()
	ticket, err := scan(s.db.QueryRowContext(ctx, `
INSERT INTO tickets (session, profile, storage_group, operation, summary, details, source, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (source, session, storage_group, profile, operation, summary) WHERE status <> 'resolved'
DO UPDATE SET count = tickets.count + 1,
    details = coalesce(nullif(excluded.details, ''), tickets.details),
    updated_at = max(tickets.updated_at, excluded.updated_at)
RETURNING `+columns,
		input.Session, input.Profile, input.Group, input.Operation, input.Summary, input.Details, input.Source, now, now))
	if err != nil {
		return Ticket{}, fmt.Errorf("report ticket: %w", err)
	}
	return ticket, nil
}

func (s *Store) List(ctx context.Context, filter Filter) (Page, error) {
	if (filter.Status != "" && !validStatus(filter.Status)) || !validText(filter.Session, maxSessionBytes) || filter.Before < 0 {
		return Page{}, fmt.Errorf("%w: invalid status, session or cursor", ErrInvalid)
	}
	query := `SELECT ` + columns + ` FROM tickets WHERE true`
	var args []any
	switch filter.Kind {
	case "", IncidentKind:
		query += ` AND operation <> ''`
	case RequestKind:
		query += ` AND operation = ''`
	case "all":
	default:
		return Page{}, fmt.Errorf("%w: invalid ticket kind", ErrInvalid)
	}
	if filter.Status != "" {
		query += ` AND status = ?`
		args = append(args, filter.Status)
	}
	if filter.Session != "" {
		query += ` AND session = ?`
		args = append(args, filter.Session)
	}
	if filter.Before != 0 {
		query += ` AND id < ?`
		args = append(args, filter.Before)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Page{}, fmt.Errorf("list tickets: %w", err)
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, query+` ORDER BY id DESC LIMIT ?`, append(args, pageSize+1)...)
	if err != nil {
		return Page{}, fmt.Errorf("list tickets: %w", err)
	}
	defer rows.Close()
	page := Page{Tickets: []Ticket{}}
	for rows.Next() {
		if len(page.Tickets) == pageSize {
			page.NextBefore = page.Tickets[pageSize-1].ID
			break
		}
		ticket, err := scan(rows)
		if err != nil {
			return Page{}, fmt.Errorf("list tickets: %w", err)
		}
		page.Tickets = append(page.Tickets, ticket)
	}
	if err := rows.Err(); err != nil {
		return Page{}, fmt.Errorf("list tickets: %w", err)
	}
	if err := rows.Close(); err != nil {
		return Page{}, fmt.Errorf("list tickets: %w", err)
	}
	page.ToolErrors, err = listToolErrors(ctx, tx, filter.Session, s.now())
	if err != nil {
		return Page{}, fmt.Errorf("list tool errors: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Page{}, fmt.Errorf("list tickets: %w", err)
	}
	return page, nil
}

func (s *Store) Get(ctx context.Context, id int64) (Ticket, error) {
	if id <= 0 {
		return Ticket{}, fmt.Errorf("%w: invalid ID", ErrInvalid)
	}
	ticket, err := scan(s.db.QueryRowContext(ctx, `SELECT `+columns+` FROM tickets WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Ticket{}, ErrNotFound
	}
	if err != nil {
		return Ticket{}, fmt.Errorf("get ticket: %w", err)
	}
	return ticket, nil
}

// Update changes the status and sets the note if the caller supplied one.
func (s *Store) Update(ctx context.Context, id int64, status string, note *string) (Ticket, error) {
	if id <= 0 || !validStatus(status) || (note != nil && !validText(*note, 4096)) {
		return Ticket{}, fmt.Errorf("%w: invalid ID, status or note", ErrInvalid)
	}
	ticket, err := scan(s.db.QueryRowContext(ctx, `
UPDATE tickets SET status = ?, note = coalesce(?, note), updated_at = max(updated_at, ?)
WHERE id = ? RETURNING `+columns, status, note, time.Now().UnixMilli(), id))
	if errors.Is(err, sql.ErrNoRows) {
		return Ticket{}, ErrNotFound
	}
	var sqliteErr sqlite3.Error
	if errors.As(err, &sqliteErr) && sqliteErr.ExtendedCode == sqlite3.ErrConstraintUnique {
		return Ticket{}, ErrConflict
	}
	if err != nil {
		return Ticket{}, fmt.Errorf("update ticket: %w", err)
	}
	return ticket, nil
}

func validStatus(status string) bool {
	return status == OpenStatus || status == InProgressStatus || status == ResolvedStatus
}

func validText(text string, maxBytes int) bool {
	return len(text) <= maxBytes && utf8.ValidString(text)
}

func scan(row interface{ Scan(...any) error }) (Ticket, error) {
	var t Ticket
	var created, updated int64
	if err := row.Scan(&t.ID, &t.Session, &t.Profile, &t.Group, &t.Operation, &t.Summary,
		&t.Details, &t.Source, &t.Status, &t.Count, &created, &updated, &t.Note); err != nil {
		return Ticket{}, err
	}
	t.Kind = IncidentKind
	if t.Operation == "" {
		t.Kind = RequestKind
	}
	t.CreatedAt = time.UnixMilli(created).UTC()
	t.UpdatedAt = time.UnixMilli(updated).UTC()
	return t, nil
}
