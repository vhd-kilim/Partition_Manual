package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
)

// settings are the person's choices. They live in a file because the page's address, and with it
// the browser's own storage, changes every time the program opens.
type settings struct {
	Language     string `json:"language"`      // "pt", "en" or "" for the system's
	CheckUpdates bool   `json:"check_updates"` // look for a new version on opening
}

type settingsStore struct {
	mu   sync.Mutex
	path string
	now  settings
}

func loadSettings(path string) *settingsStore {
	st := &settingsStore{path: path, now: settings{CheckUpdates: true}}
	if path == "" {
		if dir, err := os.UserConfigDir(); err == nil {
			st.path = filepath.Join(dir, "PartitionManual", "settings.json")
		}
	}
	if b, err := os.ReadFile(st.path); err == nil {
		_ = json.Unmarshal(b, &st.now)
	}
	return st
}

func (st *settingsStore) get() settings {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.now
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	st := s.settings
	if r.Method == http.MethodPost {
		next := st.get()
		if err := decodeJSON(w, r, maxSmallBodyBytes, &next); err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Requisição inválida: %v", err))
			return
		}
		if next.Language != "pt" && next.Language != "en" {
			next.Language = ""
		}
		st.mu.Lock()
		st.now = next
		b, err := json.MarshalIndent(next, "", "  ")
		if err == nil {
			_ = os.MkdirAll(filepath.Dir(st.path), 0o700)
			_ = os.WriteFile(st.path, b, 0o600) // worst case the choice lasts only this session
		}
		st.mu.Unlock()
	}
	writeJSON(w, http.StatusOK, st.get())
}
