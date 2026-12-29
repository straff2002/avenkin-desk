package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

var testPush = pushAddress{ID: strings.Repeat("a", 22), Key: strings.Repeat("k", 43)}

// notifyDesk is a desk with a clock the test moves, a phone that left an address, and what was sent to it.
type notifyDesk struct {
	*checkInDesk
	r     *receiver
	store *Store
	web   http.Handler
	calls int
	fail  error
}

func newNotifyDesk(t *testing.T) *notifyDesk {
	d := &notifyDesk{checkInDesk: newCheckInDesk(t), store: testStore(t)}
	d.r = &receiver{store: d.store, hub: d.hub, name: "Air"}
	d.web = d.r.handler()
	if code, m := phone(t, d.store, d.web, "PUT", "/v1/push", testPush, ""); code != 200 {
		t.Fatal(code, m)
	}
	return d
}

func (d *notifyDesk) sends(wait time.Duration, want int) {
	d.Helper()
	d.now = d.now.Add(wait)
	d.calls = 0
	d.r.notifyOnce(context.Background(), func(_ context.Context, a pushAddress) error {
		if a != testPush {
			d.Fatal(a)
		}
		d.calls++
		return d.fail
	})
	if d.calls != want {
		d.Fatalf("called %d times, not %d", d.calls, want)
	}
}

// shows is what the notification says.
func (d *notifyDesk) shows(want ...string) {
	d.Helper()
	code, m := phone(d.T, d.store, d.web, "POST", "/v1/push/show", nil, "")
	if code != 200 {
		d.Fatal(code, m)
	}
	got := []string{}
	for _, n := range m["notices"].([]any) {
		n := n.(map[string]any)
		from, _ := n["from"].(string)
		got = append(got, n["kind"].(string)+"/"+from+"/"+n["text"].(string))
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		d.Fatalf("shows %q, not %q", got, want)
	}
}

func TestAnAwayPhoneIsToldOnceOfEachThing(t *testing.T) {
	d := newNotifyDesk(t)
	d.sends(time.Minute, 0)
	d.hub.leaveMessage("The build finished")
	d.sends(time.Second, 0) // a phone just opened may fetch it
	d.sends(3*time.Second, 1)
	d.sends(time.Hour, 0)
	d.shows("message//The build finished")
	d.shows()
	// Shown is not heard: Avenkin still gets it.
	if got := d.after(0); len(got) != 1 {
		t.Fatal(got)
	}
	d.hub.leaveMessage("The tests passed")
	d.sends(5*time.Second, 1)
	d.shows("message//The tests passed")
}

func TestAPhoneThatIsListeningIsNotNotified(t *testing.T) {
	d := newNotifyDesk(t)
	gone := d.hub.here()
	d.hub.leaveMessage("The build finished")
	d.sends(20*time.Second, 0)
	gone()
	d.sends(5*time.Second, 0)
	// It took the message and never said that it was heard: iOS had stopped it.
	d.sends(5*time.Second, 1)

	d.hub.leaveMessage("Another")
	d.phoneHasThem()
	d.sends(time.Minute, 0)
}

func TestAnAnswerIsToldUnlessThePhoneSaysItHasIt(t *testing.T) {
	d := newNotifyDesk(t)
	v := d.ask(0)
	d.sends(time.Minute, 0)
	if err := d.hub.answered(d.s, v.ID, "All fixed."); err != nil {
		t.Fatal(err)
	}
	// This phone will say itself when it has the answer, and was stopped before it could.
	if code, m := phone(t, d.store, d.web, "GET", "/v1/runs/"+v.ID+"?confirm=1", nil, ""); code != 200 || m["status"] != "completed" {
		t.Fatal(code, m)
	}
	d.sends(10*time.Second, 1)
	d.shows("answer/app/All fixed.")
	d.sends(time.Minute, 0)
	// Opened again, the phone takes it up from here.
	if _, _, runs := d.hub.waiting(); len(runs) != 1 || runs[0]["text"] != "fix the tests" {
		t.Fatal(runs)
	}
	d.hub.received([]string{v.ID})
	if _, _, runs := d.hub.waiting(); len(runs) != 0 {
		t.Fatal(runs)
	}

	v = d.ask(0)
	_ = d.hub.answered(d.s, v.ID, "Done.")
	d.hub.received([]string{v.ID})
	d.sends(time.Minute, 0)

	// One that doesn't confirm is taken to have what it read.
	v = d.ask(0)
	_ = d.hub.answered(d.s, v.ID, "Done.")
	phone(t, d.store, d.web, "GET", "/v1/runs/"+v.ID, nil, "")
	d.sends(time.Minute, 0)

	v = d.ask(0)
	if err := d.hub.cancel(v.ID); err != nil {
		t.Fatal(err)
	}
	d.sends(time.Minute, 0)
}

