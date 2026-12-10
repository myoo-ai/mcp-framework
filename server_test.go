package mcpframework_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	mcpframework "github.com/myoo-ai/mcp-framework"
	"github.com/myoo-ai/mcp-framework/approval"
	"github.com/myoo-ai/mcp-framework/audit"
)

type session struct{ user string }

type memoryLog struct {
	mu      sync.Mutex
	entries []audit.Entry
}

func (m *memoryLog) Log(_ context.Context, e audit.Entry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries = append(m.entries, e)
}

func (m *memoryLog) outcomes(target string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, e := range m.entries {
		if e.Target == target {
			out = append(out, e.Outcome)
		}
	}
	return out
}

type env struct {
	t      *testing.T
	url    string
	broker *approval.Broker
	log    *memoryLog
	sent   *[]string
}

var tokens = map[string]string{
	"full":  "*",
	"agent": "get_note add_note? email://*",
	"safe":  mcpframework.DefaultTokenScope,
	"read":  "@read",
}

func newEnv(t *testing.T) *env {
	t.Helper()
	log := &memoryLog{}
	broker := approval.New(approval.Options{TTL: time.Minute, Log: log})
	var sent []string
	srv := mcpframework.New(mcpframework.Options[*session]{
		Name:  "notes",
		Title: "Notes",
		Authenticate: func(r *http.Request) (*mcpframework.Identity, *session, error) {
			token, ok := mcpframework.BearerToken(r)
			if !ok {
				return nil, nil, nil
			}
			scope, ok := tokens[token]
			if !ok {
				return nil, nil, mcpframework.Unauthorized("unknown token")
			}
			return &mcpframework.Identity{Subject: "user:1", Name: "kevin", Token: token, Scope: mcpframework.MustParseScope(scope)},
				&session{user: "kevin"}, nil
		},
		Instructions: func(_ context.Context, s *session) string { return "Notes of " + s.user + "." },
		Approvals:    broker,
		Hold:         50 * time.Millisecond,
		Audit:        log,
	})
	type noteArgs struct {
		ID int `json:"id"`
	}
	srv.Tool(mcpframework.Tool{Name: "get_note", Class: mcpframework.Read, Exposes: mcpframework.PrivateData},
		func(_ context.Context, s *session, in noteArgs) (any, error) {
			if in.ID == 0 {
				return nil, errors.New("id is required")
			}
			return map[string]any{"id": in.ID, "owner": s.user}, nil
		})
	type addArgs struct {
		ID   int    `json:"id"`
		Text string `json:"text"`
	}
	srv.Tool(mcpframework.Tool{Name: "add_note", Class: mcpframework.Write},
		func(_ context.Context, _ *session, in addArgs) (any, error) {
			sent = append(sent, in.Text)
			return "added", nil
		})
	srv.Tool(mcpframework.Tool{Name: "send_note", Class: mcpframework.External},
		func(context.Context, *session, struct{}) (any, error) { return "sent", nil })
	srv.Tool(mcpframework.Tool{Name: "crash", Class: mcpframework.Read},
		func(context.Context, *session, struct{}) (any, error) { panic("boom") })
	srv.Resources("email", func(_ context.Context, _ *session, uri string) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: "text/plain", Text: "mail " + uri}}}, nil
	}, mcpframework.Resource{URI: "email://{id}", Name: "email"})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return &env{t: t, url: ts.URL, broker: broker, log: log, sent: &sent}
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func (e *env) connect(token string) (*mcp.ClientSession, error) {
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	return c.Connect(e.t.Context(), &mcp.StreamableClientTransport{Endpoint: e.url, HTTPClient: &http.Client{Transport: bearer{token}}}, nil)
}

func (e *env) session(token string) *mcp.ClientSession {
	e.t.Helper()
	cs, err := e.connect(token)
	if err != nil {
		e.t.Fatalf("connect with %q: %v", token, err)
	}
	e.t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	return res
}

