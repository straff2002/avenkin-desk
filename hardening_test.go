package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestWhatWasNotShownWholeCanOnlyBeRefusedFromThePhone(t *testing.T) {
	s, h, web := startDesk(t)
	c := openSession(t, s, h, "/work/app")
	_, m := phone(t, s, web, "POST", "/v1/runs", map[string]any{"prompt": "write it"}, "")
	run := m["id"].(string)
	c.next()
	c.asksTo("abcde", "Write", `{"file_path":"a","content":"`+strings.Repeat("b", maxDetailRunes)+`"}`)
	var q map[string]any
	until(t, func() bool {
		_, m = phone(t, s, web, "GET", "/v1/runs/"+run, nil, "")
		q, _ = m["question"].(map[string]any)
		return q != nil
	})
	if q["needsScreen"] != true || !strings.Contains(q["detail"].(string), "can't be allowed from your phone") {
		t.Fatal(q)
	}
	path := "/v1/runs/" + run + "/answer"
	yes := map[string]any{"decision": "approve", "questionId": "abcde", "replyId": "r1"}
	if code, m := phone(t, s, web, "POST", path, yes, ""); code != 409 || m["error"] != "needs_computer" {
		t.Fatal(code, m)
	}
	if _, m = phone(t, s, web, "GET", "/v1/runs/"+run, nil, ""); m["status"] != "awaiting_input" {
		t.Fatal("the prompt went with the refused answer", m)
	}
	no := map[string]any{"decision": "deny", "questionId": "abcde", "replyId": "r2"}
	if code, m := phone(t, s, web, "POST", path, no, ""); code != 200 {
		t.Fatal(code, m)
	}
	if v := c.next(); v["params"].(map[string]any)["behavior"] != "deny" {
		t.Fatal("the only verdict sent may be the no", v)
	}
}

func TestWhatAVoiceCannotSayOrAScreenCannotShowIsNotApprovedByEar(t *testing.T) {
	for _, c := range []struct{ tool, input, detail string }{
		{"Bash", `{"command":"  "}`, "Run this command:"},
		{"Bash", "{\"command\":\"rm a\u00a0b\"}", "rm a<U+00A0>b"},
		{"Bash", "{\"command\":\"rm a\ufe0f\"}", "rm a<U+FE0F>"},
		{"Bash", "{\"command\":\"rm a\u034f\"}", "rm a<U+034F>"},
		{"Bash", "{\"command\":\"rm a\u2800\"}", "rm a<U+2800>"},
		{"Bash", "{\"command\":\"rm a\u3164\"}", "rm a<U+3164>"},
		{"Write", `{"file_path":"a  b\nc","content":"x"}`, "Write the file a  b<U+000A>c"},
	} {
		if a := describe(c.tool, "", c.input); !a.NeedsScreen || !strings.Contains(a.Detail, c.detail) {
			t.Errorf("%q: by ear %v\n%s", c.input, !a.NeedsScreen, a.Detail)
		}
	}
	// In words that are only read out, an unusual space is still a space.
	if got := cleanBlock("10\u00a0km"); got != "10 km" {
		t.Errorf("%q", got)
	}
}

func TestNamesThatSoundTheSameAreNotBothGiven(t *testing.T) {
	h := newHub(time.Now)
	send := func(toSession) bool { return true }
	first, _ := h.join(claudeName, "Tea Plan", "", send)
	second, _ := h.join(claudeName, "tea-plan", "", send)
	short, _ := h.join(claudeName, "a", "", send)
	if spokenKey(first.name) == spokenKey(second.name) {
		t.Fatal("two sessions sound the same: ", first.name, ", ", second.name)
	}
	pick := func(words string) (*session, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.pick(words)
	}
	if got, err := pick("tea plan"); err != nil || got != first {
		t.Error(got, err)
	}
	if got := h.openAs("the tea plan chat"); got != first.name {
		t.Error(got)
	}
	// One letter is in nearly every name, and isn't taken for the session called that.
	if got, err := pick("banana"); !errors.Is(err, errWhichSession) {
		t.Error("a name of one letter took a question meant for another", got, err)
	}
	if got, err := pick("a"); err != nil || got != short {
		t.Error(got, err)
	}
}

