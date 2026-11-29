package biliimport

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"unicode/utf8"
)

type messageRow struct {
	seq  int64
	hash string
}

type message struct {
	ID            string          `json:"id"`
	Role          string          `json:"role"`
	Kind          string          `json:"contentType"`
	Text          *string         `json:"text"`
	ToolName      string          `json:"toolName"`
	ImageBase64   json.RawMessage `json:"imageBase64"`
	ImageMIMEType string          `json:"imageMediaType"`
}

func sequenceRef(seq int64) string { return "bili:message:" + strconv.FormatInt(seq, 10) }

func (r *reader) refs() error {
	return r.each(`SELECT raw_id, ref FROM refs WHERE session_id=? ORDER BY ord`, func(rows *sql.Rows) error {
		var raw, ref string
		if err := rows.Scan(&raw, &ref); err != nil {
			return err
		}
		if raw == "" || !utf8.ValidString(raw) || (!messageRef.MatchString(ref) && ref != "BLOCKED") {
			return errors.New("invalid message ledger row")
		}
		r.stats.LedgerRefs++
		r.byRaw[raw] = ref
		if ref == "BLOCKED" {
			r.stats.BlockedRefs++
		} else if _, claimed := r.byRef[ref]; !claimed {
			r.byRef[ref] = raw
		}
		return nil
	})
}

func (r *reader) mediaObjects() error {
	present, err := r.column("message_media", "media_hash")
	if err != nil || !present {
		return err
	}
	return r.each(`SELECT seq, media_hash FROM message_media WHERE session_id=? ORDER BY seq, media_hash`, func(rows *sql.Rows) error {
		var seq int64
		var hash string
		if err := rows.Scan(&seq, &hash); err != nil {
			return err
		}
		ref := "bili:media:" + hash
		if !r.claimed[ref] {
			body, err := r.blob(hash)
			if err != nil {
				return err
			}
			if err := r.emit(ref, "media-base64", string(body)); err != nil {
				return err
			}
			r.stats.MediaObjects++
		}
		r.media[seq] = append(r.media[seq], hash)
		r.stats.MediaLinks++
		return nil
	})
}

var mediaURL = regexp.MustCompile(`data:([a-zA-Z0-9.+/\-]+);base64,\{\$media:([0-9a-f]{64})\}`)

func (r *reader) mediaLinks(seq int64, retired bool, m message, body []byte) error {
	// A quoted data-URL marker can be another message's data. Only the typed
	// image slot or a media ownership row authorizes reading a CAS object.
	owned := r.media[seq]
	delete(r.media, seq)
	if len(owned) == 0 && !bytes.HasPrefix(m.ImageBase64, []byte("{")) {
		return nil
	}
	type link struct {
		Ref  string `json:"ref"`
		MIME string `json:"mime,omitempty"`
	}
	links := make([]link, len(owned))
	for i, h := range owned {
		links[i].Ref = "bili:media:" + h
	}
	for _, match := range mediaURL.FindAllSubmatch(body, -1) {
		if i := slices.Index(owned, string(match[2])); i >= 0 {
			links[i].MIME = string(match[1])
		}
	}
	if bytes.HasPrefix(m.ImageBase64, []byte("{")) {
		var slot struct { Hash string `json:"$media"` }
		if err := object(m.ImageBase64, &slot); err != nil {
			return err
		}
		i := slices.Index(owned, slot.Hash)
		if i < 0 {
			if !retired || !digest.MatchString(slot.Hash) {
				return errors.New("message image lacks an owned media object")
			}
			ref := "bili:media:" + slot.Hash
			if !r.claimed[ref] {
				data, err := r.blob(slot.Hash)
				if errors.Is(err, sql.ErrNoRows) {
					r.stats.MissingRetiredMedia++
					if len(links) == 0 {
						return nil
					}
				} else if err != nil {
					return err
				} else {
					if err := r.emit(ref, "media-base64", string(data)); err != nil {
						return err
					}
					r.stats.MediaObjects++
				}
			}
			if r.claimed[ref] {
				i = len(links)
				links = append(links, link{Ref: ref})
				r.stats.RecoveredRetiredMedia++
			}
		}
		if i >= 0 && m.ImageMIMEType != "" {
			links[i].MIME = m.ImageMIMEType
		}
	}
	data, err := json.Marshal(links)
	if err != nil {
		return err
	}
	return r.emit(sequenceRef(seq)+":media", "media-links", string(data))
}

func (r *reader) messages() error {
	retired := "0"
	hasRetired, err := r.column("messages", "retired_at")
	if err != nil {
		return err
	}
	if hasRetired {
		retired = "retired_at IS NOT NULL"
	}
	err = r.each(`SELECT seq, msg_id, role, kind, content_hash, `+retired+` FROM messages WHERE session_id=? ORDER BY seq`, func(rows *sql.Rows) error {
		var row messageRow
		var id, role, kind string
		var retired bool
		if err := rows.Scan(&row.seq, &id, &role, &kind, &row.hash, &retired); err != nil {
			return err
		}
		body, err := r.blob(row.hash)
		if err != nil {
			return err
		}
		var m message
		if err := object(body, &m); err != nil {
			return err
		}
		if row.seq < 0 || id == "" || m.ID != id || role == "" || m.Role != role || kind == "" || (kind != m.Kind && !(m.Kind == "" && kind == "message")) {
			return errors.New("message payload and row identity or type disagree")
		}
		// Preserve the exact serialized source record, including tool metadata,
		// raw protocol sidecars and split-media pointers, for every generation.
		if err := r.emit(sequenceRef(row.seq), "message-record", string(body)); err != nil {
			return err
		}
		if err := r.mediaLinks(row.seq, retired, m, body); err != nil {
			return err
		}
		r.stats.MessageRows++
		if _, exists := r.unique[id]; exists {
			r.unique[id] = messageRow{}
		} else {
			r.unique[id] = row
		}
		if retired {
			r.stats.RetiredMessages++
			return nil
		}
		if r.live[id] {
			return errors.New("ambiguous live message identity")
		}
		r.live[id] = true
		ref := r.byRaw[id]
		if r.byRef[ref] != id || m.Text == nil {
			return nil
		}
		if r.claimed[ref] {
			r.stats.CCRShadowedMessages++
			return nil
		}
		if err := r.emit(ref, "message", *m.Text); err != nil {
			return err
		}
		r.stats.MessageRefs++
		return nil
	})
	if err != nil {
		return err
	}
	if len(r.media) != 0 {
		return errors.New("media mapping refers to a missing message")
	}
	// Some current ledger entries survive retirement of their message row.
	// Its text remains provable only when the raw ID identifies one record.
	for _, ref := range slices.Sorted(maps.Keys(r.byRef)) {
		id := r.byRef[ref]
		row := r.unique[id]
		if r.claimed[ref] || r.live[id] || row.hash == "" {
			continue
		}
		body, err := r.blob(row.hash)
		if err != nil {
			return err
		}
		var m message
		if err := object(body, &m); err != nil {
			return err
		}
		if m.Text != nil {
			if err := r.emit(ref, "message", *m.Text); err != nil {
				return err
			}
			r.stats.MessageRefs++
			r.stats.RetiredMessageRefs++
		}
	}
	return nil
}
