package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// JSONStore provides thread-safe JSON file persistence.
// Uses atomic write (write to .tmp, then rename) to prevent corruption.
type JSONStore struct {
	mu   sync.Mutex
	path string
}

// NewJSONStore creates a JSON store for the given file path.
func NewJSONStore(path string) *JSONStore {
	return &JSONStore{path: path}
}

// Read parses the JSON file into the given value.
// Returns nil if the file doesn't exist.
func (s *JSONStore) Read(v any) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read %s: %w", s.path, err)
	}

	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("parse %s: %w", s.path, err)
	}

	return nil
}

// Write atomically persists the value to the JSON file.
func (s *JSONStore) Write(v any) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}

	// Ensure directory exists
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}

	// Atomic write: write to .tmp, then rename
	tmpPath := s.path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0600); err != nil {
		return fmt.Errorf("write tmp %s: %w", tmpPath, err)
	}

	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("rename %s -> %s: %w", tmpPath, s.path, err)
	}

	return nil
}

// Exists checks if the JSON file exists.
func (s *JSONStore) Exists() bool {
	_, err := os.Stat(s.path)
	return err == nil
}

// Users represents the users.json file format.
type Users struct {
	Keys  []string       `json:"keys"`
	Users []UserRecord   `json:"users,omitempty"`
}

// UserRecord is a single user/API key entry.
type UserRecord struct {
	APIKey     string `json:"api_key"`
	Name       string `json:"name"`
	TokensUsed int64  `json:"tokens_used"`
	CreatedAt  string `json:"created_at"`
}
