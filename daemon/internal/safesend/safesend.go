// Package safesend holds the checks and records around `agentmux sessions
// send`: whether a session can take a message right now, the provenance
// prefix every relayed message carries, and the audit log. It is gateway
// phase 3; see docs/design/gateway.md ("Send is raw keystrokes").
package safesend

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Reason is a stable, machine-readable refusal code. Callers branch on it,
// so existing values never change meaning.
type Reason string

const (
	ReasonInvalid     Reason = "invalid"     // bad address, provenance, or text
	ReasonNotFound    Reason = "not_found"   // no such instance, or no such thread
	ReasonNotLocal    Reason = "not_local"   // another host; needs the gateway
	ReasonDead        Reason = "dead"        // instance has no live session
	ReasonBusy        Reason = "busy"        // mid-turn, or something else is typing into it
	ReasonPrompt      Reason = "prompt"      // showing a choice/permission prompt; needs a person
	ReasonDraft       Reason = "draft"       // someone has unsent text in the input box
	ReasonStuck       Reason = "stuck"       // a message agentmux pasted won't leave the input box
	ReasonGone        Reason = "gone"        // a resend's message is no longer in the input box as it was
	ReasonUnsupported Reason = "unsupported" // agent has no safe send path
	ReasonFailed      Reason = "failed"      // delivery itself failed
	// Gateway only.
	ReasonForbidden   Reason = "forbidden"    // caller lacks the capability for this op/session
	ReasonRateLimited Reason = "rate_limited" // caller is over its send rate
	ReasonUnavailable Reason = "unavailable"  // what answers this is away for now; try again
)

// Retryable reports whether the same send may succeed later without anyone
// intervening. A prompt needs a person first. A draft often clears by itself,
// as whoever is typing sends it; a retry is checked afresh, so it still never
// goes in over unsent text. A retry of a stuck message presses Enter on it again
// and never pastes a second copy.
func (r Reason) Retryable() bool {
	return r == ReasonBusy || r == ReasonDraft || r == ReasonStuck || r == ReasonFailed || r == ReasonRateLimited || r == ReasonUnavailable
}

// State is what a session's pane says about taking input.
type State string

const (
	StateReady   State = "ready"
	StateBusy    State = "busy"
	StatePrompt  State = "prompt"
	StateDraft   State = "draft"
	StateUnknown State = "unknown"
)

var (
	// Footer text each TUI shows only while a turn runs.
	busyMarkers = map[string][]string{
		"claude-code": {"esc to interrupt"},
		"opencode":    {"esc interrupt"},
		"kilo":        {"esc interrupt"},
	}
	// Claude Code's busy marker cut short by a narrow pane or a long footer:
	// "… · esc to …". A prompt's own "Esc to cancel" starts with a capital.
	claudeBusyCut = regexp.MustCompile(`(?m)· esc(?: t| to(?: [a-z]*)?)? ?…\s*$`)
	// A numbered choice menu with the cursor on it, as Claude Code draws
	// permission and plan prompts.
	claudeMenu = regexp.MustCompile(`(?m)^\s*❯\s+\d+\.\s`)
	// Prompt text looked for only near the bottom, since the same words turn
	// up in ordinary replies ("Do you want to ...").
	footerPromptText = []string{"esc to cancel"}
	dialogPromptText = map[string][]string{
		"opencode": {"permission required", "allow once", "allow always"},
		"kilo":     {"permission required", "allow once", "allow always"},
	}
	// Claude Code's input line; a placeholder suggestion starts with Try ".
	claudeInput = regexp.MustCompile(`(?m)^❯ ?(.*)$`)
)

// footerLines and promptLines bound how far up the pane the markers are
// looked for, so the same words in the conversation above don't count.
const (
	footerLines = 6
	dialogLines = 12
	promptLines = 25
)

