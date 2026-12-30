package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// The questions the phone has asked, and the Claude Code and Codex sessions that can answer them. Everything
// here is in memory only and is never printed.

const (
	maxPromptRunes = 4000
	maxAnswerRunes = 600 // what the phone reads out
	maxSessions    = 16
	maxRuns        = 50
	keepRunFor     = time.Hour
	quietRunLimit  = time.Hour
	keepPromptFor  = 10 * time.Minute
)

var (
	errNoSession    = errors.New("no_session")
	errWhichSession = errors.New("which_session")
	errBusy         = errors.New("busy")
	errNoRun        = errors.New("no_run")
	errSettled      = errors.New("settled")
	errGone         = errors.New("session_closed")
	errBadQuestion  = errors.New("bad_question")
	// The phone wasn't shown all of what it would allow. It may still say no.
	errNeedsComputer = errors.New("needs_computer")
)

const (
	claudeName = "Claude Code"
	codexName  = "Codex"
)

// knownAgents are the names the menu shows, as agentName gives them.
var knownAgents = []string{claudeName, codexName, "Claude", "ChatGPT"}

// toSession is what the hub tells the process beside one Claude Code session.
type toSession struct {
	Type    string `json:"type"`
	Run     string `json:"run,omitempty"`
	Text    string `json:"text,omitempty"`
	Picture string `json:"picture,omitempty"`
	Request string `json:"request,omitempty"`
	Allow   bool   `json:"allow,omitempty"`
	Seq     int    `json:"seq,omitempty"`
	Problem string `json:"problem,omitempty"`
	Minutes int    `json:"minutes,omitempty"` // between check-ins (checkin.go)
	// About a question an agent asked (ask.go).
	Declined bool `json:"declined,omitempty"`
	Fetched  bool `json:"fetched,omitempty"`
}

type session struct {
	id, name, folder string
	agent            string // one of knownAgents, or empty
	// send must not block: the hub holds its lock while it calls it. False means the session is gone.
	send func(toSession) bool
	run  *question
	// beside is the agent's process, or 0 for a session opened with a version that didn't say.
	beside int
	// behind is the past conversation carried on for this session (background.go), else nil.
	behind *background
}

// question is one thing the phone asked, and is a "run" in the phone's wire contract.
type question struct {
	id, requestID string
	session       string
	status        string
	summary       string
	failure       string
	touched       time.Time
	prompts       []prompt
	// answered holds the replies already applied, so a retry of one changes nothing.
	answered map[string]bool
	text     string // the question, for a phone that was restarted meanwhile
	// phone is the paired phone that asked, or empty when that isn't known. Its question ends when it is removed.
	phone string
	asked time.Time
	// checks is nil unless the person asked to hear how it goes (checkin.go).
	checks *checkIns
	// told is that the phone has this ending. Avenkin says so once it has said or shown it (notify.go); an
	// older one doesn't, and is taken to have what it read.
	told bool
}

func (q *question) over() bool { return q.status != "running" && q.status != "awaiting_input" }

type prompt struct {
	request string
	asked   approval
	at      time.Time
}

type hub struct {
	mu       sync.Mutex
	now      func() time.Time
	sessions map[string]*session
	runs     map[string]*question
	// messages wait for the phone (messages.go); fetched is when it last asked for them.
	messages []message
	fetched  time.Time
	// asks are the agents' questions for the person (ask.go).
	asks []*ask
	// What a waiting phone waits for (hold.go).
	boot     string
	changes  int
	news     chan struct{}
	stopping bool
	// Who has been notified of what, and whether a phone is asking now (notify.go).
	pushStates map[string]*pushState
	calls      int
	lastCall   time.Time
}

func newHub(now func() time.Time) *hub {
	return &hub{now: now, sessions: map[string]*session{}, runs: map[string]*question{},
		pushStates: map[string]*pushState{},
		boot:       newID()[:8], news: make(chan struct{})}
}

func newID() string {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	return hex.EncodeToString(raw)
}