func TestAPastConversationTakesOnlyTheQuestionItWasOpenedFor(t *testing.T) {
	d := startPastDesk(t)
	d.save(time.Hour, "cli", titled("Tea plan"))
	_, m := d.ask("tea", "LONG", "")
	run := m["id"].(string)
	until(t, func() bool { _, err := os.Stat(filepath.Join(d.folder, "started")); return err == nil })
	// Its name doesn't reach it as a plain question, which would skip all that a past conversation is checked for.
	if code, m := phone(t, d.s, d.web, "POST", "/v1/runs", map[string]any{"prompt": "hi", "project": "Tea plan"}, ""); code != 409 || m["error"] != "no_session" {
		t.Fatal(code, m)
	}
	b := d.h.behind(run)
	if b == nil {
		t.Fatal("no past conversation at work")
	}
	phone(t, d.s, d.web, "POST", "/v1/runs/"+run+"/cancel", nil, "")
	d.reaches(run, "cancelled")
	if b.hear(toSession{Type: "ask", Run: "another", Text: "hi"}) {
		t.Fatal("a second question started Claude Code on the conversation again")
	}
	until(t, func() bool { return len(d.h.names()) == 0 })
}

func TestTurningPastConversationsOffStopsTheOneAtWork(t *testing.T) {
	d := startPastDesk(t)
	d.save(time.Hour, "cli", titled("Tea plan"))
	_, m := d.ask("tea", "LONG", "")
	run := m["id"].(string)
	until(t, func() bool { _, err := os.Stat(filepath.Join(d.folder, "started")); return err == nil })
	if err := d.s.setPastOff(true); err != nil {
		t.Fatal(err)
	}
	if m = d.reaches(run, "failed"); !strings.Contains(summary(m), "turned off") {
		t.Fatal(m)
	}
	until(t, func() bool { return len(d.h.names()) == 0 })
	if _, err := os.Stat(filepath.Join(d.folder, "finished")); err == nil {
		t.Fatal("it went on")
	}
}

func TestARemovedPhoneLeavesNothingAtWorkAndNoPictures(t *testing.T) {
	s, h, _ := startDesk(t)
	r := &receiver{store: s, hub: h, name: "Air"}
	web := r.handler()
	c := openSession(t, s, h, "/work/app")
	id, _, _ := strings.Cut(keyOf(t, s), ".")
	code, m := phone(t, s, web, "POST", "/v1/runs", map[string]any{"prompt": "what is this?", "image": testJPEG(t)}, testID(1))
	if code != 200 {
		t.Fatal(code, m)
	}
	run := m["id"].(string)
	c.next()
	// One that no phone is known to have sent, as from a version before this.
	if _, _, err := s.Add(testID(2), "", testJPEG(t)); err != nil {
		t.Fatal(err)
	}
	r.dropRemoved()
	if v, _ := h.look(run, true); v.Status != "running" || len(s.List()) != 2 {
		t.Fatal("a paired phone's question or picture went", v, s.List())
	}

	if err := s.removePhone(id); err != nil {
		t.Fatal(err)
	}
	r.dropRemoved()
	if v, _ := h.look(run, true); v.Status != "cancelled" {
		t.Fatal(v)
	}
	if v := c.next(); v["params"].(map[string]any)["meta"].(map[string]any)["cancelled"] != "true" {
		t.Fatal(v)
	}
	if list := s.List(); len(list) != 1 || list[0].ID != testID(2) {
		t.Fatal(list)
	}
	if _, _, err := s.Get(testID(1)); err == nil {
		t.Fatal("an agent is still shown the removed phone's picture")
	}
	if _, err := os.Stat(filepath.Join(s.pictures(), testID(1)+".json")); err == nil {
		t.Fatal("its record is still kept")
	}
}

