package discover

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/catalogue"
)

// npmPackages are the published packages of the runners discovery checks.
var npmPackages = map[string]string{
	catalogue.RunnerClaudeCode: "@anthropic-ai/claude-code",
	catalogue.RunnerCodex:      "@openai/codex",
	catalogue.RunnerAmp:        "@sourcegraph/amp",
	catalogue.RunnerOpencode:   "opencode-ai",
}

// NPMRegistry is where the newest versions are read; a variable for tests.
var NPMRegistry = "https://registry.npmjs.org"

var semverPattern = regexp.MustCompile(`\d+\.\d+\.\d+`)

// Versions returns the Env.Versions check: the runner's own --version
// against the npm registry's latest tag. Either failing is reported in
// Err, never fatal.
func Versions(output func(ctx context.Context, runner string, args ...string) ([]byte, error), client *http.Client) func(context.Context, string) RunnerVersion {
	return func(ctx context.Context, runner string) RunnerVersion {
		v := RunnerVersion{Runner: runner}
		if out, err := output(ctx, runner, "--version"); err == nil {
			v.Installed = semverPattern.FindString(string(out))
		}
		if v.Installed == "" {
			v.Err = "installed version unreadable"
			return v
		}
		latest, err := npmLatest(ctx, client, npmPackages[runner])
		if err != nil {
			v.Err = "newest version unreadable"
			return v
		}
		v.Latest = latest
		v.Outdated = olderVersion(v.Installed, v.Latest)
		return v
	}
}

func npmLatest(ctx context.Context, client *http.Client, pkg string) (string, error) {
	if pkg == "" {
		return "", fmt.Errorf("no package")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, NPMRegistry+"/"+strings.ReplaceAll(pkg, "/", "%2F")+"/latest", nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("registry status %d", resp.StatusCode)
	}
	var r struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&r); err != nil {
		return "", err
	}
	if !semverPattern.MatchString(r.Version) {
		return "", fmt.Errorf("no version")
	}
	return semverPattern.FindString(r.Version), nil
}

// olderVersion reports whether x.y.z a is before b.
func olderVersion(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < 3 && i < len(pa) && i < len(pb); i++ {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			return x < y
		}
	}
	return false
}
