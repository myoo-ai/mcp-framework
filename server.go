// Package mcpframework builds MCP servers for applications whose users connect AI agents with personal tokens.
//
// Each token carries a [Scope] that limits the tools and resources the agent sees, and can hold chosen calls until a
// person approves them in the application (see package approval). Every call, refusal and decision goes to an
// [audit.Logger]. The server is stateless and builds a fresh MCP server for each HTTP request, so the tool list
// matches the caller's scope.
package mcpframework

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"

	"github.com/SKevo18/vue-ai-component/go/mcpskills"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/myoo-ai/mcp-framework/approval"
	"github.com/myoo-ai/mcp-framework/audit"
)

// Identity is who an MCP request acts for.
type Identity struct {
	// Subject names whose rights the calls use, for example "user:12". Held calls wait for this subject's approval.
	Subject string
	// Name is shown in logs and approval prompts.
	Name string
	// Token identifies the token in logs, for example its name or prefix, and is empty for a browser session.
	Token string
	Scope Scope
}

// Options configure a [Server]. S is the application's session, built for each request by Authenticate and passed
// to every handler.
type Options[S any] struct {
	Name    string
	Title   string
	Version string
	// Authenticate resolves the request to an identity and a session. A nil identity answers 401. Return an error
	// from [Unauthorized] to explain why.
	Authenticate func(r *http.Request) (*Identity, S, error)
	// Instructions returns the server instructions of the initialize result.
	Instructions func(ctx context.Context, s S) string
	// Skills lists the skills served through the skills extension of github.com/SKevo18/vue-ai-component, and as
	// skill:// resources.
	Skills func(ctx context.Context, s S) ([]mcpskills.Skill, error)
	// Resources lists fixed resources that depend on the session, such as one per team of the user. Each is read
	// through the reader of its scheme.
	Resources func(ctx context.Context, s S) ([]Resource, error)
	// Approvals holds the calls that the identity's scope marks with ?. Without it such calls fail.
	Approvals *approval.Broker
	// Hold is how long a held call waits for a decision before it answers that it is pending. The default is 50
	// seconds, below the 100 second limit of common proxies. A call whose client accepts progress notifications over a
	// streamed response waits until the request expires.
	Hold time.Duration
	// Audit records every call. The default logs to Logger.
	Audit audit.Logger
	// AuditText is how many bytes of arguments and results the log keeps. The default is 4096.
	AuditText int
	// Encode turns handler values other than strings and results into results. The default is [JSON].
	Encode func(v any) (*mcp.CallToolResult, error)
	// JSONResponse answers with plain JSON instead of an event stream, which rules out progress notifications.
	JSONResponse bool
	// ProgressInterval is how often a waiting call reports progress. Proxies cut off a response that stays silent
	// too long (Cloudflare after 100 seconds). The default is 20 seconds.
	ProgressInterval time.Duration
	// MaxBodyBytes limits request bodies. The default is 4 MiB.
	MaxBodyBytes int64
	// WriteError writes HTTP errors such as 401. The default writes a JSON object with the code and the message.
	WriteError func(w http.ResponseWriter, r *http.Request, status int, code, message string)
	// Unauthorized is the message of a 401 answer when Authenticate gives no reason.
	Unauthorized string
	// Logger gets internal errors, such as handler panics. The default is slog.Default.
	Logger *slog.Logger
}

// Server serves MCP over streamable HTTP. Register tools and resources before serving.
type Server[S any] struct {
	opts      Options[S]
	tools     []*toolEntry[S]
	names     map[string]bool
	resources []Resource
	readers   map[string]ReadFunc[S]
	schemas   *mcp.SchemaCache
	http      *mcp.StreamableHTTPHandler
}

type toolEntry[S any] struct {
	tool Tool
	def  *mcp.Tool
	add  func(*mcp.Server, *request[S])
}

// ReadFunc reads a resource.
type ReadFunc[S any] func(ctx context.Context, s S, uri string) (*mcp.ReadResourceResult, error)

// Resource is a resource listed to clients. URI is a fixed URI or an RFC 6570 template with {variables}.
type Resource struct {
	URI         string
	Name        string
	Title       string
	Description string
	MIMEType    string
	Exposes     Exposure
}

func (r Resource) template() bool { return strings.Contains(r.URI, "{") }

func (r Resource) scheme() string {
	s, _, _ := strings.Cut(r.URI, "://")
	return s
}

