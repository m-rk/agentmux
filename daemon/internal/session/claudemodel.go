package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/claudefiles"
	"github.com/m-rk/agentmux/daemon/internal/provision"
)

// claudePick is the last model someone chose with /model in a chat.
type claudePick struct {
	model string // an alias, a full id or "default"; "" means no pick
	at    time.Time
	// reply is the model of the last reply since the pick, "" for none yet.
	reply string
}

// claudeDefaultModel is what `claude --model` and /model both take for the
// account's default model.
const claudeDefaultModel = "default"

// claudeModelForLaunch is the --model value a (re)launch of name should get,
// or "" for none. Without it, a session switched with /model while idle came
// back from any restart on the model of its last reply, and one with a pinned
// model always came back on the pin (AMUX-186).
//
// A pick made after the pin was set replaces the pin, in the registry too,
// so a later `sessions run -model` compares against what the session runs. A
// pin set after the pick wins. A chat with no pin gets its pick too, unless a
// different model has replied since: then the model was changed some way that
// isn't recorded as /model, and the resumed chat's own choice is left alone.
// Any trouble reading the chat falls back to the pin: it must never stop a
// session from starting.
func claudeModelForLaunch(name, home, workdir, resume string, fields map[string]string) string {
	pin := fields[provision.ClaudeModelKey]
	if resume == "" {
		return pin
	}
	pick, err := readClaudePick(claudefiles.Path(home, workdir, resume))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "%s: reading the chat's model: %v\n", name, err)
		}
		return pin
	}
	if pick.model == "" {
		return pin
	}
	if pin == "" {
		if pick.reply != "" && (pick.model == claudeDefaultModel || !provision.ClaudeModelMatches(pick.model, pick.reply)) {
			return ""
		}
		return pick.model
	}
	// A pin from before the time was recorded has none, and loses.
	if pinned, err := time.Parse(time.RFC3339Nano, fields[provision.ClaudeModelAtKey]); err == nil && !pick.at.After(pinned) {
		return pin
	}
	newPin := pick.model
	if newPin == claudeDefaultModel {
		newPin = ""
	}
	if newPin != pin {
		err := SetRegistryField(name, provision.ClaudeModelKey, newPin)
		if err == nil {
			err = SetRegistryField(name, provision.ClaudeModelAtKey, pick.at.UTC().Format(time.RFC3339Nano))
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: recording the chat's model: %v\n", name, err)
		}
	}
	return pick.model
}

// readClaudePick finds the last successful /model in the transcript at path.
// It reads the whole file, since the pick can be any distance back, but
// parses only the few lines that can matter.
func readClaudePick(path string) (claudePick, error) {
	f, err := os.Open(path)
	if err != nil {
		return claudePick{}, err
	}
	defer f.Close()

	var pick claudePick
	var asked *string // argument of a /model whose result hasn't been seen
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return claudePick{}, err
		}
		reply := pick.model != "" && bytes.Contains(line, []byte(`"assistant"`))
		if reply || bytes.Contains(line, []byte("/model")) || (asked != nil && bytes.Contains(line, []byte("local-command-stdout"))) {
			var rec struct {
				Type        string    `json:"type"`
				IsSidechain bool      `json:"isSidechain"`
				Timestamp   time.Time `json:"timestamp"`
				Content     any       `json:"content"`
				Message     struct {
					Model   string `json:"model"`
					Content any    `json:"content"`
				} `json:"message"`
			}
			// A half-written or unfamiliar line is skipped.
			if json.Unmarshal(line, &rec) == nil && !rec.IsSidechain {
				text, _ := rec.Message.Content.(string)
				if rec.Type == "system" {
					text, _ = rec.Content.(string)
				}
				switch rec.Type {
				case "assistant":
					if rec.Message.Model != "" && rec.Message.Model != "<synthetic>" {
						pick.reply = rec.Message.Model
					}
				case "user", "system":
					if m := claudeModelCommandRE.FindStringSubmatch(text); m != nil {
						asked = &m[1]
					} else if asked != nil && strings.HasPrefix(text, "<local-command-stdout>") {
						if model := pickedClaudeModel(*asked, text); model != "" {
							pick = claudePick{model: model, at: rec.Timestamp}
						}
						asked = nil
					}
				}
			}
		}
		if err == io.EOF {
			return pick, nil
		}
	}
}

var (
	claudeModelCommandRE = regexp.MustCompile(`(?s)^\s*<command-name>/model</command-name>.*<command-args>(.*?)</command-args>`)
	// The result names the model as people see it, for example
	// "Set model to `Name 1.2 (default)` and saved as your default for new
	// sessions". A refused or cancelled /model says something else.
	claudeModelSetRE  = regexp.MustCompile("^<local-command-stdout>Set model to [`*]*([A-Za-z]+(?: [0-9][0-9.]*)?)((?: \\([^)]*\\))*)")
	claudeModelNameRE = regexp.MustCompile(`^([a-z]+) ([0-9]+(?:\.[0-9]+)*)$`)
	ansiRE            = regexp.MustCompile("\x1b\\[[0-9;]*m")
)

// pickedClaudeModel turns a /model command's argument and result into a
// --model value, or "" when the model didn't change or can't be told. The
// argument is used when there was one; a choice from the menu has only the
// name shown in the result.
func pickedClaudeModel(arg, result string) string {
	m := claudeModelSetRE.FindStringSubmatch(ansiRE.ReplaceAllString(result, ""))
	if m == nil {
		return ""
	}
	arg = strings.TrimSpace(arg)
	if arg == claudeDefaultModel || (arg == "" && strings.Contains(m[2], "(default)")) {
		return claudeDefaultModel
	}
	if arg != "" {
		if model, err := provision.CleanClaudeModel(arg); err == nil {
			return model
		}
	}
	name := claudeModelNameRE.FindStringSubmatch(strings.ToLower(m[1]))
	if name == nil {
		return ""
	}
	id := "claude-" + name[1] + "-" + strings.ReplaceAll(name[2], ".", "-")
	if strings.Contains(m[2], "(1M") {
		id += "[1m]"
	}
	model, err := provision.CleanClaudeModel(id)
	if err != nil {
		return ""
	}
	return model
}
