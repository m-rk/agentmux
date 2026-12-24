package ops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/m-rk/agentmux/daemon/internal/address"
	"github.com/m-rk/agentmux/daemon/internal/pb"
	"github.com/m-rk/agentmux/daemon/internal/retire"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
	"github.com/m-rk/agentmux/daemon/internal/transcript"
)

// SendRequest is one message to deliver. By is the principal: the CLI takes
// it from -by; the gateway sets it from the caller's tailnet identity.
type SendRequest struct {
	Address     string
	Text        string
	Via         string
	By          string
	From        string
	Correlation string
	Wait        time.Duration // wait out a busy session, and sends ahead of this one, for up to this long
	Confirm     time.Duration // watch this long for the turn starting
	// Doorbell makes the send a wake-up nudge: if the session is busy, or
	// already holds an undelivered doorbell, succeed without sending.
	Doorbell bool
	// Midturn delivers into a Claude Code session that is mid-turn instead
	// of refusing it as busy: the session queues the message and the model
	// gets it at its next tool round. An open prompt or unsent text in the
	// input box still refuses.
	Midturn bool
	// Resend is for a message an earlier send left stuck in a Claude Code
	// session's input box: press Enter on it if it is still there, and
	// refuse as ReasonGone if it isn't. It never pastes. Text, Via, By and
	// From must be those of the first send, since they make up the message;
	// one that `sessions run` left there is known by its text alone.
	Resend bool
}