func text(r *mcp.CallToolResult) string {
	var parts []string
	for _, c := range r.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func toolNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	res, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

func TestToolsFollowScope(t *testing.T) {
	e := newEnv(t)
	tests := map[string][]string{
		"full":  {"add_note", "crash", "get_note", "send_note"},
		"agent": {"add_note", "get_note"},
		"read":  {"crash", "get_note"},
	}
	for token, want := range tests {
		if got := toolNames(t, e.session(token)); !slices.Equal(got, want) {
			t.Errorf("tools of %s = %v; want %v", token, got, want)
		}
	}
	cs := e.session("agent")
	if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "send_note", Arguments: map[string]any{}}); err == nil {
		t.Error("agent called send_note outside its scope")
	}
}

func TestToolMeta(t *testing.T) {
	e := newEnv(t)
	res, err := e.session("full").ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	meta := map[string]mcp.Meta{}
	for _, tool := range res.Tools {
		meta[tool.Name] = tool.Meta
	}
	if got := meta["send_note"]["approval"]; got != "confirm" {
		t.Errorf("send_note approval = %v; want confirm", got)
	}
	if got := meta["add_note"]["approval"]; got != "ask" {
		t.Errorf("add_note approval = %v; want ask", got)
	}
	got, _ := json.Marshal(meta["get_note"]["trifecta"])
	if string(got) != `["private-data"]` {
		t.Errorf("get_note trifecta = %s; want [\"private-data\"]", got)
	}
}

func TestResultsAndErrors(t *testing.T) {
	e := newEnv(t)
	cs := e.session("full")
	res := call(t, cs, "get_note", map[string]any{"id": 4})
	if res.IsError || text(res) != `{"id":4,"owner":"kevin"}` {
		t.Errorf("get_note = %q (error %v); want the note as JSON", text(res), res.IsError)
	}
	res = call(t, cs, "get_note", map[string]any{"id": 0})
	if !res.IsError || text(res) != "id is required" {
		t.Errorf("get_note without id = %q (error %v); want the handler's error", text(res), res.IsError)
	}
	res = call(t, cs, "crash", map[string]any{})
	if !res.IsError || !strings.Contains(text(res), "failed to handle the call") {
		t.Errorf("crash = %q (error %v); want a recovered panic", text(res), res.IsError)
	}
	if got := e.log.outcomes("get_note"); !slices.Equal(got, []string{"ok", "error"}) {
		t.Errorf("logged get_note outcomes = %v; want [ok error]", got)
	}
	if got := cs.InitializeResult().Instructions; got != "Notes of kevin." {
		t.Errorf("instructions = %q; want %q", got, "Notes of kevin.")
	}
}

func TestHeldCallRunsOnceAfterApproval(t *testing.T) {
	e := newEnv(t)
	cs := e.session("agent")
	args := map[string]any{"id": 1, "text": "restart php-fpm"}
	res := call(t, cs, "add_note", args)
	if !res.IsError || !strings.Contains(text(res), "waits for approval by kevin") {
		t.Fatalf("first add_note = %q; want a pending answer", text(res))
	}
	pending := e.broker.Pending("user:1")
	if len(pending) != 1 || pending[0].Tool != "add_note" {
		t.Fatalf("pending = %+v; want one add_note request", pending)
	}
	// the same call with keys in another order joins the same request
	res = call(t, cs, "add_note", map[string]any{"text": "restart php-fpm", "id": 1})
	if !res.IsError || len(e.broker.Pending("user:1")) != 1 {
		t.Fatalf("retry before the decision = %q with %d pending; want one pending request", text(res), len(e.broker.Pending("user:1")))
	}
	if _, err := e.broker.Decide(pending[0].ID, true, "kevin"); err != nil {
		t.Fatal(err)
	}
	res = call(t, cs, "add_note", args)
	if res.IsError || text(res) != "added" {
		t.Fatalf("add_note after approval = %q; want added", text(res))
	}
	if len(*e.sent) != 1 {
		t.Fatalf("handler ran %d times; want once", len(*e.sent))
	}
	res = call(t, cs, "add_note", args)
	if !res.IsError || len(*e.sent) != 1 {
		t.Fatalf("a used approval let the call run again: %q", text(res))
	}
	if got := e.log.outcomes("add_note"); !slices.Equal(got, []string{"held", "held", "approved", "ok", "held"}) {
		t.Errorf("logged add_note outcomes = %v", got)
	}
}