// New returns a server without tools.
func New[S any](o Options[S]) *Server[S] {
	if o.Authenticate == nil {
		panic("mcpframework: Options.Authenticate is required")
	}
	o.Hold = cmp.Or(o.Hold, 50*time.Second)
	o.AuditText = cmp.Or(o.AuditText, 4096)
	o.ProgressInterval = cmp.Or(o.ProgressInterval, 20*time.Second)
	o.MaxBodyBytes = cmp.Or(o.MaxBodyBytes, 4<<20)
	o.Unauthorized = cmp.Or(o.Unauthorized, "send a token as Authorization: Bearer <token>")
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Audit == nil {
		o.Audit = audit.Slog(o.Logger)
	}
	if o.Encode == nil {
		o.Encode = JSON
	}
	if o.WriteError == nil {
		o.WriteError = writeError
	}
	s := &Server[S]{opts: o, names: map[string]bool{}, readers: map[string]ReadFunc[S]{}, schemas: mcp.NewSchemaCache()}
	s.http = mcp.NewStreamableHTTPHandler(s.server, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: o.JSONResponse,
		// every request is authenticated by a token or by a session cookie with a matching Origin, and applications
		// usually sit behind a reverse proxy on localhost, where the SDK's Host check would refuse all requests
		DisableLocalhostProtection:   true,
		PropagateRequestCancellation: true,
		MaxRequestBodyBytes:          o.MaxBodyBytes,
	})
	return s
}

// Tool registers a tool. The handler's input type gives the input schema unless t.InputSchema is set. It returns a
// string (a text result), an *mcp.CallToolResult, or a value for Options.Encode. An error becomes a tool error with
// the error's text, which the model reads.
func (s *Server[S]) Tool[In any](t Tool, h func(ctx context.Context, s S, in In) (any, error)) {
	if s.names[t.Name] {
		panic("mcpframework: duplicate tool " + t.Name)
	}
	s.names[t.Name] = true
	var inferred *jsonschema.Schema
	if t.InputSchema == nil {
		var err error
		if inferred, err = jsonschema.For[In](nil); err != nil {
			panic(fmt.Sprintf("mcpframework: tool %s: %v", t.Name, err))
		}
	}
	e := &toolEntry[S]{tool: t, def: t.definition(inferred)}
	e.add = func(srv *mcp.Server, rq *request[S]) {
		mcp.AddTool(srv, e.def, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
			return rq.call(ctx, req, e, func(ctx context.Context) (any, error) { return h(ctx, rq.sess, in) }), nil, nil
		})
	}
	s.tools = append(s.tools, e)
}

// Resources registers the reader of every URI of scheme, and the templates and fixed resources listed for it.
func (s *Server[S]) Resources(scheme string, read ReadFunc[S], list ...Resource) {
	if s.readers[scheme] != nil {
		panic("mcpframework: duplicate resource scheme " + scheme)
	}
	s.readers[scheme] = read
	for _, r := range list {
		if r.scheme() != scheme {
			panic(fmt.Sprintf("mcpframework: resource %s is not in scheme %s", r.URI, scheme))
		}
		s.resources = append(s.resources, r)
	}
}

// ToolInfo describes a registered tool, for a user interface that edits scopes.
type ToolInfo struct {
	Name        string   `json:"name"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Class       Class    `json:"class"`
	Approval    string   `json:"approval"`
	Trifecta    []string `json:"trifecta,omitempty"`
}

// Catalog lists the registered tools in registration order.
func (s *Server[S]) Catalog() []ToolInfo {
	out := make([]ToolInfo, len(s.tools))
	for i, e := range s.tools {
		out[i] = ToolInfo{Name: e.tool.Name, Title: e.tool.Title, Description: e.tool.Description, Class: e.tool.Class,
			Approval: e.tool.hint(), Trifecta: e.tool.exposure()}
	}
	return out
}

// Schemes lists the resource schemes with a reader, for a user interface that edits scopes.
func (s *Server[S]) Schemes() []string {
	out := make([]string, 0, len(s.readers))
	for k := range s.readers {
		out = append(out, k)
	}
	return out
}

type authError struct{ msg string }

func (e *authError) Error() string { return e.msg }

// Unauthorized makes Authenticate answer 401 with msg.
func Unauthorized(msg string) error { return &authError{msg} }

type requestKey struct{}

// request is one HTTP request with its identity, session and the MCP server built for it.
type request[S any] struct {
	s      *Server[S]
	id     Identity
	sess   S
	remote string
	server *mcp.Server
}

func (s *Server[S]) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id, sess, err := s.opts.Authenticate(r)
	if ae, ok := errors.AsType[*authError](err); ok || (err == nil && id == nil) {
		msg := s.opts.Unauthorized
		if ae != nil {
			msg = ae.msg
		}
		if r.Header.Get("Authorization") != "" {
			s.opts.Audit.Log(r.Context(), audit.Entry{Time: time.Now(), Server: s.opts.Name, Kind: audit.KindAuth,
				Remote: r.RemoteAddr, Outcome: audit.Refused, Error: msg})
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+cmp.Or(s.opts.Name, "mcp")+`"`)
		s.opts.WriteError(w, r, http.StatusUnauthorized, "unauthorized", msg)
		return
	}
	if err != nil {
		s.opts.Logger.Error("mcp authenticate", "err", err)
		s.opts.WriteError(w, r, http.StatusInternalServerError, "internal", "authentication failed")
		return
	}
	rq := &request[S]{s: s, id: *id, sess: sess, remote: r.RemoteAddr}
	if !s.opts.JSONResponse {
		// nginx has to pass progress events on right away instead of buffering the response
		w.Header().Set("X-Accel-Buffering", "no")
	}
	s.http.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestKey{}, rq)))
}