// join adds a session, named by its title, or else after its folder, so the person can say it.
func (h *hub) join(agent, title, folder string, send func(toSession) bool) (*session, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.sessions) >= maxSessions {
		return nil, errBusy
	}
	base := cleanLine(filepath.Base(folder), maxNameRunes)
	if folder == "" || spokenKey(base) == "" {
		base = "Session"
	}
	if title = cleanLine(title, maxNameRunes); spokenKey(title) != "" {
		base = title
	}
	// Taken by how it sounds, which is how the person picks one: "My App" and "my-app" are one name.
	taken := map[string]bool{}
	for _, s := range h.sessions {
		taken[spokenKey(s.name)] = true
	}
	name := base
	for n := 2; taken[spokenKey(name)]; n++ {
		name = fmt.Sprintf("%s %d", base, n)
	}
	if !slices.Contains(knownAgents, agent) {
		agent = ""
	}
	s := &session{id: newID(), name: name, agent: agent, folder: keptFolder(folder), send: send}
	h.sessions[s.id] = s
	return s, nil
}

// keptFolder is a session's folder, or empty when it isn't plainly one. Any program of this user can open a
// session and name anything, and the menu shows the folder in Finder or Explorer.
func keptFolder(folder string) string {
	if !filepath.IsAbs(folder) || filepath.Clean(folder) != folder || strings.ContainsFunc(folder, unicode.IsControl) {
		return ""
	}
	return folder
}

// isFolder is checked again when it is clicked: what is there may have changed.
func isFolder(path string) bool {
	info, err := os.Stat(path)
	return filepath.IsAbs(path) && err == nil && info.IsDir()
}

func (h *hub) leave(s *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.sessions, s.id)
	if s.run != nil {
		h.end(s, "failed", "", "The session was closed before it answered.")
	}
}

// openAgent is a session as the menu shows it.
type openAgent struct{ line, folder string }

func (h *hub) openAgents() []openAgent {
	h.mu.Lock()
	defer h.mu.Unlock()
	open := []openAgent{}
	for _, s := range h.sessions {
		agent := s.agent
		if agent == "" { // opened with a version from before it was told which
			agent = "Agent"
		}
		line := agent + " in " + s.name
		if s.run != nil {
			line += ", working"
		}
		open = append(open, openAgent{line, s.folder})
	}
	sort.Slice(open, func(i, j int) bool { return open[i].line < open[j].line })
	return open
}

func (h *hub) names() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.namesLocked()
}

// openAs is the name of the open session the person means by these words, or empty.
func (h *hub) openAs(spoken string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := spokenKey(strings.Join(nameWords(spoken), ""))
	if key == "" {
		return ""
	}
	var exact, close []string
	for _, s := range h.sessions {
		switch own := spokenKey(s.name); {
		case s.behind != nil: // the same past conversation, still at work
		case own == key || own == spokenKey(spoken):
			exact = append(exact, s.name)
		case len([]rune(key)) >= minCloseRunes && strings.Contains(own, key):
			close = append(close, s.name)
		}
	}
	// Never a guess between two.
	switch {
	case len(exact) == 1:
		return exact[0]
	case len(exact) == 0 && len(close) == 1:
		return close[0]
	}
	return ""
}

func (h *hub) setBeside(s *session, process int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s.beside = process
}

// nameBeside is the name of the open session that belongs to an agent's process, or empty.
func (h *hub) nameBeside(process int) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.sessions {
		if process > 1 && s.beside == process {
			return s.name
		}
	}
	return ""
}

func (h *hub) wasAsked(requestID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.asked(requestID) != nil
}

func (h *hub) namesLocked() []string {
	names := []string{}
	for _, s := range h.sessions {
		names = append(names, s.name)
	}
	sort.Strings(names)
	return names
}

// ask puts a question to a session. requestID makes a repeat of the same request the same question.
func (h *hub) ask(requestID, text, project, picture string, checkInMinutes int) (view, error) {
	return h.askOne(requestID, text, picture, checkInMinutes, func() (*session, error) { return h.pick(project) })
}

