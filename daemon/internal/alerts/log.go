package alerts

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Log is the record, shared by every process that alerts for one user, of
// when each kind last sent and which sessions' logins have been reported.
type Log struct {
	dir string
	now func() time.Time
}

// LogFor returns the log kept in home. Only that user may write to it: a
// root process must not follow paths the user controls.
func LogFor(home string) *Log {
	return LogAt(home, time.Now)
}

// LogAt is LogFor with its own clock, for tests.
func LogAt(home string, now func() time.Time) *Log {
	return &Log{dir: filepath.Join(home, ".local", "state", "agentmux"), now: now}
}

type logState struct {
	LastSent map[string]time.Time  `json:"last_sent,omitempty"`
	Logins   map[string]loginState `json:"logins,omitempty"`
	Tools    map[string]toolState  `json:"tools,omitempty"`
}

// toolState is what checks of a program all sessions share have found.
type toolState struct {
	Checked     time.Time `json:"checked,omitzero"`
	BrokenSince time.Time `json:"broken_since,omitzero"`
	Told        time.Time `json:"told,omitzero"`
}

// loginState is what has been said about one session's login.
type loginState struct {
	// Expired is when the expiry check reported the login expired. That
	// check clears it once the login is good again.
	Expired time.Time `json:"expired,omitzero"`
	// Failed is when thread watch reported a failed login. Nothing reliably
	// says it's over, so it counts for loginFailedFor and no longer.
	Failed time.Time `json:"failed,omitzero"`
}

const loginFailedFor = 24 * time.Hour

// LoginStage is what an auth_failed alert says about a login.
type LoginStage int

const (
	LoginExpiring LoginStage = iota // it still works, but not for long
	LoginExpired
	LoginFailed
)

func (l *Log) path() string { return filepath.Join(l.dir, "alerts.json") }

func (l *Log) read() (logState, error) {
	var s logState
	data, err := os.ReadFile(l.path())
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return logState{}, fmt.Errorf("parsing %s: %w", l.path(), err)
	}
	return s, nil
}

// update changes the log under a lock, since many sessions' checks run in the
// same second. A log that can't be parsed is started again. fn returns false
// to leave the file alone.
func (l *Log) update(fn func(*logState) bool) error {
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(l.dir, "alerts.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("locking alert log: %w", err)
	}

	s, _ := l.read()
	if s.LastSent == nil {
		s.LastSent = map[string]time.Time{}
	}
	if s.Logins == nil {
		s.Logins = map[string]loginState{}
	}
	if !fn(&s) {
		return nil
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(l.dir, ".alerts-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), l.path())
}

func (l *Log) updateTool(tool string, fn func(*toolState)) error {
	return l.update(func(s *logState) bool {
		if s.Tools == nil {
			s.Tools = map[string]toolState{}
		}
		t := s.Tools[tool]
		fn(&t)
		s.Tools[tool] = t
		return true
	})
}

// ToolCheckDue reports whether nobody has checked tool in the last every,
// and if so marks it checked now, so many sessions share one check. If the
// log can't be used the answer is yes.
func (l *Log) ToolCheckDue(tool string, every time.Duration) bool {
	due := true
	_ = l.updateTool(tool, func(t *toolState) {
		now := l.now().UTC()
		age := now.Sub(t.Checked)
		if due = age >= every || age < 0; due {
			t.Checked = now
		}
	})
	return due
}

// ToolBroken records that tool doesn't work, and reports whether to say so:
// once, when it has been broken for at least after. If the log can't be used
// the answer is no, since nothing would stop the next check saying it again.
func (l *Log) ToolBroken(tool string, after time.Duration) (bool, error) {
	news := false
	err := l.updateTool(tool, func(t *toolState) {
		now := l.now().UTC()
		if t.BrokenSince.IsZero() {
			t.BrokenSince = now
		}
		if t.Told.IsZero() && now.Sub(t.BrokenSince) >= after {
			t.Told, news = now, true
		}
	})
	return news && err == nil, err
}

// ToolUntold undoes ToolBroken's yes when the message wasn't sent.
func (l *Log) ToolUntold(tool string) error {
	return l.updateTool(tool, func(t *toolState) { t.Told = time.Time{} })
}

// ToolWorks ends an outage, so the next one is reported again.
func (l *Log) ToolWorks(tool string) error {
	if s, err := l.read(); err == nil && s.Tools[tool].BrokenSince.IsZero() {
		return nil
	}
	return l.updateTool(tool, func(t *toolState) { t.BrokenSince, t.Told = time.Time{}, time.Time{} })
}

// Sent records that a message of kind was sent now.
func (l *Log) Sent(kind string) error {
	return l.update(func(s *logState) bool {
		s.LastSent[kind] = l.now().UTC()
		return true
	})
}

// LastSent returns when each kind last sent. Kinds with no record are absent.
func (l *Log) LastSent() (map[string]time.Time, error) {
	s, err := l.read()
	return s.LastSent, err
}

// ClaimLogin reports whether an alert about instance's login is news, and if
// so marks it as said, so the expiry check and thread watch don't both report
// one broken login. A warning that it will expire doesn't stop the later
// alert that it has. Each caller still keeps itself from repeating.
//
// If the log can't be used the answer is yes: twice is better than never.
func (l *Log) ClaimLogin(instance string, stage LoginStage) (bool, error) {
	news := true
	err := l.update(func(s *logState) bool {
		login := s.Logins[instance]
		now := l.now().UTC()
		failedLately := !login.Failed.IsZero() && now.Sub(login.Failed) < loginFailedFor
		switch stage {
		case LoginExpiring:
			news = !failedLately
			return false
		case LoginExpired:
			news = !failedLately
			login.Expired = now
		case LoginFailed:
			if !login.Expired.IsZero() {
				news = false
				return false
			}
			login.Failed = now
		}
		s.Logins[instance] = login
		return true
	})
	return news, err
}

// ReleaseLogin undoes a claim whose message couldn't be sent.
func (l *Log) ReleaseLogin(instance string, stage LoginStage) error {
	return l.update(func(s *logState) bool {
		login := s.Logins[instance]
		switch stage {
		case LoginExpired:
			login.Expired = time.Time{}
		case LoginFailed:
			login.Failed = time.Time{}
		}
		return s.setLogin(instance, login)
	})
}

// LoginGood clears an expired login, once it has been renewed. It is called
// on every check, so it only writes when there is something to clear.
func (l *Log) LoginGood(instance string) error {
	if s, err := l.read(); err == nil && s.Logins[instance].Expired.IsZero() {
		return nil
	}
	return l.update(func(s *logState) bool {
		return s.setLogin(instance, loginState{})
	})
}

func (s *logState) setLogin(instance string, login loginState) bool {
	if login == (loginState{}) {
		delete(s.Logins, instance)
	} else {
		s.Logins[instance] = login
	}
	return true
}