// Classify reads a pane snapshot. Unknown means the agent has no markers
// here; callers treat it as not ready.
func Classify(agent, pane string) State {
	markers, ok := busyMarkers[agent]
	if !ok {
		return StateUnknown
	}
	// A capture taken with escapes keeps styling only for the input line;
	// everything else is matched on plain text.
	styled := strings.Split(strings.TrimRight(pane, "\n"), "\n")
	lines := make([]string, len(styled))
	for i, l := range styled {
		lines[i] = ansiSeq.ReplaceAllString(l, "")
	}
	footer := strings.ToLower(lastLines(lines, footerLines))
	for _, m := range markers {
		if strings.Contains(footer, m) {
			return StateBusy
		}
	}
	st := classifyInput(agent, styled, lines)
	if agent != "claude-code" || st == StatePrompt {
		return st
	}
	if claudeBusyCut.MatchString(lastLines(lines, footerLines)) {
		return StateBusy
	}
	// Only a running turn keeps a message queued.
	if box, ok := claudeInputBox(lines); ok && st == StateReady && showsQueuedHint(styled, box) {
		return StateBusy
	}
	return st
}

// showsQueuedHint reports whether the input box holds Claude Code's own
// queuedHint and nothing else. The same words typed by a person are drawn
// at normal weight, so they are not the hint; nor is anything in a capture
// without styling, where the two look the same.
func showsQueuedHint(styled []string, box claudeBox) bool {
	return strings.TrimSpace(box.text) == queuedHint && suggestionOnly(styled, box.line)
}

// queuedHint is what Claude Code greys into its empty input box while a
// message sent mid-turn waits for the next tool round.
const queuedHint = "Press up to edit queued messages"

// ClassifyMidturn says whether a pane Classify calls busy can take a
// message now, mid-turn: ready, or the prompt or draft in the way. Only
// Claude Code queues what is typed mid-turn for the model's next tool
// round, and only a pane whose input box can be seen empty is ready;
// anything else is busy as before.
func ClassifyMidturn(agent, pane string) State {
	if agent != "claude-code" {
		return StateBusy
	}
	styled := strings.Split(strings.TrimRight(pane, "\n"), "\n")
	lines := make([]string, len(styled))
	for i, l := range styled {
		lines[i] = ansiSeq.ReplaceAllString(l, "")
	}
	st := classifyInput(agent, styled, lines)
	if _, ok := claudeInputBox(lines); !ok && st != StatePrompt {
		return StateBusy
	}
	return st
}

// classifyInput is Classify past the busy check: a prompt, a draft, or
// ready. lines is styled without its escapes.
func classifyInput(agent string, styled, lines []string) State {
	footer := strings.ToLower(lastLines(lines, footerLines))
	bottom := lastLines(lines, promptLines)
	if agent == "claude-code" && claudeMenu.MatchString(bottom) {
		return StatePrompt
	}
	for _, p := range footerPromptText {
		if strings.Contains(footer, p) {
			return StatePrompt
		}
	}
	dialog := strings.ToLower(lastLines(lines, dialogLines))
	for _, p := range dialogPromptText[agent] {
		if strings.Contains(dialog, p) {
			return StatePrompt
		}
	}
	if agent == "claude-code" {
		if in, ok := claudeInputBox(lines); ok {
			draft := strings.TrimSpace(in.text)
			if draft != "" && !strings.HasPrefix(draft, `Try "`) && !suggestionOnly(styled, in.line) {
				return StateDraft
			}
		}
	}
	return StateReady
}

// claudeBox is what Claude Code's input box holds: the text on its ❯ line
// and on any wrapped or extra lines under it, the index of the ❯ line,
// and whether the box's rules were found around it.
type claudeBox struct {
	text  string
	line  int
	whole bool
}