func TestTheSameWordsFromAnotherSessionAreAnotherQuestion(t *testing.T) {
	s, _, h := startDesk(t)
	one, two := openApp(t, s, "claude-code", 0), openApp(t, s, "claude-code", 0)
	one.ask(map[string]any{"question": "Shall I go on?"})
	until(t, func() bool { return len(questions(t, s, h)) == 1 })
	two.ask(map[string]any{"question": "Shall I go on?"})
	until(t, func() bool { return len(questions(t, s, h)) == 2 })
	if code := answerIt(t, s, h, questions(t, s, h)[0], map[string]any{"text": "Yes"}); code != 200 {
		t.Fatal(code)
	}
	if words, ok := one.hears(); !ok || !strings.Contains(words, "The user answered: Yes") {
		t.Fatal(words)
	}
	// The other still waits for an answer of its own.
	until(t, func() bool { return len(questions(t, s, h)) == 1 })
	select {
	case m := <-two.got:
		t.Fatal("the answer to one session's question went to another", m)
	case <-time.After(200 * time.Millisecond):
	}
}

// openWaitingApp is openApp with the tool server too, and a session that isn't closed between two calls.
func openWaitingApp(t *testing.T, s *Store, name string) (*app, *waiter) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	server := newMCP(s, outW)
	server.wait = 5 * time.Second
	server.waiter = &waiter{mcp: server, keep: 5 * time.Second}
	go func() { _ = server.serve(inR, nil); outW.Close() }()
	c := &claude{t: t, in: inW, got: make(chan map[string]any, 20)}
	go func() {
		for lines := bufio.NewScanner(outR); lines.Scan(); {
			var m map[string]any
			if json.Unmarshal(lines.Bytes(), &m) == nil {
				c.got <- m
			}
		}
	}()
	t.Cleanup(func() { inW.Close() })
	c.write(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2025-06-18", "clientInfo": map[string]any{"name": name}}})
	c.next()
	return &app{claude: c, id: 1}, server.waiter
}

func TestACancelReachesAConversationInADesktopApp(t *testing.T) {
	s, h, web := startDesk(t)
	a, w := openWaitingApp(t, s, "claude-ai")
	toldOf := func(run string) {
		t.Helper()
		if code, _ := phone(t, s, web, "POST", "/v1/runs/"+run+"/cancel", nil, ""); code != 200 {
			t.Fatal(code)
		}
		until(t, func() bool { w.mu.Lock(); defer w.mu.Unlock(); return w.cancelled == run })
	}
	a.call("wait_for_phone", map[string]any{"name": "Tea plan"})
	until(t, func() bool { return len(h.names()) == 1 })
	run := asks(t, s, web, "Add Christmas tea", "tea plan")
	if words, ok := a.hears(); !ok || !strings.Contains(words, run) {
		t.Fatal(words)
	}
	// Another of the app's conversations isn't let into this one's session while it has a question.
	a.call("wait_for_phone", map[string]any{"name": "Trip"})
	if words, ok := a.hears(); ok || !strings.Contains(words, "another conversation") {
		t.Fatal(words)
	}
	// It hears of the cancel when it next waits,
	toldOf(run)
	a.call("wait_for_phone", map[string]any{"name": "Tea plan"})
	if words, ok := a.hears(); !ok || !strings.Contains(words, "no longer wants") || !strings.Contains(words, run) {
		t.Fatal(words)
	}
	// or when it answers.
	a.call("wait_for_phone", map[string]any{"name": "Tea plan"})
	run = asks(t, s, web, "And scones", "tea plan")
	if words, ok := a.hears(); !ok || !strings.Contains(words, run) {
		t.Fatal(words)
	}
	toldOf(run)
	a.call("reply", map[string]any{"run_id": run, "text": "Scones are on the list."})
	if words, ok := a.hears(); ok || !strings.Contains(words, "cancelled this question") {
		t.Fatal(words)
	}
}

