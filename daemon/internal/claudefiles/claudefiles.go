// Package claudefiles finds the transcripts Claude Code keeps for a working
// directory: <home>/.claude/projects/<slug>/<session ID>.jsonl.
package claudefiles

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Slug mirrors Claude Code's own (undocumented, empirically confirmed)
// project-directory naming: every "/" and "." becomes "-".
func Slug(workdir string) string {
	return strings.NewReplacer("/", "-", ".", "-").Replace(workdir)
}

// Dirs is the directories that can hold workdir's transcripts. When workdir
// is a link, or lies under one, there are two: Claude Code names a new
// chat's directory after the real folder, while a resumed chat stays in the
// directory it began in, which can be the link's.
func Dirs(home, workdir string) []string {
	projects := filepath.Join(home, ".claude", "projects")
	dirs := []string{filepath.Join(projects, Slug(workdir))}
	if real, err := filepath.EvalSymlinks(workdir); err == nil && Slug(real) != Slug(workdir) {
		dirs = append(dirs, filepath.Join(projects, Slug(real)))
	}
	return dirs
}

// File is one transcript.
type File struct {
	ID      string // the Claude session ID
	Path    string
	ModTime time.Time
	Size    int64
}

// List returns workdir's transcripts, the one written last first. An ID
// found in both of Dirs is listed once, as the newer file. A directory that
// isn't there holds none; that is no error.
func List(home, workdir string) ([]File, error) {
	byID := map[string]File{}
	for _, dir := range Dirs(home, workdir) {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			id, ok := strings.CutSuffix(e.Name(), ".jsonl")
			if !ok || e.IsDir() {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			if have, ok := byID[id]; !ok || info.ModTime().After(have.ModTime) {
				byID[id] = File{ID: id, Path: filepath.Join(dir, e.Name()), ModTime: info.ModTime(), Size: info.Size()}
			}
		}
	}
	files := make([]File, 0, len(byID))
	for _, f := range byID {
		files = append(files, f)
	}
	sort.Slice(files, func(i, j int) bool {
		if !files[i].ModTime.Equal(files[j].ModTime) {
			return files[i].ModTime.After(files[j].ModTime)
		}
		return files[i].ID < files[j].ID
	})
	return files, nil
}

// Path is where the transcript of one session of workdir is, or, when there
// is none yet, where it would be under workdir's own name.
func Path(home, workdir, id string) string {
	var path string
	var newest time.Time
	for i, dir := range Dirs(home, workdir) {
		p := filepath.Join(dir, id+".jsonl")
		if i == 0 {
			path = p
		}
		if info, err := os.Stat(p); err == nil && info.ModTime().After(newest) {
			path, newest = p, info.ModTime()
		}
	}
	return path
}