// askSession puts a question to that very session: the one just made for a past conversation, which no name
// reaches.
func (h *hub) askSession(s *session, requestID, text, picture string, checkInMinutes int) (view, error) {
	return h.askOne(requestID, text, picture, checkInMinutes, func() (*session, error) { return h.still(s) })
}

// still is the session if it is open. The caller holds the lock.
func (h *hub) still(s *session) (*session, error) {
	if h.sessions[s.id] != s {
		return nil, errGone
	}
	return s, nil
}

func (h *hub) askOne(requestID, text, picture string, checkInMinutes int, choose func() (*session, error)) (view, error) {
	text = cleanBlock(text)
	if text == "" || len([]rune(text)) > maxPromptRunes {
		return view{}, errBadQuestion
	}
	checks, err := newCheckIns(checkInMinutes, h.now())
	if err != nil {
		return view{}, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.tidy()
	if q := h.asked(requestID); q != nil {
		return q.view(), nil
	}
	s, err := choose()
	if err != nil {
		return view{}, err
	}
	if s.run != nil {
		return view{}, errBusy
	}
	q := &question{id: newID(), requestID: requestID, session: s.name, status: "running",
		text: text, asked: h.now(), touched: h.now(), answered: map[string]bool{}, checks: checks}
	if !s.send(toSession{Type: "ask", Run: q.id, Text: text, Picture: picture, Minutes: checkInMinutes}) {
		return view{}, errGone
	}
	s.run = q
	h.runs[q.id] = q
	return q.view(), nil
}

// canAsk is whether ask would find a free session just now: the one given, or else the one named.
func (h *hub) canAsk(requestID, project string, only *session) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.tidy()
	if h.asked(requestID) != nil {
		return nil
	}
	var s *session
	var err error
	if only != nil {
		s, err = h.still(only)
	} else {
		s, err = h.pick(project)
	}
	if err == nil && s.run != nil {
		return errBusy
	}
	return err
}

// owned notes which phone asked a question, so that removing the phone ends it.
func (h *hub) owned(run, phone string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if q := h.runs[run]; q != nil && q.phone == "" {
		q.phone = phone
	}
}

// endRemoved ends the open questions of phones that are no longer paired: whoever was shut out has nothing
// left at work here, and nothing of theirs is still waiting to be allowed.
func (h *hub) endRemoved(paired func(phone string) bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.sessions {
		if q := s.run; q != nil && q.phone != "" && !paired(q.phone) {
			if h.stop(s, q) {
				h.hadAnswer(q)
			}
		}
	}
}

func (h *hub) asked(requestID string) *question {
	if requestID == "" {
		return nil
	}
	for _, q := range h.runs {
		if q.requestID == requestID {
			return q
		}
	}
	return nil
}

// A name shorter than this is matched whole or not at all: "a" is in nearly every other name.
const minCloseRunes = 3

// pick is the session the person named, or the only one there is. It never guesses between two. A past
// conversation at work has its one question, and isn't among those a new one could be for.
func (h *hub) pick(project string) (*session, error) {
	if len(h.sessions) == 0 {
		return nil, errNoSession
	}
	wanted := spokenKey(project)
	if wanted == "" {
		var only *session
		for _, s := range h.sessions {
			if s.behind != nil {
				continue
			}
			if only != nil {
				return nil, errWhichSession
			}
			only = s
		}
		if only == nil {
			return nil, errNoSession
		}
		return only, nil
	}
	var exact, close []*session
	for _, s := range h.sessions {
		if s.behind != nil {
			continue
		}
		key := spokenKey(s.name)
		short := min(len([]rune(key)), len([]rune(wanted)))
		switch {
		case key == wanted:
			exact = append(exact, s)
		case short >= minCloseRunes && (strings.Contains(key, wanted) || strings.Contains(wanted, key)):
			close = append(close, s)
		}
	}
	switch {
	case len(exact) == 1:
		return exact[0], nil
	case len(exact) == 0 && len(close) == 1:
		return close[0], nil
	case len(exact) == 0 && len(close) == 0:
		// Every open session may be a past conversation at work.
		for _, s := range h.sessions {
			if s.behind == nil {
				return nil, errWhichSession
			}
		}
		return nil, errNoSession
	}
	return nil, errWhichSession
}