func writeError(w http.ResponseWriter, _ *http.Request, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "message": message})
}

// server builds the MCP server of a request once, because the SDK asks for it more than once per request.
func (s *Server[S]) server(r *http.Request) *mcp.Server {
	rq := r.Context().Value(requestKey{}).(*request[S])
	if rq.server == nil {
		rq.server = s.build(r.Context(), rq)
	}
	return rq.server
}

func (s *Server[S]) build(ctx context.Context, rq *request[S]) *mcp.Server {
	scope := rq.id.Scope
	skills := s.opts.Skills != nil && scope.Template("skill://{path}")
	caps := &mcp.ServerCapabilities{Logging: &mcp.LoggingCapabilities{}}
	if skills {
		mcpskills.Declare(caps)
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: s.opts.Name, Title: s.opts.Title, Version: s.opts.Version}, &mcp.ServerOptions{
		SchemaCache:  s.schemas,
		Capabilities: caps,
	})
	if s.opts.Instructions != nil {
		srv.AddReceivingMiddleware(rq.instructions)
	}
	for _, e := range s.tools {
		if ok, _ := scope.Tool(e.tool.Name, e.tool.Class); ok {
			e.add(srv, rq)
		}
	}
	for _, r := range s.resources {
		rq.add(srv, r)
	}
	if s.opts.Resources != nil {
		list, err := s.opts.Resources(ctx, rq.sess)
		if err != nil {
			s.opts.Logger.Error("mcp list resources", "err", err)
		}
		for _, r := range list {
			if s.readers[r.scheme()] != nil {
				rq.add(srv, r)
			}
		}
	}
	if skills {
		list, err := s.opts.Skills(ctx, rq.sess)
		if err != nil {
			s.opts.Logger.Error("mcp list skills", "err", err)
		}
		for _, sk := range list {
			srv.AddResource(&mcp.Resource{URI: mcpskills.URI(sk.Path), Name: sk.Path, Title: sk.Path, MIMEType: "text/markdown",
				Description: sk.Description}, rq.notFound)
		}
		mcpskills.Register(srv, func(ctx context.Context) ([]mcpskills.Skill, error) { return s.opts.Skills(ctx, rq.sess) })
	}
	// added last so it runs first, and sees every read and call, skill reads included
	srv.AddReceivingMiddleware(rq.guard)
	return srv
}

func (rq *request[S]) add(srv *mcp.Server, r Resource) {
	if r.template() {
		if rq.id.Scope.Template(r.URI) {
			srv.AddResourceTemplate(&mcp.ResourceTemplate{URITemplate: r.URI, Name: r.Name, Title: r.Title,
				Description: r.Description, MIMEType: r.MIMEType, Meta: resourceMeta(r)}, rq.notFound)
		}
		return
	}
	if rq.id.Scope.Resource(r.URI) {
		srv.AddResource(&mcp.Resource{URI: r.URI, Name: r.Name, Title: r.Title, Description: r.Description,
			MIMEType: r.MIMEType, Meta: resourceMeta(r)}, rq.notFound)
	}
}

func resourceMeta(r Resource) mcp.Meta {
	t := Tool{Exposes: r.Exposes, Class: Read}
	if e := t.exposure(); len(e) > 0 {
		return mcp.Meta{"trifecta": e}
	}
	return nil
}

// notFound backs the SDK's resource registrations. guard answers every read of a scheme with a reader, so it
// only runs for the URIs nobody reads.
func (rq *request[S]) notFound(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	return nil, mcp.ResourceNotFoundError(req.Params.URI)
}

