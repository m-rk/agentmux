package collab

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strings"
)

// originState is what originFromConfig could tell without git.
type originState int

const (
	originAskGit originState = iota // git might answer differently: ask it
	originFound                     // the url is the answer
	originNone                      // there is no origin: git would fail
)

// originFromConfig reads the origin remote's URL for the repository that
// holds workdir straight from its git config file, without starting git:
// listing sessions asks this for every instance. It answers originAskGit
// whenever git itself might answer differently: a per-worktree config, an
// include, a url rewrite (insteadOf) in the repository's, the user's or the
// system's config, or a value it doesn't parse. A folder in no repository,
// or a repository with no origin, is originNone.
func originFromConfig(workdir string) (string, originState) {
	gitDir, found := findGitDir(workdir)
	if !found {
		if filepath.IsAbs(workdir) && os.Getenv("GIT_DIR") == "" {
			return "", originNone
		}
		return "", originAskGit
	}
	common := gitDir
	if b, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		c := strings.TrimSpace(string(b))
		if !filepath.IsAbs(c) {
			c = filepath.Join(gitDir, c)
		}
		common = c
	}
	// A per-worktree config matters only if it could change a remote; most
	// only hold sparse-checkout settings.
	if b, err := os.ReadFile(filepath.Join(gitDir, "config.worktree")); err == nil {
		if configRewrites(b) || bytes.Contains(bytes.ToLower(b), []byte("remote")) {
			return "", originAskGit
		}
	} else if !os.IsNotExist(err) {
		return "", originAskGit
	}
	config, err := os.ReadFile(filepath.Join(common, "config"))
	if err != nil {
		return "", originAskGit
	}
	for _, other := range userGitConfigs() {
		if b, err := os.ReadFile(other); err == nil && configRewrites(b) {
			return "", originAskGit
		}
	}
	if configRewrites(config) {
		return "", originAskGit
	}
	return originURL(config)
}

// findGitDir walks up from dir to the repository's git directory: a .git
// directory, or the one a .git file (a linked worktree) points to.
func findGitDir(dir string) (string, bool) {
	dir = filepath.Clean(dir)
	if !filepath.IsAbs(dir) {
		return "", false
	}
	// Like git, never look above a GIT_CEILING_DIRECTORIES entry.
	ceilings := map[string]bool{}
	for _, c := range filepath.SplitList(os.Getenv("GIT_CEILING_DIRECTORIES")) {
		if c != "" {
			ceilings[filepath.Clean(c)] = true
		}
	}
	for {
		p := filepath.Join(dir, ".git")
		if info, err := os.Stat(p); err == nil && !(info.IsDir() && emptyGitDir(p)) {
			if info.IsDir() {
				return p, true
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return "", false
			}
			g, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:")
			if !ok {
				return "", false
			}
			g = strings.TrimSpace(g)
			if !filepath.IsAbs(g) {
				g = filepath.Join(dir, g)
			}
			return g, true
		}
		parent := filepath.Dir(dir)
		if parent == dir || ceilings[parent] {
			return "", false
		}
		dir = parent
	}
}

// emptyGitDir reports whether a .git directory has neither a HEAD nor a
// config. That is no repository, and git looks further up past it.
func emptyGitDir(p string) bool {
	for _, f := range []string{"HEAD", "config"} {
		if _, err := os.Lstat(filepath.Join(p, f)); !os.IsNotExist(err) {
			return false
		}
	}
	return true
}

// userGitConfigs are the user's and the system's git config files.
func userGitConfigs() []string {
	var out []string
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(home, ".gitconfig"))
		xdg := os.Getenv("XDG_CONFIG_HOME")
		if xdg == "" {
			xdg = filepath.Join(home, ".config")
		}
		out = append(out, filepath.Join(xdg, "git", "config"))
	}
	return append(out, "/etc/gitconfig")
}

// configRewrites reports whether a git config could change what
// `git remote get-url` prints: an include or a url insteadOf rule.
func configRewrites(b []byte) bool {
	l := bytes.ToLower(b)
	return bytes.Contains(l, []byte("insteadof")) || bytes.Contains(l, []byte("[include"))
}

// originURL finds url in the [remote "origin"] section. A value that
// needs git's quoting or escaping rules, or a section header that isn't
// plain, is left to git.
func originURL(config []byte) (string, originState) {
	in := false
	url := ""
	sc := bufio.NewScanner(bytes.NewReader(config))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			if !strings.HasSuffix(line, "]") {
				return "", originAskGit // a key on the header's line
			}
			if strings.HasPrefix(strings.ToLower(line), "[remote.") {
				return "", originAskGit // the old [remote.name] form
			}
			in = line == `[remote "origin"]`
			if !in && strings.EqualFold(strings.ReplaceAll(line, " ", ""), `[remote"origin"]`) {
				return "", originAskGit
			}
			continue
		}
		if !in {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "url") {
			continue
		}
		v = strings.TrimSpace(v)
		if v == "" || strings.ContainsAny(v, "\"\\;#") {
			return "", originAskGit
		}
		if url != "" {
			return "", originAskGit // several urls: let git pick
		}
		url = v
	}
	if url == "" {
		return "", originNone
	}
	return url, originFound
}