// spokenKey compares names the way they sound: "open glasses" is "OpenGlasses".
func spokenKey(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, name)
}

// answered is Claude's reply. The error is for Claude to read.
func (h *hub) answered(s *session, run, text string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s.run == nil || s.run.id != run {
		return errors.New("that question is no longer open, so the person won't hear this")
	}
	text = cleanBlock(text)
	if text == "" {
		return errors.New("the answer was empty")
	}
	if r := []rune(text); len(r) > maxAnswerRunes {
		return fmt.Errorf("the answer is spoken aloud and may be at most %d characters. Send a shorter one", maxAnswerRunes)
	}
	h.end(s, "completed", text, "")
	return nil
}

// prompted is a permission prompt. One that opens while no question from the phone is open belongs
// to work at the desk, and stays there.
func (h *hub) prompted(s *session, request string, asked approval) {
	h.mu.Lock()
	defer h.mu.Unlock()
	q := s.run
	if q == nil || request == "" {
		return
	}
	for _, p := range q.prompts {
		if p.request == request {
			return
		}
	}
	q.prompts = append(q.prompts, prompt{request: request, asked: asked, at: h.now()})
	q.status, q.touched = "awaiting_input", h.now()
	h.changed()
}

// settledThere is a prompt the person answered at the computer.
func (h *hub) settledThere(s *session, request string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s.run == nil {
		return
	}
	for i, p := range s.run.prompts {
		if p.request == request {
			s.run.prompts = append(s.run.prompts[:i:i], s.run.prompts[i+1:]...)
			h.settle(s.run)
			return
		}
	}
}

// gaveUp is a question that ended with no answer.
func (h *hub) gaveUp(s *session, run, why string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s.run != nil && s.run.id == run {
		h.end(s, "failed", "", cleanLine(why, maxAnswerRunes))
	}
}

// decide passes on the person's answer to one prompt, by that prompt's own id.
func (h *hub) decide(run, request, replyID string, allow bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.tidy()
	q := h.runs[run]
	if q == nil {
		return errNoRun
	}
	if replyID != "" && q.answered[replyID] {
		return nil
	}
	if len(q.prompts) == 0 || q.prompts[0].request != request {
		return errSettled
	}
	// Nobody allows what they weren't shown all of. A no needs nothing more than was shown.
	if allow && q.prompts[0].asked.Cut {
		return errNeedsComputer
	}
	s := h.sessionOf(q)
	if s == nil || !s.send(toSession{Type: "verdict", Request: request, Allow: allow}) {
		return errGone
	}
	if replyID != "" {
		q.answered[replyID] = true
	}
	q.prompts = q.prompts[1:]
	h.settle(q)
	return nil
}

func (h *hub) settle(q *question) {
	q.touched = h.now()
	h.changed()
	if q.over() {
		return
	}
	if q.status = "running"; len(q.prompts) > 0 {
		q.status = "awaiting_input"
	}
}

// cancel denies whatever is waiting and tells Claude to stop. A tool already running isn't interrupted.
func (h *hub) cancel(run string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	q := h.runs[run]
	if q == nil {
		return errNoRun
	}
	if q.over() {
		return nil
	}
	s := h.sessionOf(q)
	if s == nil {
		return errGone
	}
	if !h.stop(s, q) {
		return errGone
	}
	h.hadAnswer(q)
	return nil
}