func TestDeniedCall(t *testing.T) {
	e := newEnv(t)
	cs := e.session("safe")
	call(t, cs, "send_note", map[string]any{})
	p := e.broker.Pending("user:1")
	if len(p) != 1 {
		t.Fatalf("pending = %d; want 1", len(p))
	}
	if _, err := e.broker.Decide(p[0].ID, false, "kevin"); err != nil {
		t.Fatal(err)
	}
	res := call(t, cs, "send_note", map[string]any{})
	if !res.IsError || !strings.Contains(text(res), "kevin denied this call") {
		t.Errorf("send_note after denial = %q; want the denial", text(res))
	}
	if _, err := e.broker.Decide(p[0].ID, true, "kevin"); !errors.Is(err, approval.ErrUnknown) {
		t.Errorf("deciding a denied request again = %v; want ErrUnknown", err)
	}
}

func TestHeldCallWaitsForDecision(t *testing.T) {
	e := newEnv(t)
	cs := e.session("agent")
	done := make(chan *mcp.CallToolResult)
	go func() {
		res, _ := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_note", Arguments: map[string]any{"id": 2, "text": "x"},
			Meta: mcp.Meta{"progressToken": "p1"}})
		done <- res
	}()
	var id string
	for id == "" {
		if p := e.broker.Pending("user:1"); len(p) == 1 {
			id = p[0].ID
		}
		time.Sleep(5 * time.Millisecond)
	}
	// the client asked for progress, so the call outlasts Hold and takes the approval
	time.Sleep(100 * time.Millisecond)
	if _, err := e.broker.Decide(id, true, "kevin"); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-done:
		if res == nil || res.IsError || text(res) != "added" {
			t.Fatalf("held call = %+v; want added", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("held call did not finish after the approval")
	}
}

func TestResourcesFollowScope(t *testing.T) {
	e := newEnv(t)
	res, err := e.session("agent").ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "email://7"})
	if err != nil || res.Contents[0].Text != "mail email://7" {
		t.Fatalf("agent read email://7 = %v, %v", res, err)
	}
	if _, err := e.session("read").ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "email://7"}); err == nil {
		t.Error("a token without email://* read email://7")
	}
	tmpl, err := e.session("read").ListResourceTemplates(t.Context(), nil)
	if err != nil || len(tmpl.ResourceTemplates) != 0 {
		t.Errorf("templates of a token without resources = %v, %v; want none", tmpl, err)
	}
	if got := e.log.outcomes("email://7"); !slices.Equal(got, []string{"ok", "refused"}) {
		t.Errorf("logged reads = %v; want [ok refused]", got)
	}
}

func TestUnauthorized(t *testing.T) {
	e := newEnv(t)
	for _, token := range []string{"", "wrong"} {
		if _, err := e.connect(token); err == nil {
			t.Errorf("connect with %q succeeded", token)
		}
	}
	req, _ := http.NewRequest(http.MethodPost, e.url, strings.NewReader(`{}`))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized || !strings.Contains(res.Header.Get("WWW-Authenticate"), `realm="notes"`) {
		t.Errorf("anonymous POST = %d %q; want 401 with the realm", res.StatusCode, res.Header.Get("WWW-Authenticate"))
	}
	if got := e.log.outcomes(""); !slices.Contains(got, "refused") {
		t.Errorf("logged outcomes = %v; want a refused token", got)
	}
}
