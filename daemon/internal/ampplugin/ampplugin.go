// Package ampplugin installs and removes agentmux's own Amp plugin, which
// reports the end of each turn in a live Amp session
// (docs/completed-turn-usage.md). Amp has one folder for all of a user's
// plugins, so nothing here touches any file but agentmux's own.
package ampplugin

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Name is the plugin's file name in the user's Amp plugin folder.
const Name = "agentmux-turn-usage.ts"

//go:embed agentmux-turn-usage.ts
var source []byte

// marker opens every version of the file, and says it is agentmux's.
var marker = []byte("// Installed by agentmux ")

// Path is where the plugin goes for the user whose home is home. configHome
// is their $XDG_CONFIG_HOME, which Amp follows when it is set.
func Path(home, configHome string) string {
	if !filepath.IsAbs(configHome) {
		configHome = filepath.Join(home, ".config")
	}
	return filepath.Join(configHome, "amp", "plugins", Name)
}

// State is what is at the plugin's path.
type State string

const (
	Missing State = "not installed"
	Current State = "installed"
	Old     State = "installed, but an older version"
	Foreign State = "not agentmux's file"
)

// Check reports the state of path.
func Check(path string) (State, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Missing, nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return Foreign, nil
	}
	data, err := os.ReadFile(path)
	switch {
	case err != nil:
		return "", err
	case bytes.Equal(data, source):
		return Current, nil
	case bytes.HasPrefix(data, marker):
		return Old, nil
	}
	return Foreign, nil
}

// Install writes the plugin to path, whole or not at all.
func Install(path string) error {
	switch st, err := Check(path); {
	case err != nil:
		return err
	case st == Foreign:
		return fmt.Errorf("%s is %s, so it was left alone", path, st)
	case st == Current:
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// A name Amp doesn't load, in case it looks while this is written.
	f, err := os.CreateTemp(dir, "."+Name+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(source)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// Remove deletes the plugin at path, and nothing else.
func Remove(path string) error {
	switch st, err := Check(path); {
	case err != nil:
		return err
	case st == Foreign:
		return fmt.Errorf("%s is %s, so it was left alone", path, st)
	case st == Missing:
		return nil
	}
	return os.Remove(path)
}
