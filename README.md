<!-- markdownlint-disable no-inline-html -->
# myoo MCP framework

<h1 align="center"><samp>
μ&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;<br>
&nbsp;\&nbsp;&nbsp;&nbsp;&nbsp;<br>
&nbsp;&nbsp;🐄💨
</samp></h1>

[μ-mcp-framework](https://github.com/myoo-ai/mcp-framework) is a Go library for MCP servers that AI agents and scripts use with a token, the way a person uses an account. Each token sees only the tools it was given, some calls wait until a person approves them, and every call is logged.

See <https://github.com/myoo-ai> for the whats and whys.

## Why

An agent that runs on its own should get only the tools its task needs. A token that reads mail and adds notes can't send mail, even when an email tells the agent to. With the tools of one application split over several tokens, the agent that reads untrusted content and the agent that acts on it run with different rights (see [the lethal trifecta](https://simonwillison.net/2025/Jun/16/the-lethal-trifecta/)). People who chat with an agent themselves give it a token that can do everything.

The framework is built on the [official Go SDK](https://github.com/modelcontextprotocol/go-sdk). It serves streamable HTTP statelessly and builds the MCP server per request, so `tools/list` shows only the caller's tools.

## Installation

```bash
go get github.com/myoo-ai/mcp-framework
```

Requires Go 1.27 or newer.

## Usage

```go
srv := mcpframework.New(mcpframework.Options[*session]{
	Name:  "notes",
	Title: "Notes",
	Authenticate: func(r *http.Request) (*mcpframework.Identity, *session, error) {
		token, ok := mcpframework.BearerToken(r)
		if !ok {
			return nil, nil, nil // 401
		}
		t, err := tokens.Lookup(r.Context(), mcpframework.HashToken(token))
		if err != nil || t == nil {
			return nil, nil, err
		}
		scope, err := mcpframework.ParseScope(t.Scope)
		if err != nil {
			return nil, nil, mcpframework.Unauthorized("the token's scope is invalid")
		}
		id := &mcpframework.Identity{Subject: "user:" + t.UserID, Name: t.UserName, Token: t.Prefix, Scope: scope}
		return id, &session{user: t.UserID}, nil
	},
	Approvals: approval.New(approval.Options{OnChange: notifyOwner}),
	Audit:     &audit.SQL{DB: db, Table: "mcp_audit"},
})

type noteIn struct {
	ID   int64  `json:"id"`
	Text string `json:"text" jsonschema:"markdown"`
}

srv.Tool(mcpframework.Tool{Name: "add_note", Title: "Add note", Description: "Adds a note.", Class: mcpframework.Write},
	func(ctx context.Context, s *session, in noteIn) (any, error) {
		return s.addNote(ctx, in.ID, in.Text) // a value is sent as JSON, a string as text, an error as a tool error
	})

srv.Resources("note", readNote, mcpframework.Resource{URI: "note://{id}", Name: "note", MIMEType: "text/markdown"})

http.Handle("/mcp", srv)
```

A tool's class (`Read`, `Write`, `Destructive`, `External` or `Navigate`) sets its MCP annotations and the `_meta.approval` hint (`auto`, `ask` or `confirm`) that harnesses such as [vue-ai-component](https://github.com/SKevo18/vue-ai-component) read. `Exposes` marks results with private data or content third parties wrote. The tool list includes both under `_meta.trifecta`, so a harness can refuse to give one agent private data, untrusted content and a way to send data out at once.

`Options` also takes the server instructions, skills (served through the skills extension of vue-ai-component and as `skill://` resources), fixed resources that depend on the session, and a result encoder.

## Scopes

A scope is a list of entries separated by spaces or commas. The application stores it with the token as plain text.

```plain
get_ticket            a tool
get_*                 tools matching a pattern
@read                 every tool of a class: @read, @write, @destructive, @external, @navigate
email://*             resources whose URI matches
*                     every tool and resource
add_note?             allowed, and each call waits for the token owner's approval
!send_*               refused, whatever else allows it
```

`DefaultTokenScope` is `* @destructive? @external?`: everything, with deletions and outgoing messages held. The application's own pages pass `Full`, because the harness in the page asks the user before it calls a tool.

## Approvals

A held call creates a request in an `approval.Broker`, keyed by who calls which tool with which arguments. `OnChange` tells the application, which shows the request to the token's owner with an Approve button that calls `Decide`.

The call waits for the token owner's decision for `Options.Hold`, 50 seconds by default, because Cloudflare closes a request that stays silent for 100 seconds. A client that sent a progress token over a streamed response gets progress notifications and waits until the request expires (15 minutes by default). If the owner doesn't decide in time, the call answers with a tool error that says it is pending, with the request in `_meta.approval`. The agent calls the tool again with the same arguments, which joins the same request. After the owner approves, the next identical call runs once. After the owner denies, the next identical call answers that the owner denied it.

Requests live in memory. After a restart, the agent's next call creates a new request.

## Audit log

Every tool call, resource read, refused token and approval decision becomes an `audit.Entry` with the identity, the arguments, the outcome, the duration and the start of the result. `audit.Slog`, `audit.JSONL` and `audit.Multi` write to logs, and `audit.SQL` writes to a table of the application's database (SQLite or MySQL/MariaDB) and queries it for an activity page. The columns are listed in [`audit/audit.go`](audit/audit.go).

## Other packages

- `relay` forwards tool calls to a user's open browser tab over the application's event stream, for tools that act in the page, and returns the answer.
- `dispatch` serves API requests through the application's own HTTP handler in process, so tools go through the same permission checks and realtime events as the pages.

## Used by

- [witmail](https://github.com/SKevo18/witmail), a mail app with a ticket under each conversation
- [Poznámkovač](https://github.com/poznamkovac/poznamkovac), study notes
- [myoo-ai/cah](https://github.com/myoo-ai/cah), which dispatches agents in isolated boxes
