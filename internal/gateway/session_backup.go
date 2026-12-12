package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"

	"foldport/internal/archive"
	"foldport/internal/pluginrt"
)

const sessionBackupEndpoint = "/_foldport/session-backup"
const sqliteMediaType = "application/vnd.sqlite3"

// Session maintenance claims the exact ID across gateway generations. The
// negative count represents an exclusive claim; normal requests can coexist.
func (s *Server) claimSession(id string, exclusive bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := s.sessionClaims[id]
	if count < 0 || (exclusive && count != 0) {
		return false
	}
	if s.sessionClaims == nil {
		s.sessionClaims = make(map[string]int)
	}
	if exclusive {
		s.sessionClaims[id] = -1
	} else {
		s.sessionClaims[id] = count + 1
	}
	return true
}

func (s *Server) releaseSession(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if count := s.sessionClaims[id]; count > 1 {
		s.sessionClaims[id] = count - 1
	} else {
		delete(s.sessionClaims, id)
	}
}

func readBackupBinding(path string) (Selection, error) {
	var binding Selection
	body, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(body, &binding)
	}
	return binding, err
}

func (s *Server) serveSessionBackup(w http.ResponseWriter, r *http.Request, g *generation) {
	if !pluginrt.LocalRequest(r) {
		http.Error(w, "local session backup endpoint", http.StatusForbidden)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	switch r.Method {
	case http.MethodGet, http.MethodDelete, http.MethodPut:
	default:
		w.Header().Set("Allow", "GET, DELETE, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimSpace(r.Header.Get("X-Foldport-Session"))
	if id == "" || len(id) > 1024 || strings.ContainsAny(id, "\x00\r\n") {
		http.Error(w, "an explicit X-Foldport-Session is required", http.StatusBadRequest)
		return
	}

	var file *os.File
	if r.Method != http.MethodDelete {
		if r.Method == http.MethodPut {
			mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || (mediaType != sqliteMediaType && mediaType != "application/octet-stream") {
				http.Error(w, "expected a SQLite backup body", http.StatusUnsupportedMediaType)
				return
			}
		}
		var err error
		file, err = os.CreateTemp(s.state, ".session-backup-*.sqlite")
		if err != nil {
			sessionBackupError(w, err)
			return
		}
		defer os.Remove(file.Name())
		defer file.Close()
	}

	var manifest archive.SessionBackup
	if r.Method == http.MethodPut {
		if _, err := io.Copy(file, r.Body); err != nil {
			sessionBackupError(w, err)
			return
		}
		var err error
		manifest, err = archive.InspectSessionBackup(r.Context(), file.Name())
		if err != nil {
			sessionBackupError(w, err)
			return
		}
		if manifest.Session != id {
			http.Error(w, "backup belongs to a different session", http.StatusConflict)
			return
		}
	}

	if !s.claimSession(id, true) {
		http.Error(w, "session is busy", http.StatusConflict)
		return
	}
	defer s.releaseSession(id)
	err := s.applySessionBackup(r, g, id, file, manifest)
	if err != nil {
		sessionBackupError(w, err)
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	info, err := file.Stat()
	if err != nil {
		sessionBackupError(w, err)
		return
	}
	w.Header().Set("Content-Type", sqliteMediaType)
	w.Header().Set("Content-Disposition", `attachment; filename="foldport-session.sqlite"`)
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	if _, err := io.Copy(flushBackupWriter{w}, file); err != nil && r.Context().Err() == nil {
		log.Printf("stream Foldport session backup: %v", err)
	}
}

// Flush implements streaming on both net/http and the Hertz adaptor, whose
// default response writer buffers until flushed.
type flushBackupWriter struct{ http.ResponseWriter }

func (w flushBackupWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if err == nil {
		err = http.NewResponseController(w.ResponseWriter).Flush()
		if errors.Is(err, http.ErrNotSupported) {
			err = nil
		}
	}
	return n, err
}

func (s *Server) applySessionBackup(r *http.Request, g *generation, id string, file *os.File, manifest archive.SessionBackup) error {
	path := sessionBindingPath(s.state, sessionDigest(id))
	binding, err := readBackupBinding(path)
	newBinding := errors.Is(err, os.ErrNotExist)
	if err != nil && (!newBinding || r.Method != http.MethodPut) {
		return err
	}
	if newBinding {
		binding = Selection{Group: manifest.Group, Profile: manifest.Profile}
	}
	if !g.groups[binding.Group] || (r.Method == http.MethodPut &&
		(binding.Group != manifest.Group || (newBinding && g.profiles[binding.Profile] == nil))) {
		return errBackupBinding
	}
	ctx := r.Context()
	selection := archive.SessionBackup{Session: id, Group: binding.Group, Profile: binding.Profile, Exclusive: binding.Exclusive}
	switch r.Method {
	case http.MethodGet:
		return archive.ExportSession(ctx, s.state, file.Name(), selection)
	case http.MethodDelete:
		return archive.DeleteSession(ctx, s.state, selection)
	default:
		strategy := r.Header.Get("X-Foldport-Storage-Strategy")
		if strategy != "" && strategy != "exclusive" && strategy != "shared" {
			return errBackupStrategy
		}
		exclusive := strategy != "shared"
		if binding.Exclusive && !exclusive {
			return errBackupBinding
		}
		if exclusive && !newBinding && !binding.Exclusive {
			occupied, err := archive.HasSessionArchive(ctx, s.state, selection)
			if err != nil {
				return err
			}
			if occupied {
				return errBackupOccupied
			}
		}
		selection.Exclusive = exclusive
		if err := archive.ImportSession(ctx, s.state, file.Name(), selection); err != nil {
			return err
		}
		if newBinding || binding.Exclusive != exclusive {
			binding.Exclusive = exclusive
			return writeState(path, binding, newBinding)
		}
		return nil
	}
}

var errBackupBinding = errors.New("backup storage group or profile does not match the destination")
var errBackupOccupied = errors.New("clear the existing shared archive before restoring to exclusive storage")
var errBackupStrategy = errors.New("storage strategy must be shared or exclusive")

func sessionBackupError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, os.ErrNotExist):
		http.Error(w, "session binding not found", http.StatusNotFound)
	case errors.Is(err, archive.ErrInvalidBackup), errors.Is(err, errBackupStrategy):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, errBackupBinding), errors.Is(err, archive.ErrBackupConflict), errors.Is(err, errBackupOccupied):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		log.Printf("Foldport session backup: %v", err)
		http.Error(w, "session backup operation failed", http.StatusInternalServerError)
	}
}
