// Package relay carries tool calls to a user's open browser tab and its answers back.
package relay

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Call is the message a tab receives.
type Call struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Op        string `json:"op"`
	Arguments any    `json:"arguments"`
}

// Result is a tab's answer, in the shape of an MCP tool result.
type Result struct {
	Content           []json.RawMessage `json:"content"`
	StructuredContent json.RawMessage   `json:"structuredContent,omitempty"`
	IsError           bool              `json:"isError"`
}

var (
	// ErrNoTab means the user has no tab connected.
	ErrNoTab = errors.New("no open tab")
	// ErrTabClosed means the tab went away before it answered.
	ErrTabClosed = errors.New("the tab closed before it answered")
	// ErrTimeout means the tab did not answer in time.
	ErrTimeout = errors.New("the tab did not answer in time")
	// ErrUnknownCall means no pending call of the user has the id.
	ErrUnknownCall = errors.New("unknown call")
)

type tab struct {
	calls       chan Call
	gone        chan struct{}
	connectedAt time.Time
	focusAt     time.Time
}

type pending[U comparable] struct {
	user   U
	tab    *tab
	answer chan Result
}

// Relay is the in-memory registry of connected tabs and of the calls that wait for an answer. U identifies a user.
// The application streams each Call to the tab over its own event stream, and the tab posts the Result to an
// endpoint that calls Resolve.
type Relay[U comparable] struct {
	mu    sync.Mutex
	tabs  map[U]map[string]*tab
	calls map[string]*pending[U]
}

// New returns an empty relay.
func New[U comparable]() *Relay[U] {
	return &Relay[U]{tabs: map[U]map[string]*tab{}, calls: map[string]*pending[U]{}}
}

// Attach registers a tab's event stream. It returns the calls for the tab and a function to call once the stream
// ends. A tab that reconnects with the same id replaces its old stream.
func (r *Relay[U]) Attach(user U, tabID string) (<-chan Call, func()) {
	now := time.Now()
	t := &tab{calls: make(chan Call, 8), gone: make(chan struct{}), connectedAt: now, focusAt: now}
	r.mu.Lock()
	if r.tabs[user] == nil {
		r.tabs[user] = map[string]*tab{}
	}
	if old := r.tabs[user][tabID]; old != nil {
		t.focusAt = old.focusAt
		close(old.gone)
	}
	r.tabs[user][tabID] = t
	r.mu.Unlock()
	return t.calls, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.tabs[user][tabID] == t {
			delete(r.tabs[user], tabID)
			if len(r.tabs[user]) == 0 {
				delete(r.tabs, user)
			}
			close(t.gone)
		}
	}
}

// Focus records that the tab gained focus. Calls go to the most recently focused tab unless the caller prefers one.
func (r *Relay[U]) Focus(user U, tabID string, focused bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t := r.tabs[user][tabID]; t != nil && focused {
		t.focusAt = time.Now()
	}
}

func (r *Relay[U]) pick(user U, prefer string) *tab {
	tabs := r.tabs[user]
	if t := tabs[prefer]; t != nil {
		return t
	}
	var best *tab
	for _, t := range tabs {
		if best == nil || t.focusAt.After(best.focusAt) || (t.focusAt.Equal(best.focusAt) && t.connectedAt.After(best.connectedAt)) {
			best = t
		}
	}
	return best
}

// Call sends op to a tab of the user, the prefer tab if it is connected, and waits for its answer.
func (r *Relay[U]) Call(ctx context.Context, user U, prefer, op string, args any, timeout time.Duration) (*Result, error) {
	if args == nil {
		args = map[string]any{}
	}
	id := rand.Text()
	p := &pending[U]{user: user, answer: make(chan Result, 1)}
	r.mu.Lock()
	p.tab = r.pick(user, prefer)
	if p.tab == nil {
		r.mu.Unlock()
		return nil, ErrNoTab
	}
	r.calls[id] = p
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.calls, id)
		r.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeoutCause(ctx, timeout, ErrTimeout)
	defer cancel()
	select {
	case p.tab.calls <- Call{Type: "browser_call", ID: id, Op: op, Arguments: args}:
	case <-p.tab.gone:
		return nil, ErrTabClosed
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	select {
	case res := <-p.answer:
		return &res, nil
	case <-p.tab.gone:
		return nil, ErrTabClosed
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// Waiting reports whether a call of the user with the id waits for an answer, so an endpoint can refuse unknown
// answers before it reads their body.
func (r *Relay[U]) Waiting(user U, callID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.calls[callID]
	return p != nil && p.user == user
}

// Resolve delivers a tab's answer. Answers for another user's call, or from a stream that ended, are refused with
// ErrUnknownCall.
func (r *Relay[U]) Resolve(user U, callID string, res Result) error {
	r.mu.Lock()
	p := r.calls[callID]
	if p == nil || p.user != user {
		r.mu.Unlock()
		return ErrUnknownCall
	}
	delete(r.calls, callID)
	select {
	case <-p.tab.gone:
		r.mu.Unlock()
		return ErrUnknownCall
	default:
	}
	r.mu.Unlock()
	p.answer <- res
	return nil
}

// ToolResult converts the answer to an MCP tool result.
func (res *Result) ToolResult() (*mcp.CallToolResult, error) {
	in := *res
	if in.Content == nil {
		in.Content = []json.RawMessage{}
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	var out mcp.CallToolResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Text joins the text items of the answer.
func (res *Result) Text() string {
	var parts []string
	for _, c := range res.Content {
		var item struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(c, &item) == nil && item.Type == "text" {
			parts = append(parts, item.Text)
		}
	}
	return strings.Join(parts, "\n")
}