func (rq *request[S]) instructions(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)
		switch r := res.(type) {
		case *mcp.InitializeResult:
			r.Instructions = rq.s.opts.Instructions(ctx, rq.sess) + r.Instructions
		case *mcp.DiscoverResult:
			r.Instructions = rq.s.opts.Instructions(ctx, rq.sess) + r.Instructions
		}
		return res, err
	}
}

// guard checks resource reads against the scope, sends them to the reader of their scheme, and logs every read and
// tool call, the ones the SDK refuses before a handler runs included. Reads the scope refuses answer as if the
// resource didn't exist.
func (rq *request[S]) guard(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		switch r := req.(type) {
		case *mcp.ReadResourceRequest:
			return rq.readResource(ctx, r, next)
		case *mcp.CallToolRequest:
			return rq.callTool(ctx, r, next)
		}
		return next(ctx, method, req)
	}
}

type logKey struct{}

func (rq *request[S]) callTool(ctx context.Context, r *mcp.CallToolRequest, next mcp.MethodHandler) (mcp.Result, error) {
	log := rq.entry(audit.KindTool, r.Params.Name)
	log.Arguments = rq.auditArgs(approval.Canonical(r.Params.Arguments))
	res, err := next(context.WithValue(ctx, logKey{}, &log), "tools/call", r)
	log.Duration = time.Since(log.Time)
	cr, _ := res.(*mcp.CallToolResult)
	switch {
	case err != nil:
		// the SDK answers unknown tools, which includes the ones outside the scope, with a protocol error
		log.Outcome, log.Error = audit.Refused, err.Error()
	case log.Outcome != "":
		log.Result = audit.Truncate(resultText(cr), rq.s.opts.AuditText)
	case cr != nil && cr.IsError:
		log.Outcome, log.Error = audit.Failed, audit.Truncate(resultText(cr), rq.s.opts.AuditText)
	default:
		log.Outcome, log.Result = audit.OK, audit.Truncate(resultText(cr), rq.s.opts.AuditText)
	}
	rq.s.opts.Audit.Log(ctx, log)
	return res, err
}

func (rq *request[S]) readResource(ctx context.Context, r *mcp.ReadResourceRequest, next mcp.MethodHandler) (mcp.Result, error) {
	uri := strings.TrimSpace(r.Params.URI)
	e := rq.entry(audit.KindResource, uri)
	if !rq.id.Scope.Resource(uri) {
		e.Outcome = audit.Refused
		rq.s.opts.Audit.Log(ctx, e)
		return nil, mcp.ResourceNotFoundError(uri)
	}
	ctx = context.WithValue(ctx, identityKey{}, &rq.id)
	var res mcp.Result
	var err error
	scheme, _, _ := strings.Cut(uri, "://")
	if read := rq.s.readers[scheme]; read != nil {
		res, err = rq.read(ctx, read, uri)
	} else {
		res, err = next(ctx, "resources/read", r)
	}
	e.Duration = time.Since(e.Time)
	e.Outcome = audit.OK
	if err != nil {
		e.Outcome, e.Error = audit.Failed, err.Error()
	}
	rq.s.opts.Audit.Log(ctx, e)
	return res, err
}

