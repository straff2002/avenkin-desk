package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"time"
)

// Notifications. This computer can't call the phone, and the phone only calls while Avenkin is open or
// listening. For the rest of the time the phone leaves an address at Avenkin's push service, and when
// something here has not been heard, this program calls that address. The call carries no words: it says that
// something is waiting, Apple shows a notification, and the phone fetches the words from here to put in it.

const (
	pushService = "https://push.avenkin.com"

	// Avenkin in use asks again as soon as it is answered, so a phone that hasn't is not listening.
	phoneIsAway = 8 * time.Second
	// Long enough for a phone that has just been opened to fetch it first.
	pushAfter = 3 * time.Second
	pushEach  = 2 * time.Second

	firstPushRetry = 15 * time.Second
	lastPushRetry  = 5 * time.Minute

	maxNotices     = 5
	maxNoticeRunes = 600
)

var (
	errPushGone    = errors.New("that address is gone")
	pushIDPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)
	pushKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
)

// pushAddress is where one phone is told. The key only shows that phone the one fixed notification.
type pushAddress struct {
	ID  string `json:"id"`
	Key string `json:"key"`
}

func (a pushAddress) fits() bool {
	return pushIDPattern.MatchString(a.ID) && pushKeyPattern.MatchString(a.Key)
}

func (s *Store) pushFile(phone string) string { return s.phoneFile(phone + ".push") }

func (s *Store) keepPush(phone string, a pushAddress) error {
	data, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return writePrivate(s.pushFile(phone), data)
}

func (s *Store) forgetPush(phone string) error {
	if err := os.Remove(s.pushFile(phone)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// pushes are the addresses of the phones that left one.
func (s *Store) pushes() map[string]pushAddress {
	list := map[string]pushAddress{}
	for _, p := range s.phones() {
		data, err := os.ReadFile(s.pushFile(p.ID))
		var a pushAddress
		if err == nil && json.Unmarshal(data, &a) == nil && a.fits() {
			list[p.ID] = a
		}
	}
	return list
}

// notice is something the phone hasn't had, as its notification shows it.
type notice struct {
	Kind string `json:"kind"` // message, answer, failed, question or approval
	From string `json:"from,omitempty"`
	Text string `json:"text"`

	key string
	at  time.Time
}

// notices are oldest first. The caller holds the lock.
func (h *hub) notices() []notice {
	var list []notice
	for _, m := range h.messages {
		list = append(list, notice{Kind: "message", Text: m.Text, key: "message " + m.ID, at: m.At})
	}
	for _, a := range h.asks {
		if !a.over() {
			list = append(list, notice{Kind: "question", From: a.who, Text: a.text, key: "ask " + a.id, at: a.at})
		}
	}
	for _, q := range h.runs {
		switch {
		case len(q.prompts) > 0:
			p := q.prompts[0]
			list = append(list, notice{Kind: "approval", From: q.session, Text: p.asked.Spoken, key: "prompt " + q.id + " " + p.request, at: p.at})
		case q.told || !q.over():
		case q.status == "completed":
			list = append(list, notice{Kind: "answer", From: q.session, Text: q.summary, key: "run " + q.id, at: q.touched})
		case q.status == "failed":
			list = append(list, notice{Kind: "failed", From: q.session, Text: q.failure, key: "run " + q.id, at: q.touched})
		}
	}
	slices.SortStableFunc(list, func(a, b notice) int { return a.at.Compare(b.at) })
	return list
}

// pushState is what one phone has been notified of, by key.
type pushState struct {
	pushed, shown map[string]bool
	next          time.Time
	wait          time.Duration
}

func (h *hub) pushStateOf(phone string) *pushState {
	p := h.pushStates[phone]
	if p == nil {
		p = &pushState{pushed: map[string]bool{}, shown: map[string]bool{}}
		h.pushStates[phone] = p
	}
	return p
}

// here notes that a phone is asking, until the returned function is called.
func (h *hub) here() (gone func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.calls--
		h.lastCall = h.now()
	}
}

// toPush are the keys of what this phone should be notified of now.
func (h *hub) toPush(phone string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dropOldMessages()
	h.dropOldAsks()
	h.tidy()
	h.checkIn()
	now, state := h.now(), h.pushStateOf(phone)
	waiting, keys := map[string]bool{}, []string{}
	for _, n := range h.notices() {
		waiting[n.key] = true
		if !state.pushed[n.key] && !state.shown[n.key] && now.Sub(n.at) >= pushAfter {
			keys = append(keys, n.key)
		}
	}
	for _, had := range []map[string]bool{state.pushed, state.shown} {
		for key := range had {
			if !waiting[key] {
				delete(had, key)
			}
		}
	}
	if h.stopping || h.calls > 0 || now.Sub(h.lastCall) < phoneIsAway || now.Before(state.next) {
		return nil
	}
	return keys
}

// pushed notes how a push went. One that failed is tried again, less and less often.
func (h *hub) pushed(phone string, keys []string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	state := h.pushStateOf(phone)
	if err != nil {
		state.wait = min(max(2*state.wait, firstPushRetry), lastPushRetry)
		state.next = h.now().Add(state.wait)
		return
	}
	state.wait, state.next = 0, time.Time{}
	for _, key := range keys {
		state.pushed[key] = true
	}
}

// show is what goes in this phone's notification: what it hasn't been shown. It stays waiting for Avenkin.
func (h *hub) show(phone string) []notice {
	h.mu.Lock()
	defer h.mu.Unlock()
	state, list := h.pushStateOf(phone), []notice{}
	for _, n := range h.notices() {
		if state.shown[n.key] {
			continue
		}
		state.shown[n.key] = true
		if r := []rune(n.Text); len(r) > maxNoticeRunes {
			n.Text = string(r[:maxNoticeRunes-1]) + "…"
		}
		list = append(list, n)
	}
	// The newest say most.
	return list[max(0, len(list)-maxNotices):]
}

// notify calls the phones' addresses while the program runs.
func (r *receiver) notify(ctx context.Context, push func(context.Context, pushAddress) error) {
	tick := time.NewTicker(pushEach)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			r.notifyOnce(ctx, push)
		}
	}
}

