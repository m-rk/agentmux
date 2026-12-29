package collab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// answersServer records bot calls and serves canned reactions.
type answersServer struct {
	mu                sync.Mutex
	puts              []string // reaction PUT paths, in order
	botPosts          []map[string]any
	botPaths          []string
	putStatus         int
	messages          []Message
	reactors          map[string][]Author // keyed by decoded emoji
	callbacks         []map[string]any
	cbPaths           []string
	callbackDelay     time.Duration
	callbackSawClick  bool
	clickPath         string
	reactionFailFirst bool
}

func (a *answersServer) server(t *testing.T) *httptest.Server {
	forum := Channel{ID: "forum", GuildID: "guild", Type: 15, AvailableTags: []ForumTag{
		{"t-task", "task"}, {"t-epic", "epic"}, {"t-idea", "idea"},
		{"t-needsme", "needs me"}, {"t-working", "working"}, {"t-blocked", "blocked"},
		{"t-parked", "parked"}, {"t-notnow", "not now"}, {"t-done", "done"}, {"t-failed", "failed"},
		{"t-ask", "ask"}, {"t-pending", "pending"}, {"t-answered", "answered"}, {"t-launched", "launched"},
		{"t-proj", "mergentic"},
	}}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		path := r.URL.EscapedPath()
		switch {
		case r.Method == http.MethodPut && strings.Contains(path, "/reactions/"):
			a.puts = append(a.puts, path)
			if a.reactionFailFirst && len(a.puts) == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if a.putStatus != 0 {
				w.WriteHeader(a.putStatus)
				_, _ = w.Write([]byte(`{"message":"Missing Permissions"}`))
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.Contains(path, "/reactions/"):
			emoji, _ := url.PathUnescape(path[strings.Index(path, "/reactions/")+len("/reactions/"):])
			writeJSON(t, w, a.reactors[emoji])
		case path == "/api/channels/forum/threads" && r.Method == http.MethodPost:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			a.botPosts, a.botPaths = append(a.botPosts, body), append(a.botPaths, path)
			writeJSON(t, w, Channel{ID: "900"})
		case path == "/api/channels/900/messages" && r.Method == http.MethodPost:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			a.botPosts, a.botPaths = append(a.botPosts, body), append(a.botPaths, path)
			writeJSON(t, w, Message{ID: "501", ChannelID: "900"})
		case path == "/api/channels/900/messages":
			writeJSON(t, w, a.messages)
		case path == "/api/channels/forum":
			writeJSON(t, w, forum)
		case path == "/api/channels/900":
			writeJSON(t, w, Channel{ID: "900", ParentID: "forum", AppliedTags: []string{"t-ask"}})
		case path == "/hook" && r.Method == http.MethodPost:
			writeJSON(t, w, Message{ID: "500", ChannelID: "900"})
		case strings.HasPrefix(path, "/api/interactions/"):
			if _, err := os.Stat(a.clickPath); err == nil {
				a.callbackSawClick = true
			}
			if a.callbackDelay > 0 {
				time.Sleep(a.callbackDelay)
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			a.callbacks, a.cbPaths = append(a.callbacks, body), append(a.cbPaths, path)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestHandleInteractionRecordsAndReactsAfterSlowCallback(t *testing.T) {
	a := &answersServer{callbackDelay: interactionAckBudget + 100*time.Millisecond}
	s := a.server(t)
	defer s.Close()
	l := newListener(t, s)
	a.clickPath = l.Store.Path
	if err := l.HandleInteraction(context.Background(), interactionJSON(t, "777", "forum", "ask:Ship it")); err != nil {
		t.Fatal(err)
	}
	clicks, err := l.Store.load()
	if err != nil || len(clicks) != 1 {
		t.Fatalf("clicks = %#v, err %v", clicks, err)
	}
	if a.callbackSawClick {
		t.Fatal("click was recorded before the acknowledgement callback")
	}
	if len(a.puts) != 1 {
		t.Fatalf("reactions = %v", a.puts)
	}
}

func TestHandleInteractionRetriesReceivedReaction(t *testing.T) {
	a := &answersServer{reactionFailFirst: true}
	s := a.server(t)
	defer s.Close()
	l := newListener(t, s)
	if err := l.HandleInteraction(context.Background(), interactionJSON(t, "777", "forum", "ask:Ship it")); err != nil {
		t.Fatal(err)
	}
	if len(a.puts) != 2 {
		t.Fatalf("reactions = %v", a.puts)
	}
}

func TestPostAskSeedsReactionsInOrder(t *testing.T) {
	a := &answersServer{}
	s := a.server(t)
	defer s.Close()
	thread, msg, err := asksClientFor(s.URL).PostAsk(context.Background(), "T", "b", nil, AskOptions{Reactions: []string{"1️⃣", "2️⃣", "⏸️"}})
	if err != nil || thread != "900" || msg != "500" {
		t.Fatalf("got %q %q %v", thread, msg, err)
	}
	if len(a.puts) != 3 {
		t.Fatalf("puts = %v", a.puts)
	}
	for i, emoji := range []string{"1️⃣", "2️⃣", "⏸️"} {
		want := "/api/channels/900/messages/500/reactions/" + url.PathEscape(emoji) + "/@me"
		if a.puts[i] != want {
			t.Fatalf("put %d = %s, want %s", i, a.puts[i], want)
		}
	}
}

func TestPostAskReactionFailureKeepsIDs(t *testing.T) {
	a := &answersServer{putStatus: http.StatusForbidden}
	s := a.server(t)
	defer s.Close()
	thread, msg, err := asksClientFor(s.URL).PostAsk(context.Background(), "T", "b", nil, AskOptions{Reactions: []string{"1️⃣"}})
	var seed *ReactionSeedError
	if !errors.As(err, &seed) || thread != "900" || msg != "500" {
		t.Fatalf("got %q %q %v", thread, msg, err)
	}
}

func TestAskOptionsValidation(t *testing.T) {
	for _, o := range []AskOptions{
		{Reactions: []string{"a b"}},
		{Reactions: []string{"1️⃣", "1️⃣"}},
		{Buttons: []AskButton{{Label: ""}}},
		{Buttons: []AskButton{{Label: "x"}, {Label: "x"}}},
		{Buttons: make([]AskButton, 26)},
		{Buttons: []AskButton{{Label: "x", Style: "rainbow"}}},
	} {
		if o.validate() == nil {
			t.Errorf("accepted %#v", o)
		}
	}
}

func TestPostAskWithButtonsUsesBot(t *testing.T) {
	a := &answersServer{}
	s := a.server(t)
	defer s.Close()
	thread, msg, err := asksClientFor(s.URL).PostAsk(context.Background(), "T", "Context first.\n\npick", nil, AskOptions{Buttons: []AskButton{{Label: "Ship it"}, {Label: "Not now"}}})
	if err != nil || thread != "900" || msg != "900" {
		t.Fatalf("got %q %q %v", thread, msg, err)
	}
	m := a.botPosts[0]["message"].(map[string]any)
	if m["content"] != "Context first.\n\n<@777> pick" {
		t.Fatalf("content = %v", m["content"])
	}
	row := m["components"].([]any)[0].(map[string]any)["components"].([]any)
	if len(row) != 2 || row[0].(map[string]any)["custom_id"] != "ask:Ship it" || row[1].(map[string]any)["label"] != "Not now" {
		t.Fatalf("row = %#v", row)
	}
}

func TestPersistentButtonsUsePanelCustomIDs(t *testing.T) {
	rows := buttonRows([]AskButton{{Label: "Refresh", Persistent: true}, {Label: "Ship it"}}, nil)
	buttons := rows[0]["components"].([]map[string]any)
	if buttons[0]["custom_id"] != "panel:Refresh" || buttons[1]["custom_id"] != "ask:Ship it" {
		t.Fatalf("custom ids = %#v", buttons)
	}
}

func TestPostAskInThreadWithButtons(t *testing.T) {
	a := &answersServer{}
	s := a.server(t)
	defer s.Close()
	id, err := asksClientFor(s.URL).PostAskInThread(context.Background(), "900", "", "q", nil, AskOptions{Buttons: []AskButton{{Label: "A"}}})
	if err != nil || id != "501" || a.botPaths[0] != "/api/channels/900/messages" {
		t.Fatalf("id = %q err = %v paths = %v", id, err, a.botPaths)
	}
}

func TestReadAskReportsOnlyConfiguredUsersReactions(t *testing.T) {
	var one, two MessageReaction
	one.Count, one.Me, one.Emoji.Name = 2, true, "1️⃣"
	two.Count, two.Me, two.Emoji.Name = 1, true, "2️⃣" // bot's own seed only
	a := &answersServer{
		messages: []Message{{ID: "500", WebhookID: "wh", Reactions: []MessageReaction{one, two}}},
		reactors: map[string][]Author{"1️⃣": {{ID: "bot"}, {ID: "777"}}, "2️⃣": {{ID: "bot"}}},
	}
	s := a.server(t)
	defer s.Close()
	got, err := asksClientFor(s.URL).ReadAsk(context.Background(), "900", "")
	if err != nil || len(got) != 1 {
		t.Fatalf("got %v %v", got, err)
	}
	if len(got[0].Answers) != 1 || got[0].Answers[0] != (AskAnswer{Kind: "reaction", Value: "1️⃣", MessageID: "500"}) {
		t.Fatalf("answers = %#v", got[0].Answers)
	}
}

func TestReadAskIgnoresOtherUsersReactions(t *testing.T) {
	var r MessageReaction
	r.Count, r.Emoji.Name = 1, "1️⃣"
	a := &answersServer{
		messages: []Message{{ID: "500", Reactions: []MessageReaction{r}}},
		reactors: map[string][]Author{"1️⃣": {{ID: "778"}}},
	}
	s := a.server(t)
	defer s.Close()
	got, err := asksClientFor(s.URL).ReadAsk(context.Background(), "900", "")
	if err != nil || len(got[0].Answers) != 0 {
		t.Fatalf("got %#v %v", got, err)
	}
}

func TestReadAskIncludesClicksFromConfiguredUser(t *testing.T) {
	a := &answersServer{messages: []Message{{ID: "500"}, {ID: "501"}}}
	s := a.server(t)
	defer s.Close()
	c := asksClientFor(s.URL)
	c.ClicksPath = filepath.Join(t.TempDir(), "clicks.jsonl")
	store := &ClickStore{Path: c.ClicksPath}
	now := time.Now().UTC()
	_, _ = store.Append(Click{ThreadID: "900", MessageID: "500", Label: "Ship it", UserID: "777", Timestamp: now})
	_, _ = store.Append(Click{ThreadID: "900", MessageID: "501", Label: "Spoof", UserID: "778", Timestamp: now})
	_, _ = store.Append(Click{ThreadID: "901", MessageID: "502", Label: "Elsewhere", UserID: "777", Timestamp: now})
	got, err := c.ReadAsk(context.Background(), "900", "")
	if err != nil || len(got) != 2 {
		t.Fatalf("got %v %v", got, err)
	}
	if len(got[0].Answers) != 1 || got[0].Answers[0].Kind != "button" || got[0].Answers[0].Value != "Ship it" || got[0].Answers[0].MessageID != "500" || len(got[1].Answers) != 0 {
		t.Fatalf("answers = %#v / %#v", got[0].Answers, got[1].Answers)
	}
}

func TestReadAskAfterIncludesAnsweredAnchor(t *testing.T) {
	// Answers to the ask live on the message the caller reads *after*.
	var r MessageReaction
	r.Count, r.Emoji.Name = 1, "1️⃣"
	anchor := Message{ID: "500", Reactions: []MessageReaction{r}}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/api/channels/forum":
			writeJSON(t, w, Channel{ID: "forum", AvailableTags: []ForumTag{
				{"t-task", "task"}, {"t-ask", "ask"},
			}})
		case "/api/channels/900":
			writeJSON(t, w, Channel{ID: "900", ParentID: "forum", AppliedTags: []string{"t-ask"}})
		case "/api/channels/900/messages/500":
			writeJSON(t, w, anchor)
		case "/api/channels/900/messages":
			writeJSON(t, w, []Message{})
		default:
			if strings.Contains(req.URL.Path, "/reactions/") {
				writeJSON(t, w, []Author{{ID: "777"}})
				return
			}
			http.NotFound(w, req)
		}
	}))
	defer s.Close()
	got, err := asksClientFor(s.URL).ReadAsk(context.Background(), "900", "500")
	if err != nil || len(got) != 1 || len(got[0].Answers) != 1 || got[0].Answers[0].Value != "1️⃣" {
		t.Fatalf("got %#v %v", got, err)
	}
}

