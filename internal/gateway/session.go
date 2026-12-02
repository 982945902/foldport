package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

func validateGroups(names []string, preferred string) (map[string]bool, error) {
	groups := make(map[string]bool, len(names))
	for _, name := range names {
		if !validName.MatchString(name) || groups[name] {
			return nil, fmt.Errorf("invalid or duplicate storage group %q", name)
		}
		groups[name] = true
	}
	if len(groups) == 0 || (preferred != "" && !groups[preferred]) {
		return nil, errors.New("declare storage_groups and choose an existing default_storage_group")
	}
	return groups, nil
}

type Selection struct {
	Session   string `json:"-"`
	Group     string `json:"group"`
	Profile   string `json:"profile"`
	Exclusive bool   `json:"exclusive,omitempty"`
}

func sessionID(h http.Header) string {
	// Extensionless OMP children may carry an upstream routing ID shared with
	// their parent. It must never select or create a local archive binding.
	if h.Get("X-Foldport-Stateless") == "1" {
		return ""
	}
	if s := strings.TrimSpace(h.Get("X-Foldport-Session")); s != "" {
		return s
	}
	if h.Get("X-Bili-Plugin") != "" {
		if s := strings.TrimSpace(h.Get("X-Bili-Plugin-Conversation")); s != "" {
			return s
		}
	}
	for _, k := range []string{"X-OpenCode-Session-Id", "X-Conversation-Id", "X-Session-Id", "Session-Id", "Session_Id"} {
		if s := strings.TrimSpace(h.Get(k)); s != "" {
			return s
		}
	}
	return ""
}

// New sessions use rendezvous hashing unless a group is selected explicitly.
// Persisted bindings take precedence when the configured group set changes.
func (g *generation) chooseGroup(id string) string {
	if g.defaultGroup != "" {
		return g.defaultGroup
	}
	var best [sha256.Size]byte
	var group string
	for name := range g.groups {
		score := sha256.Sum256([]byte(id + "\x00" + name))
		if group == "" || bytes.Compare(score[:], best[:]) > 0 {
			group, best = name, score
		}
	}
	return group
}

func sessionDigest(id string) string {
	digest := sha256.Sum256([]byte(id))
	return hex.EncodeToString(digest[:])
}

func sessionBindingPath(dir, key string) string {
	return filepath.Join(dir, "sessions", key[:2], key+".json")
}

func (g *generation) selectSession(dir string, h http.Header, settings profileSettings) (Selection, int, error) {
	id, group, profile := sessionID(h), h.Get("X-Foldport-Storage-Group"), h.Get("X-Foldport-Profile")
	if len(id) > 1024 || (group != "" && !g.groups[group]) {
		return Selection{}, 400, errors.New("unknown storage group or oversized session ID")
	}
	var key, managed string
	if id != "" {
		key = sessionDigest(id)
		managed = settings.Sessions[key]
		if managed == "" {
			managed = settings.Global
		}
	}
	if profile != "" && g.profiles[profile] == nil {
		if managed == "" {
			return Selection{}, 400, errors.New("unknown profile")
		}
		profile = ""
	}
	s := Selection{Session: id, Group: group, Profile: profile}
	if s.Group == "" {
		s.Group = g.chooseGroup(id)
	}
	if s.Profile == "" {
		s.Profile = g.defaultProfile
	}
	if id == "" {
		return s, 0, nil
	}
	path := sessionBindingPath(dir, key)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		err = writeState(path, s, true)
		if err == nil {
			if managed != "" {
				s.Profile = managed
			}
			return s, 0, nil
		}
		if errors.Is(err, os.ErrExist) {
			data, err = os.ReadFile(path)
		}
	}
	if err != nil {
		return s, 500, fmt.Errorf("read or create session binding: %w", err)
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return s, 500, fmt.Errorf("invalid session binding: %w", err)
	}
	if !g.groups[s.Group] || (group != "" && group != s.Group) {
		return s, 409, fmt.Errorf("session is bound to storage group %q", s.Group)
	}
	if managed != "" {
		s.Profile = managed
		return s, 0, nil
	}
	if profile != "" && s.Profile != profile {
		s.Profile = profile
		if err := writeState(path, s, false); err != nil {
			return s, 500, err
		}
	}
	if g.profiles[s.Profile] == nil {
		return s, 409, fmt.Errorf("session profile %q is unavailable, select an active profile", s.Profile)
	}
	return s, 0, nil
}

// A hard link publishes the first binding without replacing a concurrent winner.
// Later writes atomically replace the file.
func writeState(path string, value any, first bool) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".binding-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(value)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if first {
		err = os.Link(f.Name(), path)
	} else {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