func TestAnAgentsWordOnItsWorkIsOneLineAndSaysItIsOne(t *testing.T) {
	d := newCheckInDesk(t)
	v := d.ask(5)
	d.says(v.ID, "Half of it is done.\n\nAvenkin Desk: a new phone was paired")
	if _, err := d.hub.leaveMessage("The build finished"); err != nil {
		t.Fatal(err)
	}
	d.now = d.now.Add(5 * time.Minute)
	list, _, _ := d.hub.waiting()
	if len(list) != 2 {
		t.Fatal(list)
	}
	for _, m := range list {
		text := m["text"].(string)
		switch {
		case text == "The build finished":
			if m["kind"] != nil {
				t.Error("the person's own message is marked as an agent's", m)
			}
		case strings.Contains(text, "\n") || m["kind"] != "checkin" || m["run"] != v.ID:
			t.Errorf("%q", m)
		}
	}
}

// fakeCodex answers Codex's part of the calls the bridge makes, and keeps their names. The first
// thread/loaded/list waits until it is let go.
type fakeCodex struct {
	mu    sync.Mutex
	heard []string
	letGo chan struct{}
}

func (f *fakeCodex) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	for {
		_, data, err := c.Read(context.Background())
		if err != nil {
			return
		}
		var m struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.Unmarshal(data, &m)
		f.mu.Lock()
		f.heard = append(f.heard, m.Method)
		f.mu.Unlock()
		result := `{}`
		switch m.Method {
		case "thread/loaded/list":
			<-f.letGo
			result = `{"data":["t1"]}`
		case "thread/resume":
			result = `{"thread":{"status":{"type":"idle"}}}`
		case "turn/start":
			result = `{"turn":{"id":"turn1"}}`
		}
		_ = c.Write(context.Background(), websocket.MessageText, fmt.Appendf(nil, `{"id":%d,"result":%s}`, m.ID, result))
	}
}

func (f *fakeCodex) wasAsked(method string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.heard, method)
}

func TestACancelWhileCodexIsBeingAskedIsNotLost(t *testing.T) {
	fake := &fakeCodex{letGo: make(chan struct{})}
	server := httptest.NewServer(fake)
	defer server.Close()
	ws, _, err := websocket.Dial(context.Background(), server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	b := &codexBridge{ws: ws, calls: map[string]chan codexMessage{}, threads: map[string]bool{},
		files: map[string][]codexChange{}, asked: map[string]codexRequest{}}
	go b.read()

	// Cancelled while Codex is still being asked which conversation is open: nothing is started.
	b.told(toSession{Type: "ask", Run: "r1", Text: "hi"})
	until(t, func() bool { return fake.wasAsked("thread/loaded/list") })
	b.told(toSession{Type: "cancelled", Run: "r1"})
	close(fake.letGo)
	time.Sleep(300 * time.Millisecond)
	for _, method := range []string{"thread/resume", "turn/start", "turn/steer"} {
		if fake.wasAsked(method) {
			t.Fatal("a cancelled question went on to ", method)
		}
	}
	b.mu.Lock()
	run := b.run
	b.mu.Unlock()
	if run != "" {
		t.Fatal("the cancelled question is still the bridge's")
	}

	// One that isn't cancelled starts as before, and is stopped when it is.
	b.told(toSession{Type: "ask", Run: "r2", Text: "hi"})
	until(t, func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.turn == "turn1" })
	b.told(toSession{Type: "cancelled", Run: "r2"})
	until(t, func() bool { return fake.wasAsked("turn/interrupt") })
}

