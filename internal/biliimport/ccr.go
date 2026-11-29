package biliimport

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
)

type ccrStore struct {
	Version      int                        `json:"version"`
	Slim         int                        `json:"ccrSlim"`
	ByRef        map[string]json.RawMessage `json:"byRef"`
	ByHash       map[string]string          `json:"byHash"`
	OrphanByHash map[string]string          `json:"orphanByHash"`
}

// retrieveByRef indexes the CCR store's own key, independently of the mutable
// message-ref ledger. Do not re-key it using rawId, messages.ref, or seq.
func (r *reader) ccr(column sql.NullString) error {
	if !column.Valid {
		var count int
		if err := r.tx.QueryRowContext(r.ctx, `SELECT COUNT(*) FROM ccr_entries WHERE session_id=?`, r.session).Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return errors.New("CCR rows lack their session envelope")
		}
		return nil
	}
	var store ccrStore
	if err := object([]byte(column.String), &store); err != nil {
		return err
	}
	if store.Version != 1 || store.ByRef == nil {
		return errors.New("invalid CCR envelope")
	}
	var leftovers map[string]string
	switch store.Slim {
	case 0:
		if store.ByHash == nil {
			return errors.New("missing legacy CCR byHash object")
		}
		used := make(map[string]bool)
		for _, ref := range slices.Sorted(maps.Keys(store.ByRef)) {
			hash, err := originalHash(ref, store.ByRef[ref])
			if err != nil {
				return err
			}
			if hash == "" {
				r.stats.CCRStubs++
				continue
			}
			body, ok := store.ByHash[hash]
			if !ok || !validDigest(hash, []byte(body)) {
				return errors.New("missing or corrupt legacy CCR original")
			}
			if err := r.emitCCR(ref, body, store.ByRef[ref]); err != nil {
				return err
			}
			used[hash] = true
			r.stats.CCRRefs++
		}
		for h := range used {
			delete(store.ByHash, h)
		}
		leftovers = store.ByHash
	case 1:
		err := r.each(`SELECT ccr_key, content_hash, orig_hash FROM ccr_entries WHERE session_id=? ORDER BY ord`, func(rows *sql.Rows) error {
			var ref, metaHash string
			var orig sql.NullString
			if err := rows.Scan(&ref, &metaHash, &orig); err != nil {
				return err
			}
			var pointer struct {
				Hash string `json:"hash"`
			}
			if err := object(store.ByRef[ref], &pointer); err != nil || pointer.Hash != metaHash {
				return errors.New("slim CCR ledger and envelope disagree")
			}
			delete(store.ByRef, ref)
			metadata, err := r.blob(metaHash)
			if err != nil {
				return err
			}
			hash, err := originalHash(ref, metadata)
			if err != nil {
				return err
			}
			if !orig.Valid || (hash != "" && hash != orig.String) {
				return errors.New("missing or inconsistent CCR original digest")
			}
			body, err := r.blob(orig.String)
			if err != nil {
				return err
			}
			if hash == "" {
				if len(body) != 0 {
					return errors.New("hashless CCR stub has an original")
				}
				r.stats.CCRStubs++
				return nil
			}
			if err := r.emitCCR(ref, string(body), metadata); err != nil {
				return err
			}
			r.stats.CCRRefs++
			return nil
		})
		if err != nil {
			return err
		}
		if len(store.ByRef) != 0 {
			return errors.New("missing rows declared by slim CCR envelope")
		}
		leftovers = store.OrphanByHash
	default:
		return errors.New("unknown CCR envelope version")
	}
	for _, hash := range slices.Sorted(maps.Keys(leftovers)) {
		body := leftovers[hash]
		if !validDigest(hash, []byte(body)) {
			return errors.New("corrupt unreferenced CCR original")
		}
		if err := r.emit("bili:ccr:"+hash, "ccr", body); err != nil {
			return err
		}
		r.stats.CCROrphanBodies++
	}
	return nil
}

// Preserve the branch's command → tool name → kind search title. The original
// keeps its public message ref, including when an older import is refreshed.
func (r *reader) emitCCR(ref, body string, metadata []byte) error {
	var m struct {
		Command, ToolName *string
		Kind              string
	}
	if err := json.Unmarshal(metadata, &m); err != nil {
		return err
	}
	title := m.Kind
	if m.Command != nil {
		title = *m.Command
	} else if m.ToolName != nil {
		title = *m.ToolName
	}
	if err := r.emit(ref, "ccr", body); err != nil {
		return err
	}
	return r.emit(ref+":ccr-title", "ccr-title", title)
}

func originalHash(ref string, metadata []byte) (string, error) {
	if !messageRef.MatchString(ref) {
		return "", errors.New("invalid CCR message reference")
	}
	if bytes.Equal(bytes.TrimSpace(metadata), []byte("null")) {
		return "", nil // A fork receipt stub, not an empty original.
	}
	var entry struct {
		Hash  *string `json:"hash"`
		RawID string  `json:"rawId"`
		Kind  string  `json:"kind"`
	}
	if err := object(metadata, &entry); err != nil {
		return "", err
	}
	if entry.Hash == nil {
		return "", nil
	}
	if !digest.MatchString(*entry.Hash) || entry.RawID == "" || entry.Kind == "" {
		return "", errors.New("invalid CCR entry metadata")
	}
	return *entry.Hash, nil
}