func TestAnUnconfirmedAnswerWithCheckInsIsStillFollowed(t *testing.T) {
	d := newNotifyDesk(t)
	v := d.ask(30)
	_ = d.hub.answered(d.s, v.ID, "All fixed.")
	if _, err := d.hub.look(v.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, _, runs := d.hub.waiting(); len(runs) != 1 {
		t.Fatal(runs)
	}
	d.hub.received([]string{v.ID})
	if _, _, runs := d.hub.waiting(); len(runs) != 0 {
		t.Fatal(runs)
	}
}

func TestACheckInFallsDueForAPhoneThatIsAway(t *testing.T) {
	d := newNotifyDesk(t)
	v := d.ask(5)
	d.says(v.ID, "One of two is fixed.")
	d.sends(4*time.Minute, 0)
	d.sends(time.Minute, 0) // it falls due now
	d.sends(3*time.Second, 1)
	d.shows("message//app, after 5 minutes: One of two is fixed.")
	d.says(v.ID, "Both are fixed.")
	d.sends(5*time.Minute, 0)
	d.sends(3*time.Second, 1)
	d.shows("message//app, after 10 minutes: Both are fixed.")
}

func TestAQuestionAndAPromptAreTold(t *testing.T) {
	d := newNotifyDesk(t)
	a, _ := d.hub.startAsk("Codex", "Which branch?", "")
	d.sends(5*time.Second, 1)
	d.shows("question/Codex/Which branch?")
	if err := d.hub.answerAsk(a.id, "main", false); err != nil {
		t.Fatal(err)
	}
	v := d.ask(0)
	d.hub.prompted(d.s, "abcde", approval{Spoken: "Claude Code wants to run a command."})
	d.sends(5*time.Second, 1)
	d.shows("approval/app/Claude Code wants to run a command.")
	if err := d.hub.decide(v.ID, "abcde", "", true); err != nil {
		t.Fatal(err)
	}
	d.sends(time.Minute, 0)
}

func TestAPushThatFailsIsTriedLessAndLess(t *testing.T) {
	d := newNotifyDesk(t)
	d.hub.leaveMessage("The build finished")
	d.fail = errors.New("no network")
	d.sends(5*time.Second, 1)
	d.sends(14*time.Second, 0)
	d.sends(time.Second, 1)
	d.sends(29*time.Second, 0)
	d.sends(time.Second, 1)
	for range 10 {
		d.sends(lastPushRetry, 1)
	}
	d.fail = nil
	d.sends(lastPushRetry, 1)
	d.sends(lastPushRetry, 0)

	// An address that is gone isn't called again, and another can be left.
	d.hub.leaveMessage("Another")
	d.fail = errPushGone
	d.sends(5*time.Second, 1)
	if len(d.store.pushes()) != 0 {
		t.Fatal(d.store.pushes())
	}
	d.sends(time.Hour, 0)
	phone(t, d.store, d.web, "PUT", "/v1/push", testPush, "")
	d.fail = nil
	d.sends(time.Hour, 1)
}

func TestAPhonesAddressGoesWithThePhone(t *testing.T) {
	d := newNotifyDesk(t)
	id := d.store.phones()[0].ID
	if _, err := os.Stat(d.store.pushFile(id)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []any{map[string]any{}, pushAddress{ID: "../../../etc/passwd000", Key: testPush.Key}, pushAddress{ID: testPush.ID, Key: "short"}} {
		if code, m := phone(t, d.store, d.web, "PUT", "/v1/push", bad, ""); code != 400 {
			t.Error(bad, code, m)
		}
	}
	if code, _ := phone(t, d.store, d.web, "DELETE", "/v1/push", nil, ""); code != 200 || len(d.store.pushes()) != 0 {
		t.Fatal(code, d.store.pushes())
	}
	phone(t, d.store, d.web, "PUT", "/v1/push", testPush, "")
	if err := d.store.removePhone(id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(d.store.pushFile(id)); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	// Left by one that was removed as it called.
	if err := d.store.keepPush(id, testPush); err != nil {
		t.Fatal(err)
	}
	d.store.phones()
	if _, err := os.Stat(d.store.pushFile(id)); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestTheCallCarriesNoWords(t *testing.T) {
	var got []string
	status := http.StatusAccepted
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		headers, _ := json.Marshal(req.Header)
		got = append(got, req.Method+" "+req.URL.String()+" "+string(headers)+" "+string(body))
		if status == http.StatusFound {
			w.Header().Set("Location", "/elsewhere")
		}
		w.WriteHeader(status)
	}))
	defer service.Close()
	push := pushTo(service.URL)
	if err := push(context.Background(), testPush); err != nil {
		t.Fatal(err)
	}
	want := `POST /v1/addresses/` + testPush.ID + `/notice {"Accept-Encoding":["gzip"],"Authorization":["Bearer ` + testPush.Key +
		`"],"Content-Length":["0"],"User-Agent":["avenkin-desk"]} `
	if len(got) != 1 || got[0] != want {
		t.Fatal(got)
	}
	for code, gone := range map[int]bool{404: true, 401: true, 429: false, 502: false, 302: false} {
		status = code
		if err := push(context.Background(), testPush); err == nil || errors.Is(err, errPushGone) != gone {
			t.Error(code, err)
		}
	}
	if len(got) != 6 {
		t.Error("a redirect was followed", got)
	}
}

// The notification can say only that something is waiting. What it is has to be there when Avenkin is opened.
func TestAnAnswerNobodyHasHeardIsKeptForADay(t *testing.T) {
	d := newNotifyDesk(t)
	v := d.ask(0)
	_ = d.hub.answered(d.s, v.ID, "Done.")
	d.now = d.now.Add(keepUnheardFor - time.Minute)
	if _, _, runs := d.hub.waiting(); len(runs) != 1 {
		t.Fatal(runs)
	}
	if v, err := d.hub.look(v.ID, true); err != nil || v.Result["summary"] != "Done." {
		t.Fatal(v, err)
	}
	d.now = d.now.Add(2 * time.Minute)
	if _, err := d.hub.look(v.ID, true); err != errNoRun {
		t.Fatal("kept too long")
	}
}
