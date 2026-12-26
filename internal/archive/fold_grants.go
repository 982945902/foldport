package archive

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"foldport/internal/native"
)

const foldGrantSchema = `
CREATE TABLE IF NOT EXISTS history_fold_grants (
    session TEXT NOT NULL, id TEXT NOT NULL, first INTEGER NOT NULL, past INTEGER NOT NULL,
    start_ref TEXT NOT NULL, end_ref TEXT NOT NULL, body TEXT, batch TEXT NOT NULL,
    expires INTEGER NOT NULL, source_expiry INTEGER, reason TEXT NOT NULL DEFAULT '',
    PRIMARY KEY(session,id)
);
CREATE INDEX IF NOT EXISTS history_fold_grant_expiry ON history_fold_grants(expires);
CREATE INDEX IF NOT EXISTS history_fold_grant_body_expiry ON history_fold_grants(expires) WHERE body IS NOT NULL;`

const (
	foldGrantTTL           = 10 * time.Minute
	foldGrantDiagnosticTTL = 24 * time.Hour
	maxFoldOfferBytes      = 24 << 10
	// MaxFoldOfferBatch is the maximum number of structured offers in a prompt and submission.
	MaxFoldOfferBatch = 64
)

var foldGrantDiagnosticMicros = strconv.FormatInt(foldGrantDiagnosticTTL.Microseconds(), 10)

// An expired grant can regain its short submission window only while its
// source is retained and a new projection proves the same history range.
var checkableFoldGrants = ` FROM history_fold_grants WHERE session=?1 AND reason='' AND (
    expires>?2 OR (expires>?2 - ` + foldGrantDiagnosticMicros + ` AND body IS NOT NULL
    AND (source_expiry IS NULL OR source_expiry>?2)))`

// A request's ID also identifies the batch it issues. It is never derived from conversation data.
type FoldOfferTrace struct {
	RequestID, Profile, Group string
}

func (trace FoldOfferTrace) issued(ctx context.Context, session string, offers []FoldOffer) {
	if trace.RequestID == "" || len(offers) == 0 {
		return
	}
	ids := make([]string, len(offers))
	for i, offer := range offers {
		ids[i] = offer.ID
	}
	slog.InfoContext(ctx, "foldport history offers issued", "request_id", trace.RequestID, "batch_id", trace.RequestID,
		"session", session, "profile", trace.Profile, "group", trace.Group, "offer_ids", ids)
	native.Offers(ctx, len(offers))
}

// FoldOfferProof returns the authenticated end anchor at a position relative to the leading instructions.
// Archive calls it in ascending position order for a single projection.
type FoldOfferProof func(past int) (string, error)

// CheckFoldOfferBranch reconciles grants against the current history, renewing expired matching ranges.
func (s *Store) CheckFoldOfferBranch(ctx context.Context, session string, proof FoldOfferProof) error {
	if proof == nil {
		return nil
	}
	var pending bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+checkableFoldGrants+`)`,
		session, time.Now().UnixMicro()).Scan(&pending)
	if err != nil || !pending {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkFoldOfferBranch(ctx, tx, session, proof, time.Now().UnixMicro()); err != nil {
		return err
	}
	return tx.Commit()
}

