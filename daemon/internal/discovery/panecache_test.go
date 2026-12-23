package discovery

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPaneCacheAndActivityCaptures(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "agentmux-a"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_000_000, 0)
	calls := map[string]int{}
	pane := "one"
	oldClock, oldOut, oldPat := clock, tmuxOutput, SocketPattern
	clock = func() time.Time { return now }
	tmuxOutput = func(args ...string) ([]byte, error) {
		calls[args[2]]++
		if args[2] == "list-panes" {
			return []byte("7|1700000000|a\n"), nil
		}
		return []byte(pane), nil
	}
	SocketPattern = filepath.Join(dir, "agentmux-*")
	Invalidate()
	t.Cleanup(func() { clock, tmuxOutput, SocketPattern = oldClock, oldOut, oldPat; Invalidate() })

	first, _ := cachedPanes()
	cachedPanes()
	if calls["list-panes"] != 1 || calls["capture-pane"] != 1 {
		t.Fatalf("within the TTL: %v", calls)
	}
	// Past the list TTL but inside the capture TTL: listed again, not
	// captured, and the last change is kept.
	now = now.Add(2 * time.Second)
	pane = "two"
	p, _ := cachedPanes()
	if calls["list-panes"] != 2 || calls["capture-pane"] != 1 || !p["a"].lastChanged.Equal(first["a"].lastChanged) {
		t.Fatalf("inside the capture TTL: %v, %v", calls, p["a"].lastChanged)
	}
	// Past the capture TTL: captured, and the change is seen.
	now = now.Add(4 * time.Second)
	p, _ = cachedPanes()
	if calls["capture-pane"] != 2 || !p["a"].lastChanged.Equal(now) {
		t.Fatalf("past the capture TTL: %v, %v", calls, p["a"].lastChanged)
	}
	// A caller changing the cache's copy doesn't change the cache.
	delete(p, "a")
	if again, _ := cachedPanes(); again["a"].pid != 7 {
		t.Fatal("the cache was changed through a copy")
	}
}