func TestClickStoreFirstClickWins(t *testing.T) {
	store := &ClickStore{Path: filepath.Join(t.TempDir(), "sub", "clicks.jsonl")}
	ok, err := store.Append(Click{ThreadID: "900", MessageID: "500", Label: "A", UserID: "777"})
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, _ := store.Append(Click{ThreadID: "900", MessageID: "500", Label: "B", UserID: "777"}); ok {
		t.Fatal("second click recorded")
	}
}

func TestHandleMessageAcknowledgesConfiguredUserAndStoresMetadata(t *testing.T) {
	a := &answersServer{}
	s := a.server(t)
	defer s.Close()
	l := newListener(t, s)
	raw, _ := json.Marshal(map[string]any{"id": "600", "channel_id": "900", "content": "private reply", "timestamp": "2026-10-08T00:00:00Z", "author": map[string]any{"id": "777"}})
	if err := l.HandleMessage(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	if len(a.puts) != 1 || !strings.Contains(a.puts[0], "/messages/600/reactions/%F0%9F%91%80/@me") {
		t.Fatalf("reactions = %v", a.puts)
	}
	inputs, err := os.ReadFile(l.Store.Path + ".inputs")
	if err != nil || strings.Contains(string(inputs), "private reply") || !strings.Contains(string(inputs), `"message_id":"600"`) {
		t.Fatalf("inputs = %s, %v", inputs, err)
	}
	if _, err := os.Stat(l.Store.Path + ".wake"); err != nil {
		t.Fatalf("wake not written: %v", err)
	}
}

func TestHandleMessageIgnoresBotsOthersAndTestThread(t *testing.T) {
	a := &answersServer{}
	s := a.server(t)
	defer s.Close()
	l := newListener(t, s)
	l.Client.Config.TestThreadID = "901"
	for _, tc := range []struct {
		id, channel, user string
		bot               bool
	}{{"600", "900", "777", true}, {"601", "900", "778", false}, {"602", "901", "777", false}} {
		raw, _ := json.Marshal(map[string]any{"id": tc.id, "channel_id": tc.channel, "author": map[string]any{"id": tc.user, "bot": tc.bot}})
		if err := l.HandleMessage(context.Background(), raw); err != nil {
			t.Fatal(err)
		}
	}
	if len(a.puts) != 0 {
		t.Fatalf("unexpected reactions: %v", a.puts)
	}
}

func TestHandleMessageIgnoresNonAskForumThreads(t *testing.T) {
	a := &answersServer{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/channels/900":
			writeJSON(t, w, Channel{ID: "900", ParentID: "forum", AppliedTags: []string{"t-project"}})
		case "/api/channels/forum":
			writeJSON(t, w, Channel{ID: "forum", AvailableTags: []ForumTag{{"t-task", "task"}, {"t-project", "project"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	l := newListener(t, s)
	raw, _ := json.Marshal(map[string]any{"id": "600", "channel_id": "900", "author": map[string]any{"id": "777"}})
	if err := l.HandleMessage(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	if len(a.puts) != 0 {
		t.Fatalf("unexpected reactions: %v", a.puts)
	}
	if _, err := os.Stat(l.Store.Path + ".inputs"); !os.IsNotExist(err) {
		t.Fatalf("unexpected input store: %v", err)
	}
}

// AMUX-197: ask serve looks when the wake file's time changes, so each
// answer must change it, however close it is to the last one.
func TestEveryQuickAnswerWakesAskServe(t *testing.T) {
	for _, tc := range []struct {
		name      string
		putStatus int
	}{
		{name: "receipts work"},
		{name: "receipts refused", putStatus: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &answersServer{putStatus: tc.putStatus}
			s := a.server(t)
			defer s.Close()
			l := newListener(t, s)
			var last time.Time
			for i := range 20 {
				raw, _ := json.Marshal(map[string]any{"id": fmt.Sprint(600 + i), "channel_id": "900", "timestamp": "2026-10-08T00:00:00Z", "author": map[string]any{"id": "777"}})
				if err := l.HandleMessage(context.Background(), raw); (err != nil) != (tc.putStatus != 0) {
					t.Fatalf("answer %d: %v", i, err)
				}
				info, err := os.Stat(l.Store.Path + ".wake")
				if err != nil {
					t.Fatalf("answer %d: wake not written: %v", i, err)
				}
				if !info.ModTime().After(last) {
					t.Fatalf("answer %d left the wake file as it was", i)
				}
				last = info.ModTime()
			}
		})
	}
}

func interactionJSON(t *testing.T, user, parent, customID string) json.RawMessage {
	raw, err := json.Marshal(map[string]any{
		"id": "i1", "token": "tok", "type": 3, "channel_id": "900",
		"channel": map[string]any{"parent_id": parent},
		"member":  map[string]any{"user": map[string]any{"id": user}},
		"data":    map[string]any{"custom_id": customID},
		"message": map[string]any{"id": "500", "components": []any{map[string]any{"type": 1, "components": []any{
			map[string]any{"type": 2, "style": 1, "label": "Ship it", "custom_id": "ask:Ship it",
				"emoji": map[string]any{"id": "emoji-amp-id", "name": "amp"}},
			map[string]any{"type": 2, "style": 2, "label": "Not now", "custom_id": "ask:Not now"},
		}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func newListener(t *testing.T, s *httptest.Server) *Listener {
	return &Listener{Client: asksClientFor(s.URL), Store: &ClickStore{Path: filepath.Join(t.TempDir(), "clicks.jsonl")}}
}

func TestHandleInteractionRecordsAndDisablesButtons(t *testing.T) {
	a := &answersServer{}
	s := a.server(t)
	defer s.Close()
	l := newListener(t, s)
	if err := l.HandleInteraction(context.Background(), interactionJSON(t, "777", "forum", "ask:Ship it")); err != nil {
		t.Fatal(err)
	}
	clicks, _ := l.Store.load()
	if len(clicks) != 1 || clicks[0].Label != "Ship it" || clicks[0].MessageID != "500" || clicks[0].ThreadID != "900" {
		t.Fatalf("clicks = %#v", clicks)
	}
	if a.cbPaths[0] != "/api/interactions/i1/tok/callback" || a.callbacks[0]["type"] != float64(7) {
		t.Fatalf("callback = %v %#v", a.cbPaths, a.callbacks)
	}
	if len(a.puts) != 1 || !strings.Contains(a.puts[0], "/reactions/%F0%9F%91%80/@me") {
		t.Fatalf("ack reactions = %v", a.puts)
	}
	row := a.callbacks[0]["data"].(map[string]any)["components"].([]any)[0].(map[string]any)["components"].([]any)
	chosen, other := row[0].(map[string]any), row[1].(map[string]any)
	if chosen["disabled"] != true || other["disabled"] != true || chosen["style"] != float64(3) || chosen["label"] != "Ship it ✓" || other["style"] != float64(2) {
		t.Fatalf("row = %#v", row)
	}
	// The click ack keeps the button's emoji; clicks still map by custom id.
	if chosen["emoji"].(map[string]any)["id"] != "emoji-amp-id" {
		t.Fatalf("click ack lost emoji: %#v", chosen)
	}
}

func TestHandleInteractionIgnoresOtherUsers(t *testing.T) {
	a := &answersServer{}
	s := a.server(t)
	defer s.Close()
	l := newListener(t, s)
	if err := l.HandleInteraction(context.Background(), interactionJSON(t, "778", "forum", "ask:Ship it")); err != nil {
		t.Fatal(err)
	}
	if clicks, _ := l.Store.load(); len(clicks) != 0 {
		t.Fatalf("recorded %#v", clicks)
	}
	data := a.callbacks[0]["data"].(map[string]any)
	if a.callbacks[0]["type"] != float64(4) || data["flags"] != float64(64) {
		t.Fatalf("callback = %#v", a.callbacks[0])
	}
}

func TestPanelInteractionDefersAndDeduplicatesByInteraction(t *testing.T) {
	a := &answersServer{}
	s := a.server(t)
	defer s.Close()
	l := newListener(t, s)
	raw := interactionJSON(t, "777", "forum", "panel:Refresh")
	if err := l.HandleInteraction(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	if len(a.callbacks) != 1 || a.callbacks[0]["type"] != float64(6) {
		t.Fatalf("deferred callback = %#v", a.callbacks)
	}
	if _, hasData := a.callbacks[0]["data"]; hasData {
		t.Fatalf("deferred callback unexpectedly has data: %#v", a.callbacks[0])
	}
	clicks, err := l.Store.load()
	if err != nil || len(clicks) != 1 || clicks[0].InteractionID != "i1" || clicks[0].ThreadID != "900" || clicks[0].MessageID != "500" || clicks[0].UserID != "777" || clicks[0].Label != "Refresh" {
		t.Fatalf("panel events = %#v, err %v", clicks, err)
	}
	if err := l.HandleInteraction(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	clicks, _ = l.Store.load()
	if len(clicks) != 1 || len(a.callbacks) != 2 {
		t.Fatalf("duplicate delivery: events=%#v callbacks=%d", clicks, len(a.callbacks))
	}
}

func TestHandleInteractionRefusesNonAskChannelAndSecondClick(t *testing.T) {
	a := &answersServer{}
	s := a.server(t)
	defer s.Close()
	l := newListener(t, s)
	if err := l.HandleInteraction(context.Background(), interactionJSON(t, "777", "elsewhere", "ask:Ship it")); err != nil {
		t.Fatal(err)
	}
	if clicks, _ := l.Store.load(); len(clicks) != 0 {
		t.Fatal("recorded click outside the forum")
	}
	_ = l.HandleInteraction(context.Background(), interactionJSON(t, "777", "forum", "ask:Ship it"))
	_ = l.HandleInteraction(context.Background(), interactionJSON(t, "777", "forum", "ask:Not now"))
	if clicks, _ := l.Store.load(); len(clicks) != 1 || clicks[0].Label != "Ship it" {
		t.Fatalf("clicks = %#v", clicks)
	}
	// Unrelated components are left alone.
	n := len(a.callbacks)
	_ = l.HandleInteraction(context.Background(), interactionJSON(t, "777", "forum", "other:thing"))
	if len(a.callbacks) != n {
		t.Fatal("responded to a foreign component")
	}
}

// TestListenerGatewayHandshake drives the real websocket loop against a fake
// gateway: HELLO, IDENTIFY, then an INTERACTION_CREATE that must be recorded.
func TestListenerGatewayHandshake(t *testing.T) {
	a := &answersServer{}
	api := a.server(t)
	defer api.Close()
	identified := make(chan map[string]any, 1)
	up := websocket.Upgrader{}
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteJSON(map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 60000}})
		var f map[string]any
		if conn.ReadJSON(&f) != nil {
			return
		}
		identified <- f
		_ = conn.WriteJSON(map[string]any{"op": 0, "s": 1, "t": "READY", "d": map[string]any{"session_id": "s", "resume_gateway_url": "ws://unused"}})
		_ = conn.WriteJSON(map[string]any{"op": 0, "s": 2, "t": "INTERACTION_CREATE", "d": json.RawMessage(interactionJSON(t, "777", "forum", "ask:Ship it"))})
		time.Sleep(2 * time.Second)
	}))
	defer gw.Close()
	l := newListener(t, api)
	l.GatewayURL = "ws" + strings.TrimPrefix(gw.URL, "http")
	l.Logf = func(string, ...any) {}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.Run(ctx)
	select {
	case f := <-identified:
		d := f["d"].(map[string]any)
		if f["op"] != float64(2) || d["intents"] != float64(guildMessagesIntent) || d["token"] != "read-token" {
			t.Fatalf("identify = %#v", f)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no IDENTIFY")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if clicks, _ := l.Store.load(); len(clicks) == 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("click not recorded via gateway")
}
