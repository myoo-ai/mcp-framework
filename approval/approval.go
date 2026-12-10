// Package approval holds tool calls until a person approves or denies them.
//
// A held call creates a request keyed by a hash of who calls which tool with which arguments. The
// caller waits for a decision for a while. If none comes, it answers that the call is pending, and the agent calls the
// tool again with the same arguments, which finds the same request instead of creating a new one. An approval is used
// up by the first call that receives it.
package approval

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/myoo-ai/mcp-framework/audit"
)

// Status of a request.
type Status string

const (
	Pending  Status = "pending"
	Approved Status = "approved"
	Denied   Status = "denied"
	Expired  Status = "expired"
	Used     Status = "used"
)

var (
	// ErrUnknown means there is no request with the id, or it was used up or expired.
	ErrUnknown = errors.New("unknown approval request")
	// ErrDecided means a person approved the request already.
	ErrDecided = errors.New("the request was already decided")
)

// Request is a call waiting for a person.
type Request struct {
	ID        string          `json:"id"`
	Server    string          `json:"server"`
	Subject   string          `json:"subject"`
	Name      string          `json:"name"`
	Token     string          `json:"token,omitempty"`
	Tool      string          `json:"tool"`
	Title     string          `json:"title,omitempty"`
	Arguments json.RawMessage `json:"arguments"`
	Created   time.Time       `json:"created"`
	Expires   time.Time       `json:"expires"`
	Status    Status          `json:"status"`
	By        string          `json:"by,omitempty"`
	Decided   time.Time       `json:"decided,omitzero"`
}

// Options configure a Broker.
type Options struct {
	// TTL is how long a request waits for a decision, and how long an approval waits for the agent to call
	// again. The default is 15 minutes.
	TTL time.Duration
	// OnChange is called outside the broker's lock when a request is made, decided or expires. Applications use it to
	// show the request to the person who decides, for example with a realtime event or a push notification.
	OnChange func(Request)
	// Log records decisions and expiries. The server logs the held calls themselves. Nil logs nothing.
	Log audit.Logger
}

// Broker keeps the requests in memory. A restart drops them, and the agents' next calls ask again.
type Broker struct {
	ttl      time.Duration
	onChange func(Request)
	log      audit.Logger

	mu    sync.Mutex
	byID  map[string]*entry
	byKey map[string]*entry
}

type entry struct {
	req   Request
	key   string
	done  chan struct{}
	timer *time.Timer
}

// New returns an empty broker.
func New(o Options) *Broker {
	b := &Broker{ttl: o.TTL, onChange: o.OnChange, log: o.Log, byID: map[string]*entry{}, byKey: map[string]*entry{}}
	if b.ttl <= 0 {
		b.ttl = 15 * time.Minute
	}
	if b.log == nil {
		b.log = audit.Discard
	}
	return b
}

// Await asks for approval of req, or joins an earlier request for the same call. It returns when a person decides,
// when wait elapses (with the request still pending) or when ctx ends. The broker fills in the ID, status, decision
// and times of the returned request, and the other fields come from req.
func (b *Broker) Await(ctx context.Context, req Request, wait time.Duration) (Request, error) {
	key := fingerprint(req)
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		e, done, changed := b.claim(req, key)
		if changed != nil {
			b.changed(ctx, *changed)
		}
		if done {
			return e.req, nil
		}
		select {
		case <-e.done:
		case <-deadline.C:
			return b.snapshot(e), nil
		case <-ctx.Done():
			return b.snapshot(e), context.Cause(ctx)
		}
	}
}

// claim finds or creates the entry for key. done reports that the call has its final answer, which is an approval
// it uses up, a denial or an expiry. changed is set when a new request was created.
func (b *Broker) claim(req Request, key string) (e *entry, done bool, changed *Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e = b.byKey[key]
	if e != nil {
		switch e.req.Status {
		case Approved:
			e.req.Status = Used
			b.drop(e)
			return &entry{req: e.req}, true, nil
		case Denied, Expired:
			// the first call after a decision gets it, a later identical call asks again
			b.drop(e)
			return &entry{req: e.req}, true, nil
		case Pending:
			return e, false, nil
		}
	}
	now := time.Now()
	req.ID = rand.Text()
	req.Status = Pending
	req.Created = now
	req.Expires = now.Add(b.ttl)
	req.By, req.Decided = "", time.Time{}
	e = &entry{req: req, key: key, done: make(chan struct{})}
	e.timer = time.AfterFunc(b.ttl, func() { b.expire(e) })
	b.byID[req.ID] = e
	b.byKey[key] = e
	return e, false, &req
}

