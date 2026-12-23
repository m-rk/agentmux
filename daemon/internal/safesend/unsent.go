package safesend

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Unsent says what a pane's input box holds of a message pasted into it.
type Unsent int

const (
	// UnsentNone: the message isn't in the box. The box may be empty or hold
	// something else, or the agent's box can't be read at all.
	UnsentNone Unsent = iota
	// UnsentExact: the box holds the message and nothing else.
	UnsentExact
	// UnsentUnclear: the box holds part of the message, or more than it, or
	// can't be made out.
	UnsentUnclear
)

// pastedLabel is what Claude Code shows in place of a long paste, once
// squash has taken its spaces out: "[Pasted text #1 +3 lines]", where the
// count is of newlines and is left out when there are none.
var pastedLabel = regexp.MustCompile(`^\[Pastedtext#\d+(?:\+(\d+)lines?)?\]$`)

// minPart is how much of a message the box must hold to be taken for a part
// of it rather than for a few words of someone's own.
const minPart = 20

// UnsentIn looks for message in a pane's input box.
func UnsentIn(agent, pane, message string) Unsent {
	box, whole, ok := unsentBox(agent, pane)
	if !ok {
		return UnsentNone
	}
	if !whole {
		if Classify(agent, pane) == StateBusy {
			return UnsentNone
		}
		return UnsentUnclear
	}
	msg := squash(message)
	if box == msg {
		return UnsentExact
	}
	if m := pastedLabel.FindStringSubmatch(box); m != nil {
		lines, _ := strconv.Atoi(m[1])
		if lines == strings.Count(message, "\n") {
			return UnsentExact
		}
	}
	if strings.Contains(box, msg) || strings.Contains(box, "[Pastedtext#") ||
		len(box) >= minPart && strings.Contains(msg, box) {
		return UnsentUnclear
	}
	return UnsentNone
}

// BoxShown reports whether a pane shows an input box to paste into: one with
// its rules, or an empty ❯ line whose rules something printed over. A
// session loading a long chat can show the chat before it shows a box, and
// that chat has ❯ lines with text on them. It is true for agents whose box
// can't be read.
func BoxShown(agent, pane string) bool {
	if agent != "claude-code" {
		return true
	}
	plain := ansiSeq.ReplaceAllString(pane, "")
	box, ok := claudeInputBox(strings.Split(strings.TrimRight(plain, "\n"), "\n"))
	return ok && (box.whole || squash(box.text) == "")
}

// UnsentDigest is the BoxDigest of the unsent text in a pane's input box. ok
// is false when there is none, or the box can't be made out.
func UnsentDigest(agent, pane string) (digest string, ok bool) {
	box, whole, ok := unsentBox(agent, pane)
	if !ok || !whole {
		return "", false
	}
	return BoxDigest(box), true
}

// BoxDigest is a hash of text that stays the same when an input box wraps
// and indents it.
func BoxDigest(text string) string {
	_, sum := Digest(squash(text))
	return sum
}

// unsentBox returns the squashed text of the input box, when it holds unsent
// text. whole is false when the box's rules couldn't be found, so the text
// may be something else on the pane.
func unsentBox(agent, pane string) (text string, whole, ok bool) {
	if agent != "claude-code" {
		return "", false, false
	}
	state := Classify(agent, pane)
	if state == StateBusy {
		state = ClassifyMidturn(agent, pane)
	}
	if state != StateDraft {
		return "", false, false
	}
	plain := ansiSeq.ReplaceAllString(pane, "")
	box, ok := claudeInputBox(strings.Split(strings.TrimRight(plain, "\n"), "\n"))
	return squash(box.text), box.whole, ok
}

// squash drops what a terminal may add to text or lose from it: all white
// space, and characters that take no room.
func squash(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) || r == '\ufe0f' || r == '\ufe0e' {
			return -1
		}
		return r
	}, s)
}