func (rq *request[S]) read(ctx context.Context, read ReadFunc[S], uri string) (res *mcp.ReadResourceResult, err error) {
	defer func() {
		if p := recover(); p != nil {
			rq.s.opts.Logger.Error("mcp resource panic", "uri", uri, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
			res, err = nil, errors.New("the server failed to read the resource")
		}
	}()
	return read(ctx, rq.sess, uri)
}

func (rq *request[S]) entry(kind, target string) audit.Entry {
	return audit.Entry{Time: time.Now(), Server: rq.s.opts.Name, Kind: kind, Subject: rq.id.Subject, Name: rq.id.Name,
		Token: rq.id.Token, Remote: rq.remote, Target: target}
}

// call runs a tool handler with the scope's hold and panic recovery. The guard logs the call, and call notes there
// when the call did not run because it waits for a person or was denied.
func (rq *request[S]) call(ctx context.Context, req *mcp.CallToolRequest, e *toolEntry[S], run func(context.Context) (any, error)) *mcp.CallToolResult {
	ctx = withProgress(ctx, req, rq.s.opts.ProgressInterval)
	ctx = context.WithValue(ctx, identityKey{}, &rq.id)
	if _, hold := rq.id.Scope.Tool(e.tool.Name, e.tool.Class); hold {
		res, req := rq.hold(ctx, e, approval.Canonical(req.Params.Arguments))
		log := ctx.Value(logKey{}).(*audit.Entry)
		log.Approval = req.ID
		if res != nil {
			switch req.Status {
			case approval.Denied:
				log.Outcome = audit.Denied
			case approval.Expired:
				log.Outcome = audit.Expired
			default:
				log.Outcome = audit.Held
			}
		}
		if res != nil {
			return res
		}
	}
	return rq.encode(rq.run(ctx, e, run))
}

func (rq *request[S]) run(ctx context.Context, e *toolEntry[S], run func(context.Context) (any, error)) (out any, err error) {
	defer func() {
		if p := recover(); p != nil {
			rq.s.opts.Logger.Error("mcp tool panic", "tool", e.tool.Name, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
			out, err = nil, fmt.Errorf("%s failed to handle the call", cmp.Or(rq.s.opts.Title, rq.s.opts.Name))
		}
	}()
	return run(ctx)
}

func (rq *request[S]) encode(out any, err error) *mcp.CallToolResult {
	if err != nil {
		return errorResult(err.Error())
	}
	switch v := out.(type) {
	case *mcp.CallToolResult:
		if v.Content == nil {
			v.Content = []mcp.Content{}
		}
		return v
	case string:
		return Text(v)
	}
	res, err := rq.s.opts.Encode(out)
	if err != nil {
		return errorResult(err.Error())
	}
	return res
}

func (rq *request[S]) auditArgs(args []byte) json.RawMessage {
	if len(args) <= rq.s.opts.AuditText {
		return json.RawMessage(args)
	}
	// a cut JSON document isn't JSON anymore, so the log keeps it as a string
	b, _ := json.Marshal(audit.Truncate(string(args), rq.s.opts.AuditText))
	return b
}

func errorResult(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: msg}}, IsError: true}
}

// hold asks for approval of the call. It returns a result when the call must not run now.
func (rq *request[S]) hold(ctx context.Context, e *toolEntry[S], args []byte) (*mcp.CallToolResult, approval.Request) {
	app := cmp.Or(rq.s.opts.Title, rq.s.opts.Name)
	b := rq.s.opts.Approvals
	if b == nil {
		return errorResult("This call needs a person's approval, and " + app + " can't ask for it."), approval.Request{}
	}
	wait := rq.s.opts.Hold
	if canStream := !rq.s.opts.JSONResponse && progressFrom(ctx) != nil; canStream {
		wait = b.TTL()
	}
	stop := KeepAlive(ctx, "waiting for approval by "+rq.id.Name)
	req, err := b.Await(ctx, approval.Request{Server: rq.s.opts.Name, Subject: rq.id.Subject, Name: rq.id.Name,
		Token: rq.id.Token, Tool: e.tool.Name, Title: e.tool.Title, Arguments: args}, wait)
	stop()
	if err == nil && req.Status == approval.Used {
		return nil, req
	}
	var msg string
	switch {
	case err != nil:
		msg = "The call was canceled while it waited for approval."
	case req.Status == approval.Denied:
		msg = cmp.Or(req.By, "The user") + " denied this call. Don't retry it unless they ask."
	case req.Status == approval.Expired:
		msg = "Nobody approved this call in time. Call the tool again to ask again."
	default:
		msg = fmt.Sprintf("This call waits for approval by %s in %s until %s. Call the tool again with the same "+
			"arguments to wait for the decision.", rq.id.Name, app, req.Expires.UTC().Format("15:04 UTC"))
	}
	res := errorResult(msg)
	res.Meta = mcp.Meta{"approval": map[string]any{"id": req.ID, "status": req.Status, "expires": req.Expires.UTC().Format(time.RFC3339)}}
	return res, req
}

type identityKey struct{}

// IdentityFrom returns the identity of the request a tool or resource handler serves.
func IdentityFrom(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(identityKey{}).(*Identity)
	if !ok {
		return Identity{}, false
	}
	return *id, true
}

// BearerToken returns the token of an Authorization: Bearer header.
func BearerToken(r *http.Request) (string, bool) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	return token, token != ""
}

// SameOrigin reports whether the request comes from a page of the application, which means that its Origin header
// names one of origins (scheme://host) or the request's own host. Applications accept session cookies on the MCP
// endpoint only then, so another site can't drive a signed-in visitor's tools.
func SameOrigin(r *http.Request, origins ...string) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	for _, o := range origins {
		if strings.EqualFold(strings.TrimSuffix(o, "/"), origin) {
			return true
		}
	}
	u, err := url.Parse(origin)
	return err == nil && u.Host != "" && u.Host == r.Host
}