func (b *Broker) snapshot(e *entry) Request {
	b.mu.Lock()
	defer b.mu.Unlock()
	return e.req
}

func (b *Broker) drop(e *entry) {
	e.timer.Stop()
	delete(b.byID, e.req.ID)
	if b.byKey[e.key] == e {
		delete(b.byKey, e.key)
	}
}

// expire runs a ttl after a request was created or decided. A pending request expires and stays findable by its key
// for another ttl, so the agent's next call learns about it. An unused approval expires. A denial or expiry that
// nobody asked about is dropped.
func (b *Broker) expire(e *entry) {
	b.mu.Lock()
	status := e.req.Status
	switch status {
	case Pending:
		e.req.Status = Expired
		close(e.done)
		delete(b.byID, e.req.ID)
		e.timer.Reset(b.ttl)
	case Approved:
		e.req.Status = Expired
		b.drop(e)
	default:
		b.drop(e)
	}
	req := e.req
	b.mu.Unlock()
	if status == Pending || status == Approved {
		b.changed(context.Background(), req)
	}
}

// Decide approves or denies a pending request. by names the person for the log.
func (b *Broker) Decide(id string, approve bool, by string) (Request, error) {
	b.mu.Lock()
	e := b.byID[id]
	if e == nil {
		b.mu.Unlock()
		return Request{}, ErrUnknown
	}
	if e.req.Status != Pending {
		req := e.req
		b.mu.Unlock()
		return req, ErrDecided
	}
	e.req.Status = Denied
	if approve {
		e.req.Status = Approved
		// the approval waits for the agent's next call as long as a request waits for a decision
		e.req.Expires = time.Now().Add(b.ttl)
	} else {
		delete(b.byID, id)
	}
	e.timer.Reset(b.ttl)
	e.req.By = by
	e.req.Decided = time.Now()
	close(e.done)
	req := e.req
	b.mu.Unlock()
	b.changed(context.Background(), req)
	return req, nil
}

// TTL is how long a request waits for a decision.
func (b *Broker) TTL() time.Duration { return b.ttl }

// Get returns a pending or approved request by id.
func (b *Broker) Get(id string) (Request, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.byID[id]
	if e == nil {
		return Request{}, false
	}
	return e.req, true
}

// Pending lists the requests of subject that wait for a decision, oldest first. An empty subject lists all.
func (b *Broker) Pending(subject string) []Request {
	b.mu.Lock()
	var out []Request
	for _, e := range b.byID {
		if e.req.Status == Pending && (subject == "" || e.req.Subject == subject) {
			out = append(out, e.req)
		}
	}
	b.mu.Unlock()
	slices.SortFunc(out, func(x, y Request) int { return x.Created.Compare(y.Created) })
	return out
}

func (b *Broker) changed(ctx context.Context, r Request) {
	if outcome, ok := map[Status]string{Approved: audit.Approved, Denied: audit.Denied, Expired: audit.Expired}[r.Status]; ok {
		b.log.Log(ctx, audit.Entry{Time: time.Now(), Server: r.Server, Kind: audit.KindApproval, Subject: r.Subject, Name: r.Name,
			Token: r.Token, Target: r.Tool, Arguments: r.Arguments, Outcome: outcome, Approval: r.ID, By: r.By})
	}
	if b.onChange != nil {
		b.onChange(r)
	}
}

func fingerprint(r Request) string {
	h := sha256.New()
	for _, s := range []string{r.Server, r.Subject, r.Token, r.Tool} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	h.Write(Canonical(r.Arguments))
	return hex.EncodeToString(h.Sum(nil))
}

// Canonical re-encodes JSON with sorted object keys and no insignificant space, so equal arguments compare equal.
// Empty input is null, and input that isn't JSON comes back unchanged.
func Canonical(raw json.RawMessage) []byte {
	if len(bytes.TrimSpace(raw)) == 0 {
		return []byte("null")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return raw
	}
	b, _ := json.Marshal(v)
	return b
}