// SendResult is the outcome, on success and on refusal.
type SendResult struct {
	OK        bool            `json:"ok"`
	Address   string          `json:"address"`
	Agent     string          `json:"agent,omitempty"`
	Thread    string          `json:"thread,omitempty"`
	Reason    safesend.Reason `json:"reason,omitempty"`
	Retryable bool            `json:"retryable,omitempty"`
	Detail    string          `json:"detail,omitempty"`
	// StuckSHA256 goes with ReasonStuck: the audit log's sha256 of the
	// message that won't leave the input box, this one or an earlier one.
	StuckSHA256 string     `json:"stuck_sha256,omitempty"`
	SubmittedAt *time.Time `json:"submitted_at,omitempty"`
	// Confirmed is true when the session was seen to start a turn after the
	// submit (or an amp resume's run reports the worker running). False
	// means submitted but not observed, not that it failed.
	Confirmed bool `json:"confirmed"`
	// Queued is true when a codex send found the turn healthy and queued
	// the message for the thread's next turn instead of interrupting it.
	Queued bool `json:"queued,omitempty"`
	// Midturn is true when the message went into a session that was
	// mid-turn (a Midturn send). Confirmed stays false then: no new turn
	// starts to be seen. Absent on a send that went in between turns.
	Midturn bool `json:"midturn,omitempty"`
	// Coalesced is true when a doorbell send succeeded without sending
	// because the session was busy or already had a doorbell waiting.
	Coalesced   bool   `json:"coalesced,omitempty"`
	Bytes       int    `json:"bytes,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
	Correlation string `json:"correlation,omitempty"`
}

// sendAmpThread resolves which amp thread a send resumes. An explicit
// thread suffix wins (its shape is validated); otherwise the instance's
// current thread is used: the newest `sessions run` log first (found even
// when amp can't see the thread — archived, or the runner mapping never
// learned it), else the newest thread listed on the instance's runner.
// No thread anywhere is not_found with a hint at the equivalent sessions
// run.
func sendAmpThread(ctx context.Context, src transcript.Source, want string) (string, error) {
	if want != "" {
		if !transcript.ValidAmpThreadID(want) {
			return "", Refuse(safesend.ReasonInvalid, "%q is not an amp thread id", want)
		}
		return want, nil
	}
	threads, err := retire.LiveAmpThreads(ctx, src)
	if err != nil {
		// A listing failure (amp gone, CLI error) with no recorded
		// thread is still "nothing to resume": the run hint is what
		// the caller needs, not amp's stderr.
		return "", Refuse(safesend.ReasonNotFound, "no amp thread found for %s: run `agentmux sessions run -thread <T-id> -file <msg> %s@<host>` to continue the worker's own thread", src.Instance, src.Instance)
	}
	return threads[0], nil
}

// CleanText trims and validates message text.
func CleanText(raw string) (string, error) {
	text := strings.TrimRight(raw, "\n")
	if strings.TrimSpace(text) == "" {
		return "", errors.New("empty message")
	}
	if len(text) > safesend.MaxTextBytes {
		return "", fmt.Errorf("message is over %d bytes", safesend.MaxTextBytes)
	}
	if !utf8.ValidString(text) {
		return "", errors.New("message is not valid UTF-8")
	}
	// Control characters could end the bracketed paste early or drive the
	// TUI (an ESC sequence); only newlines and tabs are allowed.
	for _, r := range text {
		if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f {
			return "", fmt.Errorf("message contains control character %U", r)
		}
	}
	return text, nil
}

// Send delivers one message to a local session with readiness checks, the
// provenance prefix and an audit entry. It never returns an error: the
// result says why it didn't send.
func (e Env) Send(ctx context.Context, req SendRequest) SendResult {
	res := SendResult{Address: req.Address, Correlation: req.Correlation}
	// Every attempt is audited, refusals included (AMUX-154): in the
	// instance's run user's log once the instance is known, else in the
	// caller's own.
	audit := auditAttempt{principal: req.By, via: req.Via, from: req.From, correlation: req.Correlation, address: req.Address}
	audit.bytes, audit.sha256 = safesend.Digest(req.Text)
	finish := func(err error) SendResult {
		if err != nil {
			r := AsError(err)
			res.OK, res.Reason, res.Retryable, res.Detail = false, r.Reason, r.Reason.Retryable(), r.Detail
			res.StuckSHA256 = r.StuckSHA256
		} else {
			res.OK = true
		}
		audit.thread = res.Thread
		if res.SHA256 != "" {
			audit.bytes, audit.sha256 = res.Bytes, res.SHA256
		}
		// An amp or codex send resumes the worker's thread through the
		// run path; its outcome says so, so the audit log never claims a
		// terminal paste.
		outcome, detail := "delivered", ""
		if err != nil {
			outcome, detail = refusalOutcome(err)
		} else if res.Agent == "amp" || res.Agent == "codex" {
			outcome = "resumed"
			if res.Queued {
				outcome = "queued"
			}
		} else if res.Midturn {
			outcome = "midturn"
		}
		audit.write(outcome, detail)
		return res
	}

	addr, err := address.Parse(req.Address)
	if err != nil {
		return finish(Refuse(safesend.ReasonInvalid, "%v", err))
	}
	audit.address = addr.Session().String()
	audit.path = auditPathFor(addr)
	res.Thread = addr.Thread
	prov := safesend.Provenance{Via: req.Via, By: req.By, From: req.From}
	if err := prov.Validate(); err != nil {
		return finish(Refuse(safesend.ReasonInvalid, "%v", err))
	}
	if req.Correlation != "" && !safesend.ValidToken(req.Correlation) {
		return finish(Refuse(safesend.ReasonInvalid, "correlation %q: want 1-64 of letters, digits and ._:@/-", req.Correlation))
	}
	if req.Midturn && req.Doorbell {
		return finish(Refuse(safesend.ReasonInvalid, "-midturn and -doorbell cannot be combined"))
	}
	if req.Resend && req.Doorbell {
		return finish(Refuse(safesend.ReasonInvalid, "-resend and -doorbell cannot be combined"))
	}
	text, err := CleanText(req.Text)
	if err != nil {
		return finish(Refuse(safesend.ReasonInvalid, "%v", err))
	}
	message := prov.Compose(text)
	res.Bytes, res.SHA256 = safesend.Digest(message)

	if _, err := parseLocal(req.Address); err != nil {
		return finish(err)
	}
	src, _, err := Source(addr)
	if err != nil {
		return finish(err)
	}
	res.Agent = src.Agent

	// Refuse to send at all if the log can't be written.
	auditPath := auditLog(src.Home)
	audit.path = auditPath
	if err := checkAuditWritable(auditPath); err != nil {
		return finish(Refuse(safesend.ReasonFailed, "audit log %s not writable: %v", auditPath, err))
	}

	if req.Midturn && src.Agent != "claude-code" {
		return finish(Refuse(safesend.ReasonUnsupported, "-midturn is only supported for claude-code instances, not %s", src.Agent))
	}
	if req.Resend && src.Agent != "claude-code" {
		return finish(Refuse(safesend.ReasonUnsupported, "-resend is only supported for claude-code instances, not %s", src.Agent))
	}
	if src.Agent == "amp" {
		if req.Doorbell {
			err = Refuse(safesend.ReasonUnsupported, "-doorbell is not supported for amp instances: poll `sessions status` for the thread state instead")
		} else {
			err = sendAmpResume(ctx, src, addr, message, &res)
		}
	} else if src.Agent == "codex" {
		if req.Doorbell {
			err = Refuse(safesend.ReasonUnsupported, "-doorbell is not supported for codex instances: poll `sessions status` for the thread state instead")
		} else {
			err = sendCodexResume(ctx, src, addr, message, &res)
		}
	} else {
		err = e.sendTmux(ctx, addr.Instance, src.Agent, message, req, &res)
	}
	return finish(err)
}

// checkAuditWritable opens the log for appending and writes nothing. It
// leaves no file of its own for a send at the same moment to trip over.
func checkAuditWritable(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// sendTmux delivers to a TUI agent through the local daemon: check the pane,
// paste as one message, submit, see that it has left the input box, then
// watch for the turn starting. A message of agentmux's own that an earlier
// send left stuck in the box is submitted first; a Resend only ever submits
// its own message that way, and pastes nothing. Sends to
// one session take turns (see sendTurn): the check and the paste are one step
// that nothing else typing into the session can come between.
func (e Env) sendTmux(ctx context.Context, instance, agent, message string, req SendRequest, res *SendResult) error {
	c, err := e.dial()
	if err != nil {
		return err
	}
	defer c.Close()

	instances, err := c.ListInstances(ctx)
	if err != nil {
		return err
	}
	live, started := false, time.Time{}
	for _, inst := range instances {
		if inst.Name == instance {
			live = inst.Status != pb.Status_STATUS_DEAD && inst.TmuxSession != ""
			if inst.StartedAtUnix > 0 {
				started = time.Unix(inst.StartedAtUnix, 0)
			}
		}
	}
	if !live {
		return Refuse(safesend.ReasonDead, "%s has no live session", instance)
	}

	turn, err := newSendTurn(instance)
	if err != nil {
		return err
	}
	defer turn.done()
	if !req.Doorbell && !req.Midturn {
		// These two never wait for a turn to end, so they don't queue
		// behind sends that do.
		turn.queue()
	}

	start := time.Now()
	deadline := start.Add(req.Wait)
	turnDeadline := start.Add(max(req.Wait, sendTurnGrace))
	boxDeadline := start.Add(max(req.Wait, sendBoxWait))
	var draftSince time.Time
	midturn := false
	// resent is set when this very message was stuck in the box already and
	// has now gone: there is nothing left to paste.
	resent := false
	entry := safesend.AuditEntry{Principal: req.By, Via: req.Via, From: req.From, Correlation: req.Correlation}
	entry.Bytes, entry.SHA256 = safesend.Digest(message)
	if entry.Via == "" {
		entry.Via = "run"
	}
	entry.Address = address.Address{Instance: instance, Host: address.LocalHostName()}.String()
ready:
	for {
		mine, err := turn.take()
		if err != nil {
			return Refuse(safesend.ReasonFailed, "taking a turn to send to %s: %v", instance, err)
		}
		if !mine && !req.Doorbell && time.Now().Before(deadline) {
			if err := sleepCtx(ctx, sendTurnPoll); err != nil {
				return err
			}
			continue
		}
		pane, err := c.ViewPane(ctx, &pb.ViewPaneRequest{Instance: instance, Escapes: true})
		if err != nil {
			return err
		}
		state := safesend.Classify(agent, pane.Content)
		midturn = false
		if state == safesend.StateBusy && req.Midturn {
			state = safesend.ClassifyMidturn(agent, pane.Content)
			midturn = state == safesend.StateReady
		}
		if state != safesend.StateDraft || !mine {
			draftSince = time.Time{}
		}
		if !mine {
			// Whatever else the pane shows may be the other sender's doing,
			// so only a running turn settles it.
			if state == safesend.StateBusy && req.Doorbell {
				res.Coalesced = true
				return nil
			}
			if state == safesend.StateBusy && !req.Midturn {
				return Refuse(safesend.ReasonBusy, "%s is mid-turn", instance)
			}
			if !time.Now().Before(turnDeadline) {
				return Refuse(safesend.ReasonBusy, "something else is typing into %s", instance)
			}
			if err := sleepCtx(ctx, sendTurnPoll); err != nil {
				return err
			}
			continue
		}
		if !safesend.BoxShown(agent, pane.Content) &&
			(state == safesend.StateReady || state == safesend.StateDraft && time.Since(started) < sendYoung) {
			// Still loading, or showing something else: a paste would go in
			// blind. The ❯ lines of a new session's chat aren't a draft.
			if !time.Now().Before(boxDeadline) {
				return Refuse(safesend.ReasonBusy, "%s isn't showing its input box yet", instance)
			}
			draftSince = time.Time{}
			turn.release()
			if err := sleepCtx(ctx, sendTurnPoll); err != nil {
				return err
			}
			continue
		}
		if req.Resend && state != safesend.StatePrompt && safesend.BoxShown(agent, pane.Content) {
			// Settled before any waiting: a message that has gone won't come
			// back, whatever the session is doing. The same words with no
			// record of being stuck are likely someone recalling them, so
			// those are a draft below: not pressed, and not called gone.
			stuck, ours := turn.stuckIn(agent, pane.Content, started)
			bare, err := CleanText(req.Text)
			if err != nil {
				return Refuse(safesend.ReasonInvalid, "%v", err)
			}
			if n, sum := safesend.Digest(bare); ours && stuck.Entry.Via == "run" && stuck.Entry.SHA256 == sum {
				// A run's message has no provenance line.
				message, entry.Bytes, entry.SHA256 = bare, n, sum
				res.Bytes, res.SHA256 = n, sum
			}
			recalled := safesend.UnsentIn(agent, pane.Content, message) == safesend.UnsentExact ||
				safesend.UnsentIn(agent, pane.Content, bare) == safesend.UnsentExact
			if ours && stuck.Entry.SHA256 != entry.SHA256 || !ours && !recalled {
				return refuseGone(instance)
			}
		}
		if state == safesend.StateReady || state == safesend.StateBusy {
			if _, unsent := safesend.UnsentDigest(agent, pane.Content); !unsent {
				turn.forget()
			}
		}
		switch state {
		case safesend.StateReady:
			if young := sendStartup - time.Since(started); young > 0 {
				turn.release()
				if err := sleepCtx(ctx, min(young, sendTurnPoll)); err != nil {
					return err
				}
				continue
			}
			break ready
		case safesend.StateBusy:
			if req.Doorbell {
				res.Coalesced = true
				return nil
			}
			if left := time.Until(deadline); left > 0 {
				// Keep the place in the queue, not the input.
				turn.release()
				if err := sleepCtx(ctx, min(left, 2*time.Second)); err != nil {
					return err
				}
				continue
			}
			return Refuse(safesend.ReasonBusy, "%s is mid-turn", instance)
		case safesend.StatePrompt:
			return Refuse(safesend.ReasonPrompt, "%s is showing a prompt that needs a person", instance)
		case safesend.StateDraft:
			stuck, ours := turn.stuckIn(agent, pane.Content, started)
			if req.Doorbell && !ours && safesend.PendingPaste(agent, pane.Content) {
				res.Coalesced = true
				return nil
			}
			// The daemon presses Enter even if the sender that asked has
			// died, so its paste is gone a moment later. Look again before
			// calling it someone's draft.
			if draftSince.IsZero() {
				draftSince = time.Now()
			}
			if time.Since(draftSince) < sendDraftRecheck {
				if err := sleepCtx(ctx, sendTurnPoll); err != nil {
					return err
				}
				continue
			}
			if ours {
				held, last, pressed := pressUntilSent(ctx, c, instance, started, time.Time{}, func(pane string) safesend.Unsent {
					box, unsent := safesend.UnsentDigest(agent, pane)
					switch {
					case !unsent:
						return safesend.UnsentIn(agent, pane, message) // none, or a box that can't be made out
					case box == stuck.Box:
						return safesend.UnsentExact
					}
					return safesend.UnsentUnclear
				})
				same := stuck.Entry.SHA256 == entry.SHA256
				switch {
				case held == safesend.UnsentExact && same:
					return refuseStuck(entry.SHA256, "the message is still in %s's input box: Enter didn't take", instance)
				case held == safesend.UnsentExact:
					return refuseStuck(stuck.Entry.SHA256, "an earlier message is stuck in %s's input box: Enter didn't take", instance)
				case req.Resend && !pressed && held == safesend.UnsentNone:
					// Someone else submitted or cleared it since the last look.
					return refuseGone(instance)
				case req.Resend && held == safesend.UnsentUnclear && safesend.BoxShown(agent, last):
					return refuseGone(instance)
				case held == safesend.UnsentUnclear:
					return Refuse(safesend.ReasonDraft, "%s has unsent text in its input box", instance)
				}
				turn.forget()
				if same {
					resent = true
					break ready
				}
				late := stuck.Entry
				late.Time, late.Outcome, late.Detail = time.Now().UTC(), "delivered", "submitted by a later send"
				if midturn = safesend.Classify(agent, pane.Content) == safesend.StateBusy; midturn {
					late.Outcome = "midturn"
				}
				if err := safesend.Append(turn.audit, late); err != nil {
					fmt.Fprintf(os.Stderr, "warning: writing audit log: %v\n", err)
				}
				// Let its turn show before looking at the pane again.
				draftSince = time.Time{}
				if err := sleepCtx(ctx, sendSettle); err != nil {
					return err
				}
				continue
			}
			return Refuse(safesend.ReasonDraft, "%s has unsent text in its input box", instance)
		default:
			return Refuse(safesend.ReasonUnsupported, "no readiness check for agent %q", agent)
		}
	}

	if !resent {
		if req.Resend {
			return refuseGone(instance) // whatever the pane said, a resend never pastes
		}
		if agent == "claude-code" {
			entry.Time = time.Now().UTC()
			turn.remember(pasted{Entry: entry, Box: safesend.BoxDigest(message)})
		}
		resp, err := c.SendText(ctx, &pb.SendTextRequest{Instance: instance, Text: message, Submit: true})
		if err != nil {
			return err
		}
		if !resp.Ok {
			return Refuse(safesend.ReasonFailed, "%s", resp.Message)
		}
	}
	submitted := time.Now()

	// Watch the message leave the input box, then for the turn starting. The
	// input is held until the message has gone, so the next sender doesn't
	// take it for a draft, and for a moment more so that it sees the turn
	// this one started. Once the message has been seen to go, the same text
	// in the box is someone recalling it, and is left alone.
	held, gone := true, resent
	for held || !midturn && time.Since(submitted) < req.Confirm {
		err := sleepCtx(ctx, sendTurnPoll)
		var pane *pb.ViewPaneResponse
		if err == nil {
			pane, err = c.ViewPane(ctx, &pb.ViewPaneRequest{Instance: instance, Escapes: true})
		}
		if err != nil {
			if !held || gone {
				break // sent; only its turn wasn't seen
			}
			if ctx.Err() == nil && time.Since(submitted) < sendBlindMax {
				continue
			}
			return Refuse(safesend.ReasonFailed, "pasted into %s, but couldn't see whether it was sent: %v", instance, err)
		}
		if !gone && safesend.UnsentIn(agent, pane.Content, message) != safesend.UnsentNone {
			if !held {
				// The paste showed up late. Take the input back.
				if held, _ = turn.take(); !held {
					continue
				}
			}
			unsent, last, _ := pressUntilSent(ctx, c, instance, started, submitted, func(pane string) safesend.Unsent {
				return safesend.UnsentIn(agent, pane, message)
			})
			if unsent != safesend.UnsentNone {
				stuck := pasted{Entry: entry, Box: safesend.BoxDigest(message)}
				if box, ok := safesend.UnsentDigest(agent, last); ok && unsent == safesend.UnsentExact {
					stuck.Box = box
				}
				turn.remember(stuck)
				return refuseStuck(entry.SHA256, "the message is still in %s's input box: Enter didn't take", instance)
			}
			gone, submitted = true, time.Now()
			continue
		}
		if safesend.Classify(agent, pane.Content) == safesend.StateBusy && !midturn {
			res.Confirmed = true
			if held {
				turn.forget()
			}
			break
		}
		if held && (midturn || time.Since(submitted) >= sendSettle) {
			turn.forget()
			turn.done()
			held = false
		}
	}
	at := submitted.UTC()
	res.SubmittedAt = &at
	// A session that was busy already would confirm nothing.
	res.Midturn = midturn
	return nil
}

// sendAmpResume delivers to an amp instance by resuming its thread through
// the `sessions run` path — never by pasting into the runner's terminal,
// which starts a new thread on amp's default model instead of the
// host-configured mode (and whose output nobody reads). The thread is the
// address's own suffix, else the instance's current thread (see
// sendAmpThread). The resume carries the provenance prefix as its text,
// exactly like a TUI send; the result's address and thread name the
// resumed thread, confirmed once the run reports the worker running.
//
// A send is always a nudge, so the resume sets InterruptStalled: when the
// thread's run is still working yet its stream log has gone quiet past
// session.AmpRunStalledAfter, the stuck local run child is stopped before
// the continue spawns, and the nudge starts a fresh turn instead of
// queuing behind one that never ends under a queue-default amp setting.
// A healthy running turn is never preempted — only a stalled one — and an
// explicit `sessions run -thread` continue never interrupts at all.
//
// The resumed run appends to the thread's own stream log, which is how
// status and read confirm the worker is running — nothing here pastes
// into the runner's terminal, so a send can never start an amp thread.
//
// The old contract waited for a thread-local runner to go idle (busy past
// -wait refused); resumes have no separate wait, they continue the thread
// the worker already owns.
func sendAmpResume(ctx context.Context, src transcript.Source, addr address.Address, message string, res *SendResult) error {
	thread, terr := sendAmpThread(ctx, src, addr.Thread)
	if terr != nil {
		return terr
	}
	runRes, rerr := Env{}.run(ctx, RunRequest{Address: address.Address{Instance: addr.Instance, Host: addr.Host, Thread: thread}.String(), Text: message, InterruptStalled: true})
	if rerr != nil {
		return rerr
	}
	res.Address = runRes.Address
	res.Thread = runRes.Thread
	res.Confirmed = runRes.State == "running"
	now := time.Now().UTC()
	res.SubmittedAt = &now
	return nil
}
