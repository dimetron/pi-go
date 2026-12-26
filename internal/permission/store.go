package permission

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// StorePath is where "always" answers are kept: ~/.pi-go/permissions.json.
// The file tools must not be able to write it; tools.PiHomeProtected lists it.
func StorePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".pi-go", "permissions.json"), nil
}

type storeFile struct {
	Version int    `json:"version"`
	Rules   []Rule `json:"rules"`
}

type store struct{ path string }

func (s *store) load() ([]Rule, error) {
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f storeFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	var ok []Rule
	for _, r := range f.Rules {
		// Only allow rules are ever written; anything else was edited by hand.
		if r.Validate() == nil && r.Action == Allow {
			ok = append(ok, r)
		}
	}
	return ok, nil
}

// save writes the file atomically with mode 0600.
func (s *store) save(rules []Rule) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(storeFile{Version: 1, Rules: rules}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), "permissions.json.tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, s.path); err != nil {
		return fmt.Errorf("save permissions: %w", err)
	}
	return nil
}
