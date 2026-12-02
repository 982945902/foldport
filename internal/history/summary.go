package history

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
)

const header = "[Foldport history fold: "

func markerRef(text string) string {
	s, ok := strings.CutPrefix(text, header)
	if !ok {
		return ""
	}
	ref, _, ok := strings.Cut(s, "]\n")
	if !ok || len(ref) != 25 || !strings.HasPrefix(ref, "fp_") {
		return ""
	}
	var digest [16]byte
	if n, err := base64.RawURLEncoding.Strict().Decode(digest[:], []byte(ref[3:])); err != nil || n != len(digest) {
		return ""
	}
	return ref
}

// IsSummary recognizes Foldport's history header in plain message text.
func IsSummary(text string) bool { return markerRef(text) != "" }

// SummaryRef accepts only the two-field assistant envelope emitted by Project.
// A ref identifies data within the caller's store and session only.
func SummaryRef(raw json.RawMessage) string {
	ref, _ := SummaryContent(raw)
	return ref
}

// SummaryContent returns the archive reference and text of a projected fold.
func SummaryContent(raw json.RawMessage) (string, string) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) != 2 {
		return "", ""
	}
	role, _ := stringField(fields["role"])
	if role != "assistant" {
		return "", ""
	}
	text, _ := stringField(fields["content"])
	ref := markerRef(text)
	if ref == "" {
		return "", ""
	}
	return ref, text[len(header)+len(ref)+len("]\n"):]
}

// Give the opening and most recent question, a call/result and the final
// answer room in the digest. Present the selected excerpts in original order.
func summaryMessage(ref string, items []item, budget, originalBytes int) []byte {
	lastUser, call, result, answer := -1, -1, -1, -1
	for i, it := range items {
		switch it.kind {
		case "user":
			lastUser = i
		case "result":
			result = i
		case "assistant":
			answer = i
		}
	}
	if result >= 0 {
		for i := result - 1; i >= 0; i-- {
			if items[i].kind == "call" && items[i].callID == items[result].callID {
				call = i
				break
			}
		}
	}
	indexes := []int{0, lastUser, call, result, answer}
	slices.Sort(indexes)
	indexes = slices.Compact(indexes)
	var b strings.Builder
	for i, idx := range indexes {
		if idx < 0 || items[idx].excerpt == "" {
			continue
		}
		share := (budget - b.Len()) / (len(indexes) - i)
		label := items[idx].kind + ": "
		if b.Len() != 0 {
			label = "\n" + label
		}
		if share <= len(label) {
			continue
		}
		b.WriteString(label)
		b.WriteString(bounded(items[idx].excerpt, share-len(label)))
	}
	text := header + ref + "]\n"
	excerpt := b.String()
	for {
		message, _ := json.Marshal(struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		}{"assistant", text + excerpt})
		if len(message) < originalBytes {
			return message
		}
		if len(excerpt) == 0 {
			return nil
		}
		excerpt = bounded(excerpt, len(excerpt)/2)
	}
}