func checkFoldOfferBranch(ctx context.Context, tx *sql.Tx, session string, proof FoldOfferProof, now int64) error {
	if proof == nil {
		return nil
	}
	// The end ref encodes a history-relative position. The saved past is a wire
	// position from issuance, so inserting or removing instructions can shift it.
	rows, err := tx.QueryContext(ctx, `SELECT id,end_ref,CAST(substr(end_ref,2,instr(end_ref,'_')-2) AS INTEGER) AS position,expires`+
		checkableFoldGrants+` ORDER BY position`, session, now)
	if err != nil {
		return err
	}
	defer rows.Close()
	var invalid, expired []string
	for rows.Next() {
		var id, end string
		var past int
		var expires int64
		if err := rows.Scan(&id, &end, &past, &expires); err != nil {
			return err
		}
		actual, err := proof(past)
		if err != nil {
			return err
		}
		if actual != end {
			invalid = append(invalid, id)
		} else if expires <= now {
			expired = append(expired, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range expired {
		expires := now + foldGrantTTL.Microseconds()
		if _, err := tx.ExecContext(ctx, `UPDATE history_fold_grants SET expires=min(?,coalesce(source_expiry,?)) WHERE session=? AND id=?`, expires, expires, session, id); err != nil {
			return err
		}
	}
	for _, id := range invalid {
		if _, err := tx.ExecContext(ctx, `UPDATE history_fold_grants SET body=NULL,reason='branch_changed' WHERE session=? AND id=?`, session, id); err != nil {
			return err
		}
	}
	return nil
}

func foldOfferID(session, start, end string) string {
	h := sha256.New()
	var scratch [sha256.Size]byte
	for _, part := range [...]string{session, start, end} {
		binary.BigEndian.PutUint64(scratch[:8], uint64(len(part)))
		h.Write(scratch[:8])
		h.Write([]byte(part))
	}
	return "o_" + base64.RawURLEncoding.EncodeToString(h.Sum(scratch[:0])[:8])
}

func publishFoldOfferIDs(ctx context.Context, tx *sql.Tx, session string, hints []FoldOffer, minSourceBytes int, now time.Time, ttl time.Duration, trace FoldOfferTrace) ([]FoldOffer, error) {
	if len(hints) == 0 {
		return nil, nil
	}
	var sourceExpiry any
	expires := now.Add(foldGrantTTL).UnixMicro()
	if ttl > 0 {
		source := now.Add(ttl).UnixMicro()
		sourceExpiry = source
		expires = min(expires, source)
	}
	offers := hints[:0]
	for i := 0; i < len(hints) && len(offers) < MaxFoldOfferBatch; {
		first := i
		o := FoldOffer{First: hints[i].First, Past: hints[i].Past, StartRef: hints[i].StartRef, EndRef: hints[i].EndRef}
		size := len(hints[i].Body)
		i++
		for i < len(hints) && o.Past == hints[i].First {
			next := len(hints[i].Separator) + len(hints[i].Body)
			if next > maxFoldOfferBytes-size {
				break
			}
			size += next
			o.Past, o.EndRef = hints[i].Past, hints[i].EndRef
			i++
		}
		if size < minSourceBytes {
			continue
		}
		o.SourceBytes = size
		o.ID = foldOfferID(session, o.StartRef, o.EndRef)
		var source strings.Builder
		source.Grow(size + 2)
		source.WriteByte('[')
		for j, unit := range hints[first:i] {
			if j != 0 {
				source.Write(unit.Separator)
			}
			source.Write(unit.Body)
		}
		source.WriteByte(']')
		result, err := tx.ExecContext(ctx, `INSERT INTO history_fold_grants(session,id,first,past,start_ref,end_ref,body,batch,expires,source_expiry)
		    VALUES (?,?,?,?,?,?,?,?,?,?) ON CONFLICT(session,id) DO UPDATE SET body=excluded.body,batch=excluded.batch,
		    expires=excluded.expires,source_expiry=excluded.source_expiry,reason=''
		    WHERE history_fold_grants.reason<>'covered' OR history_fold_grants.expires<=?`,
			session, o.ID, o.First, o.Past, o.StartRef, o.EndRef, source.String(), trace.RequestID, expires, sourceExpiry, now.UnixMicro())
		if err != nil {
			return nil, err
		}
		if n, err := result.RowsAffected(); err != nil {
			return nil, err
		} else if n == 0 {
			continue
		}
		offers = append(offers, o)
	}
	clear(hints[len(offers):])
	return offers, nil
}

// ErrInvalidOffer indicates a malformed structured offer ID.
var ErrInvalidOffer = errors.New("invalid history offer ID")

// ErrStaleOffer indicates that the submitted span is no longer authorized.
var ErrStaleOffer = errors.New("history offer is stale or unavailable; use an offer from this conversation for the exact range")

// FoldOfferRejection holds diagnostic metadata without including the source or summary.
type FoldOfferRejection struct {
	Reason, BatchID string
}

func (e *FoldOfferRejection) Error() string { return ErrStaleOffer.Error() }
func (e *FoldOfferRejection) Unwrap() error { return ErrStaleOffer }

func validHistoryOfferID(id string) bool {
	var digest [8]byte
	if len(id) != 2+base64.RawURLEncoding.EncodedLen(len(digest)) || !strings.HasPrefix(id, "o_") {
		return false
	}
	n, err := base64.RawURLEncoding.Strict().Decode(digest[:], []byte(id[2:]))
	return err == nil && n == len(digest)
}

// CommitHistoryOffer resolves one structured grant and commits its original and receipt atomically.
func (s *Store) CommitHistoryOffer(ctx context.Context, session string, ttl time.Duration, id string, submission FoldSubmission) (string, error) {
	if !validHistoryOfferID(id) {
		return "", ErrInvalidOffer
	}
	if strings.TrimSpace(session) == "" || ttl < 0 {
		return "", errors.New("fold submission requires a session and nonnegative TTL")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	now := time.Now()
	var first, past int
	var expires int64
	var sourceExpiry sql.NullInt64
	var batch, reason string
	err = tx.QueryRowContext(ctx, `SELECT first,past,start_ref,end_ref,batch,expires,source_expiry,reason FROM history_fold_grants WHERE session=? AND id=?`,
		session, id).Scan(&first, &past, &submission.StartRef, &submission.EndRef, &batch, &expires, &sourceExpiry, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		if s.issued.live(issuedKey{session: session, ref: id, offer: true}) {
			return "", &FoldOfferRejection{Reason: "issued_offer_missing"}
		}
		return "", &FoldOfferRejection{Reason: "unknown_offer"}
	}
	if err != nil {
		return "", err
	}
	if reason != "" {
		return "", &FoldOfferRejection{Reason: reason, BatchID: batch}
	}
	if expires <= now.UnixMicro() {
		return "", &FoldOfferRejection{Reason: "expired", BatchID: batch}
	}
	var ref, topic, summary string
	var originalHash []byte
	err = tx.QueryRowContext(ctx, `SELECT s.ref,s.topic,s.summary,a.original_hash FROM history_summaries s
	    JOIN archive_entries e ON e.session=s.session AND e.ref=s.ref AND e.kind='history_block'
	    LEFT JOIN history_summary_audits a ON a.session=s.session AND a.start_ref=s.start_ref AND a.end_ref=s.end_ref
	    WHERE s.session=? AND s.start_ref=? AND s.end_ref=? AND (e.expires IS NULL OR e.expires>?)`,
		session, submission.StartRef, submission.EndRef, now.UnixMicro()).Scan(&ref, &topic, &summary, &originalHash)
	if err == nil {
		if topic == submission.Topic && (summary == submission.Summary || submission.matchesAudit(originalHash)) {
			return ref, nil
		}
		return "", &FoldOfferRejection{Reason: "covered", BatchID: batch}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var body string
	if err := tx.QueryRowContext(ctx, `SELECT body FROM history_fold_grants WHERE session=? AND id=?`, session, id).Scan(&body); err != nil {
		return "", err
	}
	var scratch [8192]byte
	ref, retained, err := saveFold(ctx, tx, session, ttl, now, submission, body, sourceExpiry, sha256.New(), scratch[:])
	if err != nil {
		return "", err
	}
	if err := coverFoldGrants(ctx, tx, session, first, past, submission.StartRef, submission.EndRef); err != nil {
		return "", err
	}
	if deadline := time.Now().UnixMicro(); expires <= deadline || retained.Valid && retained.Int64 <= deadline {
		return "", &FoldOfferRejection{Reason: "expired", BatchID: batch}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if !submission.DeferApply {
		native.Applied(ctx, 1, "immediate")
	}
	return ref, nil
}

func coverFoldGrants(ctx context.Context, tx *sql.Tx, session string, first, past int, startRef, endRef string) error {
	_, err := tx.ExecContext(ctx, `UPDATE history_fold_grants SET body=NULL,reason='covered'
	    WHERE session=? AND first<? AND past>? AND reason='' AND (start_ref<>? OR end_ref<>?)`, session, past, first, startRef, endRef)
	return err
}

func saveFold(ctx context.Context, tx *sql.Tx, session string, ttl time.Duration, now time.Time, f FoldSubmission, body string, deadline sql.NullInt64, h hash.Hash, scratch []byte) (string, sql.NullInt64, error) {
	// The brackets wrap the stored source and are not part of the replaced items.
	if maxBytes := len(body) - 3; f.MessageBytes > maxBytes {
		return "", sql.NullInt64{}, fmt.Errorf("fold summary must be smaller than the selected original items: encoded fold is %d bytes, maximum %d; shorten the summary or topic and retry the same range", f.MessageBytes, maxBytes)
	}
	if ttl > 0 {
		limit := now.Add(ttl).UnixMicro()
		if !deadline.Valid || limit < deadline.Int64 {
			deadline = sql.NullInt64{Int64: limit, Valid: true}
		}
	} else {
		deadline = sql.NullInt64{}
	}
	ref, err := originalRef(ctx, h, scratch, session, Original{Kind: "history_block", Text: body})
	if err != nil {
		return "", sql.NullInt64{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM archive_entries WHERE session=? AND ref=? AND expires<=?`, session, ref, now.UnixMicro()); err != nil {
		return "", sql.NullInt64{}, err
	}
	var retained sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT expires FROM archive_entries WHERE session=? AND ref=? AND kind='history_block'`, session, ref).Scan(&retained)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.ExecContext(ctx, `INSERT INTO archive_entries(session,ref,kind,body,expires) VALUES (?,?,'history_block',?,?)`, session, ref, body, deadline)
		retained = deadline
	case err == nil && ttl == 0 && retained.Valid:
		_, err = tx.ExecContext(ctx, `UPDATE archive_entries SET expires=NULL WHERE session=? AND ref=?`, session, ref)
		retained = sql.NullInt64{}
	}
	if err != nil {
		return "", sql.NullInt64{}, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO history_summaries(session,ref,topic,summary,start_ref,end_ref) VALUES (?,?,?,?,?,?)`, session, ref, f.Topic, f.Summary, f.StartRef, f.EndRef)
	if err == nil && f.auditOriginal != ([sha256.Size]byte{}) {
		_, err = tx.ExecContext(ctx, `INSERT INTO history_summary_audits(session,start_ref,end_ref,original_hash) VALUES (?,?,?,?)`,
			session, f.StartRef, f.EndRef, f.auditOriginal[:])
	}
	if err == nil && f.DeferApply {
		_, err = tx.ExecContext(ctx, `INSERT INTO history_pending_folds(session,start_ref,end_ref,submitted_at) VALUES (?,?,?,?)`,
			session, f.StartRef, f.EndRef, now.UnixMicro())
	}
	return ref, retained, err
}

// Older releases kept IDs beside mutable staging rows. Import any still-live
// ranges on upgrade, including their original JSON separators and source TTL.
func migrateFoldGrants(tx *sql.Tx) error {
	if _, err := tx.Exec(foldGrantSchema); err != nil {
		return err
	}
	var old bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='history_offer_ids')`).Scan(&old); err != nil || !old {
		return err
	}
	now := time.Now()
	_, err := tx.Exec(`WITH spans AS (
	    SELECT i.*, (SELECT CASE WHEN sum(past-first)=i.past-i.first AND min(length(body))>0
	      THEN '[' || group_concat(CASE WHEN first=i.first THEN CAST(body AS TEXT) ELSE CAST(separator AS TEXT)||CAST(body AS TEXT) END, '') || ']' END
	      FROM (SELECT first,past,body,separator FROM history_offers WHERE session=i.session AND first>=i.first AND past<=i.past AND (expires IS NULL OR expires>?1) ORDER BY first)) AS body,
	      (SELECT min(expires) FROM history_offers WHERE session=i.session AND first>=i.first AND past<=i.past) AS source_expiry
	    FROM history_offer_ids i)
	    INSERT OR IGNORE INTO history_fold_grants(session,id,first,past,start_ref,end_ref,body,batch,expires,source_expiry)
	    SELECT session,id,first,past,start_ref,end_ref,body,'',min(?2,coalesce(source_expiry,?2)),source_expiry FROM spans WHERE body IS NOT NULL`,
		now.UnixMicro(), now.Add(foldGrantTTL).UnixMicro())
	if err != nil {
		return err
	}
	_, err = tx.Exec(`DROP TRIGGER IF EXISTS history_offer_removed; DROP TABLE history_offer_ids`)
	return err
}
