package controller

import (
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"
)

// awaitingBody is what the controller sends (as app.AwaitingRequest).
type awaitingBody struct {
	PublicKey  string `json:"public_key"`
	ForSeconds int    `json:"for_seconds"`
}

type awaitingPut struct {
	path string
	body awaitingBody
}

// awaitingRecorder answers the instance's other endpoints with status and
// records the requests.
type awaitingRecorder struct {
	mu     sync.Mutex
	puts   []awaitingPut
	status int
}

func (a *awaitingRecorder) handle(w http.ResponseWriter, r *http.Request) {
	var b awaitingBody
	_ = json.NewDecoder(r.Body).Decode(&b)
	a.mu.Lock()
	a.puts = append(a.puts, awaitingPut{r.Method + " " + r.URL.Path, b})
	st := a.status
	a.mu.Unlock()
	w.WriteHeader(st)
	_, _ = w.Write([]byte(`{"result":"accepted"}`))
}

func (a *awaitingRecorder) got() []awaitingPut {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.puts)
}

func (a *awaitingRecorder) reset(status int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.puts, a.status = nil, status
}

// TestAwaitingRegistrationTellsInstances — while the agent refuses a
// cluster that has never held a slot there, the leader tells the waiting
// instance so (PUT /v1/tunnels/<upstream>/awaiting with its public key and
// how long the word holds), so that the instance does not notify the wait
// after managed.alert_after. An instance without the endpoint (404: older
// than 1.9.0) is asked once and then left alone.
func TestAwaitingRegistrationTellsInstances(t *testing.T) {
	rec := &awaitingRecorder{status: http.StatusOK}
	tc, agent, f := newRefusalEnvFake(t, nil, false, false)
	f.mu.Lock()
	f.other = rec.handle
	f.mu.Unlock()
	agent.RefuseSource(true)
	rep := tc.round(t)
	if hasIssue(rep, IssueAwaitingRegistration) == nil {
		t.Fatalf("issues: %v", issuesView(rep))
	}
	ps := rec.got()
	if len(ps) != 1 || ps[0].path != "PUT /v1/tunnels/vpn-1/awaiting" || ps[0].body.PublicKey == "" {
		t.Fatalf("puts: %+v", ps)
	}
	if tr := findTunnel(rep, "egress-0/vpn-1"); tr == nil || tr.Account == nil || tr.Account.PublicKey != ps[0].body.PublicKey {
		t.Fatalf("the word is not for the instance's key: %+v", ps[0])
	}
	// It holds past the next attempt at the agent, which repeats it.
	if ps[0].body.ForSeconds < int((2 * time.Second).Seconds()) {
		t.Fatalf("for_seconds %d", ps[0].body.ForSeconds)
	}
	tc.retry(t)
	if n := len(rec.got()); n != 2 {
		t.Fatalf("the next attempt did not repeat the word: %d", n)
	}

	// An instance without the endpoint: asked once, then not again.
	rec.reset(http.StatusNotFound)
	tc.retry(t)
	tc.retry(t)
	if n := len(rec.got()); n != 1 {
		t.Fatalf("an older instance was asked %d times", n)
	}
}

// TestAwaitingRegistrationNotToldWhenHeld — once the cluster has held a
// slot at the agent, a refusal is a failure: the instances are not told to
// keep quiet.
func TestAwaitingRegistrationNotToldWhenHeld(t *testing.T) {
	rec := &awaitingRecorder{status: http.StatusOK}
	tc, agent, f := newRefusalEnvFake(t, nil, false, true)
	f.mu.Lock()
	f.other = rec.handle
	f.mu.Unlock()
	agent.RefuseSource(true)
	rep := tc.round(t)
	if hasIssue(rep, IssueAwaitingRegistration) != nil {
		t.Fatalf("issues: %v", issuesView(rep))
	}
	if n := len(rec.got()); n != 0 {
		t.Fatalf("told while the cluster held a slot: %d", n)
	}
}