func (r *receiver) notifyOnce(ctx context.Context, push func(context.Context, pushAddress) error) {
	for phone, address := range r.store.pushes() {
		keys := r.hub.toPush(phone)
		if len(keys) == 0 {
			continue
		}
		err := push(ctx, address)
		if errors.Is(err, errPushGone) {
			// Unless the phone left a new one meanwhile. Avenkin leaves another when it is next started.
			if r.store.pushes()[phone] == address {
				_ = r.store.forgetPush(phone)
			}
		}
		r.hub.pushed(phone, keys, err)
	}
}

// pushTo calls addresses at one service. It sends the address and its key, and no body.
func pushTo(service string) func(context.Context, pushAddress) error {
	client := &http.Client{Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, a pushAddress) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, service+"/v1/addresses/"+a.ID+"/notice", nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+a.Key)
		req.Header.Set("User-Agent", "avenkin-desk")
		res, err := client.Do(req)
		if err != nil {
			return errors.New("the push service didn't answer")
		}
		defer res.Body.Close()
		switch res.StatusCode {
		case http.StatusAccepted:
			return nil
		case http.StatusNotFound, http.StatusUnauthorized:
			return errPushGone
		}
		return fmt.Errorf("the push service answered %d", res.StatusCode)
	}
}

func (r *receiver) pushRoutes(mux *addresses) {
	mux.HandleFunc("PUT /v1/push", func(w http.ResponseWriter, req *http.Request) {
		var a pushAddress
		if !read(w, req, 2<<10, &a) {
			return
		}
		phone, ok := r.store.phoneWith(req.Header.Get("Authorization"))
		if !ok || !a.fits() {
			refuse(w, http.StatusBadRequest, "bad_request")
			return
		}
		if err := r.store.keepPush(phone, a); err != nil {
			refuse(w, http.StatusInternalServerError, "not_saved")
			return
		}
		answer(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("DELETE /v1/push", func(w http.ResponseWriter, req *http.Request) {
		phone, ok := r.store.phoneWith(req.Header.Get("Authorization"))
		if !ok || r.store.forgetPush(phone) != nil {
			refuse(w, http.StatusInternalServerError, "not_saved")
			return
		}
		answer(w, http.StatusOK, map[string]any{"ok": true})
	})
	// Not a GET: what it returns is not offered again.
	mux.HandleFunc("POST /v1/push/show", func(w http.ResponseWriter, req *http.Request) {
		phone, ok := r.store.phoneWith(req.Header.Get("Authorization"))
		if !ok {
			refuse(w, http.StatusUnauthorized, "wrong_key")
			return
		}
		answer(w, http.StatusOK, map[string]any{"ok": true, "notices": r.hub.show(phone)})
	})
}
