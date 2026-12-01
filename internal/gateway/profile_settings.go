package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const profileSettingsEndpoint = "/_foldport/profiles"

var profileSessionKey = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Each published settings value owns an immutable Sessions map.
type profileSettings struct {
	Global   string            `json:"global"`
	Sessions map[string]string `json:"sessions,omitempty"`
}

func loadProfileSettings(state string) (profileSettings, error) {
	var settings profileSettings
	data, err := os.ReadFile(filepath.Join(state, "profile-settings.json"))
	if errors.Is(err, os.ErrNotExist) {
		return settings, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &settings)
	}
	if err != nil {
		return settings, fmt.Errorf("read profile settings: %w", err)
	}
	return settings, nil
}

func (p profileSettings) validate(g *generation) error {
	if p.Global != "" && g.profiles[p.Global] == nil {
		return fmt.Errorf("global profile override %q is unavailable", p.Global)
	}
	for key, profile := range p.Sessions {
		if !profileSessionKey.MatchString(key) || g.profiles[profile] == nil {
			return fmt.Errorf("invalid session profile override %q for %q", profile, key)
		}
	}
	return nil
}

func localAdminRequest(r *http.Request) bool {
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	host := r.Host
	if name, _, splitErr := net.SplitHostPort(host); splitErr == nil {
		host = name
	}
	return err == nil && net.ParseIP(remote).IsLoopback() &&
		(host == "localhost" || net.ParseIP(strings.Trim(host, "[]")).IsLoopback()) && r.Header.Get("Origin") == ""
}

func (s *Server) serveProfileSettings(w http.ResponseWriter, r *http.Request) {
	if !localAdminRequest(r) {
		http.Error(w, "local settings endpoint", http.StatusForbidden)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	switch r.Method {
	case http.MethodGet:
		s.mu.Lock()
		g, settings := s.current, s.profiles
		s.mu.Unlock()
		writeProfileSettings(w, g, settings)
	case http.MethodPost:
		s.changeProfileSettings(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) changeProfileSettings(w http.ResponseWriter, r *http.Request) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
		return
	}
	var update struct {
		Session *string `json:"session"`
		Profile *string `json:"profile"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&update) != nil || decoder.Decode(new(any)) != io.EOF ||
		update.Session == nil || update.Profile == nil ||
		(*update.Session != "" && !profileSessionKey.MatchString(*update.Session)) {
		http.Error(w, "invalid profile update", http.StatusBadRequest)
		return
	}
	key, profile := *update.Session, *update.Profile

	// Serialize persistence and generation changes. Requests already in flight
	// keep their settings snapshot, and new requests never see a partial write.
	s.reload.Lock()
	defer s.reload.Unlock()
	g, settings := s.current, s.profiles
	if g == nil {
		http.Error(w, "gateway closing", http.StatusServiceUnavailable)
		return
	}
	if profile != "" && g.profiles[profile] == nil {
		http.Error(w, "unknown profile", http.StatusBadRequest)
		return
	}
	if key == "" {
		settings.Global = profile
	} else {
		settings.Sessions = maps.Clone(settings.Sessions)
		if profile == "" {
			delete(settings.Sessions, key)
		} else {
			if settings.Sessions == nil {
				settings.Sessions = make(map[string]string)
			}
			settings.Sessions[key] = profile
		}
	}
	if err := writeState(filepath.Join(s.state, "profile-settings.json"), settings, false); err != nil {
		log.Printf("profile settings: %v", err)
		http.Error(w, "profile settings could not be saved", http.StatusInternalServerError)
		return
	}
	s.mu.Lock()
	s.profiles = settings
	s.mu.Unlock()
	writeProfileSettings(w, g, settings)
}

func writeProfileSettings(w http.ResponseWriter, g *generation, settings profileSettings) {
	if g == nil {
		http.Error(w, "gateway closing", http.StatusServiceUnavailable)
		return
	}
	options := make([]string, 0, len(g.profiles))
	for profile := range g.profiles {
		options = append(options, profile)
	}
	sort.Strings(options)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(struct {
		profileSettings
		Default string   `json:"default"`
		Options []string `json:"options"`
	}{settings, g.defaultProfile, options}); err != nil {
		log.Printf("profile settings response: %v", err)
	}
}
