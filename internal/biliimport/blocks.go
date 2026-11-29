package biliimport

import (
	"bytes"
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
)

type block struct {
	ID        string   `json:"blockId"`
	Summary   *string  `json:"summary"`
	Direct    []string `json:"directMessageIds"`
	Effective []string `json:"effectiveMessageIds"`
	Children  []string `json:"directBlockIds"`
}

type view struct {
	Text  *string `json:"text"`
	Count *int    `json:"count"`
}

func decodeView(data []byte) (view, error) {
	var v view
	if err := object(data, &v); err != nil || v.Text == nil || v.Count == nil || *v.Count < 0 {
		return view{}, errors.New("invalid block snapshot")
	}
	return v, nil
}

func (r *reader) blocks() error {
	inline := "NULL"
	hasInline, err := r.column("blocks", "summary_bytes")
	if err != nil {
		return err
	}
	if hasInline {
		inline = "summary_bytes"
	}
	known := make(map[string]bool)
	err = r.each(`SELECT block_id, payload_json, summary_hash, one_hash, `+inline+` FROM blocks WHERE session_id=? ORDER BY ord, block_id`, func(rows *sql.Rows) error {
		var id, fullHash string
		var payload, inlineBytes []byte
		var oneHash sql.NullString
		if err := rows.Scan(&id, &payload, &fullHash, &oneHash, &inlineBytes); err != nil {
			return err
		}
		var b block
		if err := object(payload, &b); err != nil {
			return err
		}
		if !blockRef.MatchString(id) || b.ID != id || b.Summary == nil || b.Effective == nil || b.Direct == nil || b.Children == nil {
			return errors.New("invalid compression block metadata")
		}
		if err := r.emit(id, "summary", *b.Summary); err != nil {
			return err
		}
		if err := r.emit(id+":metadata", "block-record", string(payload)); err != nil {
			return err
		}
		known[id] = true
		r.stats.Blocks++
		fullBytes, err := r.blob(fullHash)
		if err != nil {
			return err
		}
		if inlineBytes != nil && !bytes.Equal(inlineBytes, fullBytes) {
			return errors.New("inline and CAS copies of block snapshot disagree")
		}
		full, err := decodeView(fullBytes)
		if err != nil {
			return err
		}
		var one []byte
		if oneHash.Valid {
			one, err = r.blob(oneHash.String)
			if err != nil {
				return err
			}
		}
		// The unified planner uses a copy of the summary with count zero as
		// a sentinel for records imported without a compression-time snapshot.
		placeholder := one == nil && *full.Count == 0 && *full.Text == *b.Summary
		if !placeholder {
			if err := r.emitViews(id, full, one); err != nil {
				return err
			}
		}
		return r.blockMembers(b, placeholder)
	})
	if err != nil {
		return err
	}
	return r.orphans(known)
}

func (r *reader) emitViews(id string, full view, one []byte) error {
	if err := r.emit(id+":full", "original", *full.Text); err != nil {
		return err
	}
	r.stats.FullViews++
	if one != nil {
		v, err := decodeView(one)
		if err != nil {
			return err
		}
		if err := r.emit(id+":one", "original", *v.Text); err != nil {
			return err
		}
		r.stats.OneViews++
	}
	return nil
}

func (r *reader) blockMembers(b block, reconstruct bool) error {
	type member struct {
		ID     string `json:"raw_id"`
		Record string `json:"record,omitempty"`
	}
	members := make([]member, 0, len(b.Effective))
	var rows []messageRow
	for _, id := range b.Effective {
		if id == "" {
			return errors.New("empty effective message id in block")
		}
		m := member{ID: id}
		if row := r.unique[id]; row.hash != "" {
			m.Record = sequenceRef(row.seq)
			if reconstruct {
				rows = append(rows, row)
			}
		}
		members = append(members, m)
	}
	data, err := json.Marshal(members)
	if err != nil {
		return err
	}
	if err := r.emit(b.ID+":members", "block-members", string(data)); err != nil {
		return err
	}
	if !reconstruct {
		return nil
	}
	if len(rows) != len(members) || len(rows) == 0 {
		r.stats.MissingFullViews++
		return nil
	}
	// Match collectBlockContent(full) ordering and formatting. Refuse to
	// present a partial join or a guessed generation as the original block.
	slices.SortFunc(rows, func(a, b messageRow) int { return cmp.Compare(a.seq, b.seq) })
	var out strings.Builder
	for i, row := range rows {
		if i > 0 && row.seq == rows[i-1].seq {
			return errors.New("duplicate effective message in block")
		}
		body, err := r.blob(row.hash)
		if err != nil {
			return err
		}
		var m message
		if err := object(body, &m); err != nil {
			return err
		}
		if i != 0 {
			out.WriteString("\n\n")
		}
		out.WriteByte('[')
		out.WriteString(m.Role)
		if m.ToolName != "" && m.Kind != "text" {
			out.WriteString(" • ")
			out.WriteString(m.ToolName)
		}
		out.WriteString("]\n")
		if m.Text != nil {
			out.WriteString(*m.Text)
		}
	}
	if err := r.emit(b.ID+":full", "reconstructed", out.String()); err != nil {
		return err
	}
	r.stats.ReconstructedViews++
	return nil
}

func (r *reader) orphans(known map[string]bool) error {
	emit := func(id string, full, one []byte) error {
		if !blockRef.MatchString(id) {
			return errors.New("invalid orphan block id")
		}
		if known[id] {
			return nil // Current block > orphan_blocks > legacy orphans_json.
		}
		v, err := decodeView(full)
		if err != nil {
			return err
		}
		if bytes.Equal(bytes.TrimSpace(one), []byte("null")) {
			one = nil
		}
		if err := r.emitViews(id, v, one); err != nil {
			return err
		}
		known[id] = true
		r.stats.OrphanBlocks++
		return nil
	}
	hasRows, err := r.column("orphan_blocks", "block_id")
	if err != nil {
		return err
	}
	if hasRows {
		err := r.each(`SELECT block_id, full_json, one_json FROM orphan_blocks WHERE session_id=? ORDER BY block_id`, func(rows *sql.Rows) error {
			var id string
			var full, one []byte
			if err := rows.Scan(&id, &full, &one); err != nil {
				return err
			}
			return emit(id, full, one)
		})
		if err != nil {
			return err
		}
	}
	hasColumn, err := r.column("sessions", "orphans_json")
	if err != nil || !hasColumn {
		return err
	}
	var data []byte
	if err := r.tx.QueryRowContext(r.ctx, `SELECT orphans_json FROM sessions WHERE session_id=?`, r.session).Scan(&data); err != nil || len(data) == 0 {
		return err
	}
	var entries map[string]struct{ Full, One json.RawMessage }
	if err := object(data, &entries); err != nil {
		return err
	}
	for _, id := range slices.Sorted(maps.Keys(entries)) {
		v := entries[id]
		if err := emit(id, v.Full, v.One); err != nil {
			return err
		}
	}
	return nil
}