// claudeInputBox finds the input box in the bottom promptLines lines and
// returns its text. The box is a ❯ line with a ─ rule right above it and
// another rule below it; only what lies between the rules counts, so text
// printed into the pane from outside (a wall broadcast, for one) that has
// broken the box's shape is not taken for a draft. When no ❯ line sits in
// a whole box, the last ❯ line's own text is used, so a pane whose box
// can't be found is still refused if that line holds anything. ok is false
// when there is no ❯ line at all.
func claudeInputBox(lines []string) (box claudeBox, ok bool) {
	end := len(lines)
	for end > 0 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	start := max(end-promptLines, 0)
	last := -1
	for i := end - 1; i >= start; i-- {
		if !claudeInput.MatchString(lines[i]) {
			continue
		}
		if last < 0 {
			last = i
		}
		if i == start || !isRule(lines[i-1]) {
			continue
		}
		for j := i + 1; j < end; j++ {
			if isRule(lines[j]) {
				parts := []string{claudeInput.FindStringSubmatch(lines[i])[1]}
				parts = append(parts, lines[i+1:j]...)
				return claudeBox{text: strings.Join(parts, "\n"), line: i, whole: true}, true
			}
		}
	}
	if last < 0 {
		return claudeBox{}, false
	}
	return claudeBox{text: claudeInput.FindStringSubmatch(lines[last])[1], line: last}, true
}

// isRule reports whether line is one of the ─ rules Claude Code draws
// above and below its input box. A named session's top rule carries the
// name near its end ("──── name ─"), so a rule only has to start with a
// run of ─ and end with one.
func isRule(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, strings.Repeat("─", 10)) && strings.HasSuffix(t, "─")
}

// PendingPaste reports whether a claude-code pane's input line holds an
// already-pasted, unsubmitted message (Claude Code collapses a paste to
// "[Pasted text #N +M lines]"). A doorbell send treats that as a doorbell
// still waiting to be delivered.
func PendingPaste(agent, pane string) bool {
	if agent != "claude-code" {
		return false
	}
	plain := ansiSeq.ReplaceAllString(pane, "")
	in, ok := claudeInputBox(strings.Split(strings.TrimRight(plain, "\n"), "\n"))
	return ok && strings.HasPrefix(strings.TrimSpace(in.text), "[Pasted text")
}

var ansiSeq = regexp.MustCompile(`\x1b\[[0-9;:?]*[ -/]*[@-~]`)

// suggestionOnly reports whether the input line at idx holds nothing but
// Claude Code's prompt suggestion: greyed ghost text, with the cursor
// drawn in reverse video over its first character. Typed text is neither
// dim nor reversed. Without styling (a plain capture) it is false.
func suggestionOnly(styled []string, idx int) bool {
	if idx < 0 || idx >= len(styled) || !strings.Contains(styled[idx], "\x1b[") {
		return false
	}
	line := styled[idx]
	if strings.Contains(line, "[Pasted text") {
		return false // someone's paste, however it is drawn
	}
	// Skip the prompt glyph itself, which is styled differently.
	at := strings.Index(line, "❯")
	if at < 0 {
		return false
	}
	line = line[at+len("❯"):]
	var pen sgr
	seen := false
	for i := 0; i < len(line); {
		if loc := ansiSeq.FindStringIndex(line[i:]); loc != nil && loc[0] == 0 {
			seq := line[i : i+loc[1]]
			i += loc[1]
			if strings.HasSuffix(seq, "m") {
				pen.apply(seq[2 : len(seq)-1])
			}
			continue
		}
		r, n := utf8.DecodeRuneInString(line[i:])
		i += n
		if r == ' ' || r == '\u00a0' || pen.reverse {
			continue
		}
		if !pen.faint && !pen.grey {
			return false
		}
		seen = true
	}
	return seen
}

// sgr is the drawing state suggestionOnly follows. faint is an attribute
// and grey a colour, so resetting one leaves the other.
type sgr struct{ faint, grey, reverse bool }

// apply folds one SGR parameter list into the state. Grey foregrounds are
// 90, 38;5;8, the 38;5;232-255 ramp and dark 38;2 greys.
func (s *sgr) apply(params string) {
	p := strings.Split(params, ";")
	for i := 0; i < len(p); i++ {
		switch p[i] {
		case "", "0":
			*s = sgr{}
		case "2":
			s.faint = true
		case "22":
			s.faint = false
		case "90":
			s.grey = true
		case "39":
			s.grey = false
		case "7":
			s.reverse = true
		case "27":
			s.reverse = false
		case "38":
			if i+2 < len(p) && p[i+1] == "5" {
				n, _ := strconv.Atoi(p[i+2])
				s.grey = n == 8 || n >= 232
				i += 2
			} else if i+4 < len(p) && p[i+1] == "2" {
				r, _ := strconv.Atoi(p[i+2])
				g, _ := strconv.Atoi(p[i+3])
				b, _ := strconv.Atoi(p[i+4])
				s.grey = r == g && g == b && r < 200
				i += 4
			}
		}
	}
}

