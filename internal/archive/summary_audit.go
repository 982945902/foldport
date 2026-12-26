package archive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"time"
)

const summaryAuditSchema = `
CREATE TABLE IF NOT EXISTS history_summary_audits (
    session TEXT NOT NULL, start_ref TEXT NOT NULL, end_ref TEXT NOT NULL, original_hash BLOB NOT NULL,
    PRIMARY KEY(session,start_ref,end_ref)
);
CREATE TRIGGER IF NOT EXISTS history_summary_audit_removed AFTER DELETE ON history_summaries BEGIN
    DELETE FROM history_summary_audits WHERE session=OLD.session AND start_ref=OLD.start_ref AND end_ref=OLD.end_ref;
END;`

// HistoryOfferAuditSource reads bounded input for a live, uncovered offer.
// The commit path independently verifies the grant and owns error reporting.
func (s *Store) HistoryOfferAuditSource(ctx context.Context, session, id string, maxBytes int) string {
	if !validHistoryOfferID(id) || session == "" {
		return ""
	}
	var source string
	if err := s.db.QueryRowContext(ctx, `SELECT g.body FROM history_fold_grants g
	    WHERE g.session=? AND g.id=? AND g.expires>? AND g.reason='' AND length(CAST(g.body AS BLOB)) BETWEEN 3 AND ?
	      AND (g.source_expiry IS NULL OR g.source_expiry>?3)
	      AND NOT EXISTS(SELECT 1 FROM history_summaries s JOIN archive_entries e
	          ON e.session=s.session AND e.ref=s.ref AND e.kind='history_block'
	          WHERE s.session=g.session AND s.start_ref=g.start_ref AND s.end_ref=g.end_ref
	          AND (e.expires IS NULL OR e.expires>?3))`, session, id, time.Now().UnixMicro(), maxBytes).Scan(&source); err != nil {
		return ""
	}
	return source
}

// HistoryRangeAuditSource is the preflight for legacy range submissions. The
// staged fragments must be live, contiguous and small enough before assembly.
func (s *Store) HistoryRangeAuditSource(ctx context.Context, session, start, end string, maxBytes int) string {
	var source string
	if err := s.db.QueryRowContext(ctx, `WITH span AS (
	    SELECT a.first,b.past FROM history_offers a JOIN history_offers b ON a.session=b.session
	    WHERE a.session=?1 AND a.start_ref=?2 AND b.end_ref=?3 AND a.first<=b.first
	      AND NOT EXISTS(SELECT 1 FROM history_summaries s JOIN archive_entries e
	        ON e.session=s.session AND e.ref=s.ref AND e.kind='history_block'
	        JOIN history_offers l ON l.session=s.session AND l.start_ref=s.start_ref
	        JOIN history_offers r ON r.session=s.session AND r.end_ref=s.end_ref
	        WHERE s.session=?1 AND l.first<b.past AND r.past>a.first AND (e.expires IS NULL OR e.expires>?4))
	), fragments AS (
	    SELECT o.first,o.past,CAST(o.body AS TEXT) AS body,CASE WHEN o.first=span.first THEN '' ELSE CAST(o.separator AS TEXT) END AS separator
	    FROM span JOIN history_offers o ON o.session=?1 AND o.first>=span.first AND o.past<=span.past
	    WHERE o.expires IS NULL OR o.expires>?4
	), eligible AS (
	    SELECT sum(past-first) FROM fragments HAVING sum(past-first)=(SELECT past-first FROM span)
	      AND sum(length(CAST(body AS BLOB))+length(CAST(separator AS BLOB)))+2<=?5 AND min(length(body))>0
	)
	SELECT '[' || group_concat(separator || body, '' ORDER BY first) || ']' FROM fragments WHERE EXISTS(SELECT 1 FROM eligible)`,
		session, start, end, time.Now().UnixMicro(), maxBytes).Scan(&source); err != nil {
		return ""
	}
	return source
}

// RecordAudit retains the original submission identity for idempotent retries.
func (f *FoldSubmission) RecordAudit(original, audited string, messageBytes int) {
	f.auditOriginal = sha256.Sum256([]byte(original))
	f.Summary, f.MessageBytes = audited, messageBytes
}

func (f FoldSubmission) matchesAudit(originalHash []byte) bool {
	if len(originalHash) != sha256.Size {
		return false
	}
	submitted := f.auditOriginal
	if submitted == ([sha256.Size]byte{}) {
		submitted = sha256.Sum256([]byte(f.Summary))
	}
	return bytes.Equal(originalHash, submitted[:])
}