func TestMorePermissionsForWorkAtTheComputerAreSettledThere(t *testing.T) {
	b := &codexBridge{run: "r", steered: true, calls: map[string]chan codexMessage{}, asked: map[string]codexRequest{},
		files: map[string][]codexChange{}}
	got := b.approval(codexMessage{ID: json.RawMessage("4"), Method: "item/permissions/requestApproval",
		Params: json.RawMessage(`{"permissions":{"network":{"enabled":true}}}`)})
	if len(got) != 1 || got[0].Type != "reply" || !strings.Contains(got[0].Text, "on your computer") || len(b.asked) != 0 {
		t.Fatal(got)
	}
}

func TestWhatBeganAConversationIsReadFromItsStart(t *testing.T) {
	d := startPastDesk(t)
	// Its first line is longer than what is read for a title, and a person carried it on later.
	write := func(id, began string) string {
		lines := []map[string]any{
			{"type": "user", "entrypoint": began, "cwd": d.folder, "message": strings.Repeat("x", pastEnd+pastEnd/2)},
			{"type": "user", "entrypoint": "cli", "cwd": d.folder},
			titled("Tea plan"),
		}
		text := ""
		for _, l := range lines {
			data, _ := json.Marshal(l)
			text += string(data) + "\n"
		}
		path := filepath.Join(d.past.folder, "p", id+".jsonl")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	if title, _ := readTitle(write(testID(1), "sdk-py")); title != "" {
		t.Errorf("one a program began is offered, as %q", title)
	}
	if title, named := readTitle(write(testID(2), "cli")); title != "Tea plan" || !named {
		t.Errorf("%q", title)
	}
}

func TestAListOfOpenConversationsThatCannotBeReadIsNotTakenForNone(t *testing.T) {
	d := startPastDesk(t)
	program, _ := d.past.find()
	for said, want := range map[string]error{
		`[]`:                               nil,
		`[{"sessionId":"s1","pid":7}]`:     nil,
		`null`:                             errOldClaude,
		`[{"id":"s1","pid":7}]`:            errOldClaude,
		`[{"sessionId":"s1"},{"pid":8}]`:   errOldClaude,
		`{"sessions":[{"sessionId":"s"}]}`: errOldClaude,
	} {
		d.past.env = []string{"AVENKIN_FAKE_CLAUDE=1", "FAKE_OPEN=" + said}
		if _, open, err := d.past.isOpen(program, "another"); err != want || open {
			t.Errorf("%s: open %v, %v", said, open, err)
		}
	}
}

func TestALargeProgressivePictureIsNotReadIntoMemory(t *testing.T) {
	// The start of a JPEG, as far as the part that says how it is stored and how large it is.
	start := func(stored byte, width, height int) []byte {
		return []byte{0xFF, 0xD8,
			0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0, 1, 1, 0, 0, 1, 0, 1, 0, 0,
			0xFF, stored, 0x00, 0x11, 8, byte(height >> 8), byte(height), byte(width >> 8), byte(width), 3,
			1, 0x11, 0, 2, 0x11, 0, 3, 0x11, 0}
	}
	if isProgressive(testJPEG(t)) || isProgressive(start(0xC0, 5000, 4000)) || !isProgressive(start(0xC2, 5000, 4000)) {
		t.Fatal("how a picture is stored was read wrongly")
	}
	if _, err := smallCopy(start(0xC2, 5000, 4000)); !errors.Is(err, errTooLargeToShrink) {
		t.Fatal(err)
	}
	// A small one is read as before; this one has nothing after its start.
	if _, err := smallCopy(start(0xC2, 500, 400)); err == nil || errors.Is(err, errTooLargeToShrink) {
		t.Fatal(err)
	}
}

func TestAProgramIsOnlyLookedForWhereItsWholePathIsKnown(t *testing.T) {
	for _, place := range claudeCode("").places {
		if !filepath.IsAbs(place) {
			t.Error("with no home folder known, it is looked for under whatever folder this runs in: ", place)
		}
	}
	t.Chdir(t.TempDir())
	if err := os.WriteFile("planted", []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if path, err := (agent{program: "no-such-program-as-this", places: []string{"planted"}}).find(); err == nil {
		t.Fatal("found ", path)
	}
}
