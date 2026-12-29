package ampplugin

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestInstallAndRemoveTouchOnlyOurFile(t *testing.T) {
	home := t.TempDir()
	path := Path(home, "")
	if path != filepath.Join(home, ".config", "amp", "plugins", "agentmux-turn-usage.ts") {
		t.Fatalf("path = %s", path)
	}
	if got := Path(home, "/work/cfg"); got != "/work/cfg/amp/plugins/agentmux-turn-usage.ts" {
		t.Errorf("with XDG_CONFIG_HOME: %s", got)
	}
	if err := Remove(path); err != nil {
		t.Errorf("removing what isn't there: %v", err)
	}
	other := filepath.Join(filepath.Dir(path), "other.ts")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("theirs"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, before := range []string{"", string(marker) + "an older one"} {
		if before != "" {
			if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
				t.Fatal(err)
			}
			if st, _ := Check(path); st != Old {
				t.Errorf("state = %q", st)
			}
		}
		if err := Install(path); err != nil {
			t.Fatal(err)
		}
		if st, _ := Check(path); st != Current {
			t.Errorf("state = %q", st)
		}
	}
	if err := Remove(path); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if data, _ := os.ReadFile(other); len(entries) != 1 || string(data) != "theirs" {
		t.Errorf("left behind: %v, other = %q", entries, data)
	}
	// Someone else's file under our name stays.
	if err := os.WriteFile(path, []byte("theirs"), 0o644); err != nil {
		t.Fatal(err)
	}
	if Install(path) == nil || Remove(path) == nil {
		t.Error("a file that isn't agentmux's was replaced or removed")
	}
	if data, _ := os.ReadFile(path); string(data) != "theirs" {
		t.Errorf("their file = %q", data)
	}
}

func TestSourceCarriesTheMarker(t *testing.T) {
	if !bytes.HasPrefix(source, marker) {
		t.Error("the plugin doesn't open with the marker, so it could never be removed")
	}
}