// stop denies whatever waits and tells the agent to stop. False means the session is gone, and the question
// is left to end with it. The caller holds the lock.
func (h *hub) stop(s *session, q *question) bool {
	for _, p := range q.prompts {
		s.send(toSession{Type: "verdict", Request: p.request})
	}
	if !s.send(toSession{Type: "cancelled", Run: q.id}) {
		return false
	}
	h.end(s, "cancelled", "", "")
	return true
}

func (h *hub) sessionOf(q *question) *session {
	for _, s := range h.sessions {
		if s.run == q {
			return s
		}
	}
	return nil
}

func (h *hub) end(s *session, status, summary, failure string) {
	q := s.run
	s.run = nil
	q.status, q.summary, q.failure = status, summary, failure
	q.prompts, q.touched = nil, h.now()
	h.dropCheckIns(q.id)
	h.changed()
}

// view is a question as the phone reads it.
type view struct {
	ID       string         `json:"id"`
	Status   string         `json:"status"`
	Session  string         `json:"session"`
	CheckIns int            `json:"checkInMinutes,omitempty"`
	Question map[string]any `json:"question,omitempty"`
	Result   map[string]any `json:"result,omitempty"`
	Change   string         `json:"change,omitempty"`
}

// look is how a question stands. A phone that confirms says itself when it has had the answer.
func (h *hub) look(run string, confirms bool) (view, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.tidy()
	q := h.runs[run]
	if q == nil {
		return view{}, errNoRun
	}
	if q.over() && !confirms {
		h.hadAnswer(q)
	}
	v := q.view()
	v.Change = h.change()
	return v, nil
}

// hadAnswer is a question whose ending the phone has. The caller holds the lock.
func (h *hub) hadAnswer(q *question) {
	q.told = true
	if q.checks != nil && !q.checks.heard {
		// Kept a while from now, in case this answer is lost on the way.
		q.checks.heard, q.touched = true, h.now()
	}
}

func (q *question) view() view {
	v := view{ID: q.id, Status: q.status, Session: q.session}
	if q.checks != nil {
		v.CheckIns = int(q.checks.every.Minutes())
	}
	if len(q.prompts) > 0 {
		p := q.prompts[0]
		v.Question = map[string]any{"id": p.request, "revision": 0, "kind": "approval",
			"prompt": p.asked.Spoken, "detail": p.asked.Detail, "needsScreen": p.asked.NeedsScreen}
	}
	if q.summary != "" {
		v.Result = map[string]any{"summary": q.summary}
	} else if q.failure != "" {
		v.Result = map[string]any{"error": q.failure}
	}
	return v
}

// tidy forgets prompts nobody answered, questions Claude went quiet on, and old answers.
func (h *hub) tidy() {
	now := h.now()
	for _, s := range h.sessions {
		q := s.run
		if q == nil {
			continue
		}
		if q.checks != nil {
			// A prompt stays: the agent is still held up by it, and the phone may be out of reach a while.
			if len(q.prompts) == 0 && now.Sub(q.touched) > q.checks.quietLimit() {
				h.end(s, "failed", "", "There was no word from the agent for "+length(q.checks.quietLimit())+". Look at the session on your computer.")
			}
			continue
		}
		for len(q.prompts) > 0 && now.Sub(q.prompts[0].at) > keepPromptFor {
			q.prompts = q.prompts[1:]
			h.settle(q)
		}
		if now.Sub(q.touched) > quietRunLimit {
			h.end(s, "failed", "", "There was no answer within an hour. Look at the session on your computer.")
		}
	}
	var over []*question
	for id, q := range h.runs {
		keep := keepRunFor
		if !q.told || q.checks != nil && !q.checks.heard {
			keep = keepUnheardFor
		}
		if q.over() && now.Sub(q.touched) > keep {
			delete(h.runs, id)
		} else if q.over() {
			over = append(over, q)
		}
	}
	sort.Slice(over, func(i, j int) bool { return over[i].touched.Before(over[j].touched) })
	for len(h.runs) > maxRuns && len(over) > 0 {
		delete(h.runs, over[0].id)
		over = over[1:]
	}
}
