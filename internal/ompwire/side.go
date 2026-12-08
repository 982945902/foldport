package ompwire

import "strings"

// SidePurpose decodes the bounded label embedded in an OMP side request's
// upstream routing identity. Older identities carry only a hash.
func SidePurpose(session string) string {
	id, ok := strings.CutPrefix(session, "omp-side-")
	if !ok {
		return ""
	}
	for _, purpose := range [...]string{"composer-prediction", "recap", "task-completion-probe", "other"} {
		if key, ok := strings.CutPrefix(id, purpose+"-"); ok && len(key) == 48 && strings.Trim(key, "0123456789abcdef") == "" {
			return purpose
		}
	}
	return "unknown"
}
