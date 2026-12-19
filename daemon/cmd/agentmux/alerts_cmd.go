package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/user"
	"strings"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/alerts"
	"github.com/m-rk/agentmux/daemon/internal/discordnotify"
	"github.com/m-rk/agentmux/daemon/internal/runas"
)

// alertSender sends identity's alerts, with job naming the command in its
// log lines. The doctor and the Paseo update run as root on Linux, and root
// must not write under a home the user controls, so there the record is
// written by a child running as that user.
func alertSender(identity *user.User, job string) alerts.Sender {
	s := alerts.Sender{
		Home: identity.HomeDir,
		Logf: func(format string, args ...any) { log.Printf(job+": "+format, args...) },
	}
	if os.Geteuid() == 0 && identity.Uid != "0" {
		s.Record = func(kind string) error {
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			out, err := runas.CommandContext(ctx, identity.Username, exe, "notify", "record-sent", kind).CombinedOutput()
			if err != nil {
				return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
			}
			return nil
		}
	}
	return s
}

// runNotifyRecordSent is `agentmux notify record-sent KIND`, the child half of
// alertSender. It isn't in the usage text.
func runNotifyRecordSent(args []string) {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: agentmux notify record-sent KIND")
		os.Exit(2)
	}
	if _, ok := alerts.Find(args[0]); !ok {
		log.Fatalf("notify record-sent: unknown kind %q", args[0])
	}
	if err := alerts.LogFor(runas.CurrentUserHome()).Sent(args[0]); err != nil {
		log.Fatalf("notify record-sent: %v", err)
	}
}

// alertRow is one kind in `notify list`.
type alertRow struct {
	Kind     string     `json:"kind"`
	On       bool       `json:"on"`
	LastSent *time.Time `json:"last_sent,omitempty"`
	About    string     `json:"about"`
}

func alertRows(settings alerts.Settings, last map[string]time.Time) []alertRow {
	rows := make([]alertRow, 0, len(alerts.Kinds))
	for _, k := range alerts.Kinds {
		row := alertRow{Kind: k.Name, On: settings.Sends("", k.Name), About: k.About}
		if t, ok := last[k.Name]; ok {
			row.LastSent = &t
		}
		rows = append(rows, row)
	}
	return rows
}

// runNotifyList is `agentmux notify list`: every kind of alert, whether the
// host sends it, when it last did, and which sessions differ. It exits 1 when
// the switches have a mistake in them, so it can check an edit.
func runNotifyList(args []string) {
	fs := flag.NewFlagSet("notify list", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "print machine-readable JSON instead of a table")
	fs.Parse(args)

	home := runas.CurrentUserHome()
	settings, settingsErr := alerts.Load(alerts.SettingsPath(home))
	last, err := alerts.LogFor(home).LastSent()
	if err != nil {
		fmt.Fprintf(os.Stderr, "notify list: can't tell when alerts were last sent: %v\n", err)
	}
	rows := alertRows(settings, last)

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(struct {
			Kinds     []alertRow                 `json:"kinds"`
			Instances map[string]alerts.Switches `json:"instances,omitempty"`
		}{rows, settings.Instances}); err != nil {
			log.Fatalf("notify list: %v", err)
		}
	} else {
		fmt.Printf("%-16s %-4s %-17s %s\n", "KIND", "ON", "LAST SENT", "ABOUT")
		names := make([]string, 0, len(rows))
		for _, r := range rows {
			names = append(names, r.Kind)
			sent := "none recorded"
			if r.LastSent != nil {
				sent = r.LastSent.Local().Format("2006-01-02 15:04")
			}
			fmt.Printf("%-16s %-4s %-17s %s\n", r.Kind, alerts.OnOff(r.On), sent, r.About)
		}
		for _, line := range settings.Summary(names...) {
			if strings.HasPrefix(line, "alerts for ") {
				fmt.Println(line)
			}
		}
	}

	if cfg, err := discordnotify.Load(discordnotify.PathForHome(home)); err != nil {
		fmt.Fprintf(os.Stderr, "notify list: loading Discord config: %v\n", err)
	} else if cfg.WebhookURL == "" {
		fmt.Fprintln(os.Stderr, "Discord isn't set up for this user, so nothing is sent; see `agentmux notify discord setup`")
	}
	if settingsErr != nil {
		fmt.Fprintf(os.Stderr, "notify list: %v\nUntil that's fixed, thread watch won't start and everything else uses the defaults shown.\n", settingsErr)
		os.Exit(1)
	}
}