func lastLines(lines []string, n int) string {
	// Skip trailing blank lines: the pane is padded to its height.
	end := len(lines)
	for end > 0 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	start := end - n
	if start < 0 {
		start = 0
	}
	return strings.Join(lines[start:end], "\n")
}

// Provenance says who relayed a message and why, so the receiving agent can
// tell it from the person typing. Rendered as "[<via> by <by> from <from>]".
type Provenance struct {
	Via  string // one of Vias
	By   string // the sending principal, e.g. orchestrator
	From string // optional reference: a task id, a person, a thread
}

// Vias are the allowed verbs. Fixed so a message can't dress itself up as
// something else ("[approved by the user]").
var Vias = []string{"relayed", "dispatched", "sent"}

var token = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@/-]{0,63}$`)

// ValidToken reports whether s may appear in a provenance prefix or as a
// correlation id: 1 to 64 characters of letters, digits and ._:@/- .
func ValidToken(s string) bool { return token.MatchString(s) }

func (p Provenance) Validate() error {
	okVia := false
	for _, v := range Vias {
		okVia = okVia || p.Via == v
	}
	if !okVia {
		return fmt.Errorf("provenance verb %q must be one of %s", p.Via, strings.Join(Vias, ", "))
	}
	if !ValidToken(p.By) {
		return fmt.Errorf("provenance principal %q: want 1-64 of letters, digits and ._:@/-", p.By)
	}
	if p.From != "" && !ValidToken(p.From) {
		return fmt.Errorf("provenance source %q: want 1-64 of letters, digits and ._:@/-", p.From)
	}
	return nil
}

func (p Provenance) Prefix() string {
	s := "[" + p.Via + " by " + p.By
	if p.From != "" {
		s += " from " + p.From
	}
	return s + "]"
}

// Compose puts the prefix on its own line above the text.
func (p Provenance) Compose(text string) string {
	return p.Prefix() + "\n" + text
}

// MaxTextBytes bounds one message.
const MaxTextBytes = 64 * 1024

// AuditEntry is one line of the send audit log. It never holds message
// text: only its size and SHA-256 (of the delivered text, prefix included).
type AuditEntry struct {
	Time        time.Time `json:"time"`
	Principal   string    `json:"principal"`
	Via         string    `json:"via"`
	From        string    `json:"from,omitempty"`
	Address     string    `json:"address"`
	Thread      string    `json:"thread,omitempty"`
	Correlation string    `json:"correlation,omitempty"`
	Bytes       int       `json:"bytes"`
	SHA256      string    `json:"sha256"`
	// Outcome is "delivered" (pasted into a TUI and gone from its input box), "midturn" (pasted into a
	// Claude Code session while its turn ran), "resumed" (a send or run
	// continued an amp or codex thread), "started" (a run began a new one),
	// "queued" (a codex send queued for a busy thread), or the refusal
	// Reason. Every send and every real run writes one entry, refused or
	// not; a run's Via is "run".
	Outcome string `json:"outcome"`
	Detail  string `json:"detail,omitempty"`
}

// Digest returns the size and hex SHA-256 recorded for text.
func Digest(text string) (int, string) {
	sum := sha256.Sum256([]byte(text))
	return len(text), hex.EncodeToString(sum[:])
}

// AuditPath is ~/.local/state/agentmux/send-audit.jsonl for home.
func AuditPath(home string) string {
	return filepath.Join(home, ".local", "state", "agentmux", "send-audit.jsonl")
}

// Append writes one entry, creating the log 0600 in a 0700 directory.
func Append(path string, e AuditEntry) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}
