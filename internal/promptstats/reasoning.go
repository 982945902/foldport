package promptstats

import (
	"bytes"
	"encoding/json"
	"errors"

	"foldport/internal/ompwire"
)

// ReasoningStats measures the wire bytes of reasoning items in a Responses request.
type ReasoningStats struct {
	Count          int `json:"count"`
	Bytes          int `json:"bytes"`
	EncryptedBytes int `json:"encryptedBytes"`
}

// MeasureReasoning counts direct reasoning items in the request's input array.
// Bytes includes each whole item as sent, excluding surrounding array whitespace
// and delimiters. EncryptedBytes includes the string's wire bytes between its
// quotes, including any JSON escapes. The input and ciphertext are left intact.
func MeasureReasoning(body []byte) (ReasoningStats, error) {
	var input []byte
	if !ompwire.Children(bytes.TrimSpace(body), '{', func(key string, _ int, value []byte) {
		if key == "input" {
			input = value
		}
	}) {
		return ReasoningStats{}, errors.New("invalid Responses request JSON object")
	}
	var stats ReasoningStats
	if len(input) == 0 || input[0] != '[' {
		return stats, nil
	}
	if !ompwire.Children(input, '[', func(_ string, _ int, item []byte) {
		if item[0] != '{' {
			return
		}
		var kind, encrypted []byte
		if !ompwire.Children(item, '{', func(key string, _ int, value []byte) {
			switch key {
			case "type":
				kind = value
			case "encrypted_content":
				encrypted = value
			}
		}) || !isReasoningType(kind) {
			return
		}
		stats.AddItem(item, encrypted)
	}) {
		return ReasoningStats{}, errors.New("invalid Responses input array")
	}
	return stats, nil
}

// AddItem accounts for a classified reasoning item without retaining its payload.
func (s *ReasoningStats) AddItem(item, encrypted []byte) {
	s.Count++
	s.Bytes += len(item)
	if len(encrypted) >= 2 && encrypted[0] == '"' {
		s.EncryptedBytes += len(encrypted) - 2
	}
}

func isReasoningType(raw []byte) bool {
	if bytes.Equal(raw, []byte(`"reasoning"`)) {
		return true
	}
	if len(raw) == 0 || raw[0] != '"' || bytes.IndexByte(raw, '\\') < 0 {
		return false
	}
	var kind string
	return json.Unmarshal(raw, &kind) == nil && kind == "reasoning"
}
