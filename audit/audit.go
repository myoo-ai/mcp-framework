// Package audit records the tool calls, resource reads, refused tokens and approval decisions of the identities
// that use an MCP server.
package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	KindTool     = "tool"
	KindResource = "resource"
	KindAuth     = "auth"
	KindApproval = "approval"
)

const (
	OK       = "ok"
	Failed   = "error"
	Refused  = "refused"  // the token was unknown, or the scope does not allow the call
	Held     = "held"     // the call waits for a person
	Approved = "approved" // a person approved a held call
	Denied   = "denied"   // a person denied a held call
	Expired  = "expired"  // nobody decided in time, or the agent didn't use an approval in time
)

// Entry is one recorded event.
type Entry struct {
	Time      time.Time       `json:"time"`
	Server    string          `json:"server"`
	Kind      string          `json:"kind"`
	Subject   string          `json:"subject,omitempty"`
	Name      string          `json:"name,omitempty"`
	Token     string          `json:"token,omitempty"`
	Remote    string          `json:"remote,omitempty"`
	Target    string          `json:"target,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Outcome   string          `json:"outcome"`
	Error     string          `json:"error,omitempty"`
	Result    string          `json:"result,omitempty"`
	Duration  time.Duration   `json:"duration,omitempty"`
	Approval  string          `json:"approval,omitempty"`
	By        string          `json:"by,omitempty"`
}

// Logger stores entries. Log must not block for long, since tool calls wait for it.
type Logger interface {
	Log(ctx context.Context, e Entry)
}

// Discard drops every entry.
var Discard Logger = discard{}

type discard struct{}

func (discard) Log(context.Context, Entry) {}

// Slog writes entries to l at info level, errors and refusals at warn level.
func Slog(l *slog.Logger) Logger { return slogLogger{l} }

type slogLogger struct{ l *slog.Logger }

func (s slogLogger) Log(ctx context.Context, e Entry) {
	level := slog.LevelInfo
	if e.Outcome == Failed || e.Outcome == Refused {
		level = slog.LevelWarn
	}
	attrs := []slog.Attr{slog.String("server", e.Server), slog.String("kind", e.Kind), slog.String("outcome", e.Outcome)}
	add := func(k, v string) {
		if v != "" {
			attrs = append(attrs, slog.String(k, v))
		}
	}
	add("subject", e.Subject)
	add("token", e.Token)
	add("remote", e.Remote)
	add("target", e.Target)
	add("error", e.Error)
	add("approval", e.Approval)
	add("by", e.By)
	if len(e.Arguments) > 0 {
		attrs = append(attrs, slog.String("arguments", string(e.Arguments)))
	}
	if e.Duration > 0 {
		attrs = append(attrs, slog.Duration("duration", e.Duration))
	}
	s.l.LogAttrs(ctx, level, "mcp "+e.Kind, attrs...)
}

// JSONL writes each entry as a line of JSON to w.
func JSONL(w io.Writer) Logger { return &jsonl{w: w} }

type jsonl struct {
	mu sync.Mutex
	w  io.Writer
}

func (j *jsonl) Log(_ context.Context, e Entry) {
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	_, _ = j.w.Write(append(b, '\n'))
}

// Multi logs each entry to all of loggers.
func Multi(loggers ...Logger) Logger { return multi(loggers) }

type multi []Logger

func (m multi) Log(ctx context.Context, e Entry) {
	for _, l := range m {
		l.Log(ctx, e)
	}
}

// Truncate cuts s to at most n bytes on a rune boundary and marks the cut.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// SQL stores entries in a table of a database/sql database. The table needs these columns, created by the
// application's migrations:
//
//	id          integer primary key, auto-incremented
//	at          integer, unix milliseconds
//	server, kind, subject, name, token, remote, target, outcome, approval, by_name   text
//	arguments, error, result   text
//	duration_ms integer
//
// Queries use ? placeholders, which SQLite and MySQL/MariaDB both accept.
type SQL struct {
	DB    *sql.DB
	Table string
	// OnError gets insert errors. Nil drops them.
	OnError func(error)
}

const columns = "at, server, kind, subject, name, token, remote, target, arguments, outcome, error, result, duration_ms, approval, by_name"

// Log inserts e.
func (s *SQL) Log(ctx context.Context, e Entry) {
	_, err := s.DB.ExecContext(context.WithoutCancel(ctx),
		"INSERT INTO "+s.Table+" ("+columns+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		e.Time.UnixMilli(), e.Server, e.Kind, e.Subject, e.Name, e.Token, e.Remote, e.Target, string(e.Arguments),
		e.Outcome, e.Error, e.Result, e.Duration.Milliseconds(), e.Approval, e.By)
	if err != nil && s.OnError != nil {
		s.OnError(err)
	}
}

// Filter selects entries for Query. Empty fields match everything.
type Filter struct {
	Subject string
	Token   string
	// Before limits the result to entries with a smaller id, for paging.
	Before int64
	// Limit is the page size, 100 when it is out of 1 to 500.
	Limit int
}

// PageSize is the number of entries Query returns at most.
func (f Filter) PageSize() int {
	if f.Limit <= 0 || f.Limit > 500 {
		return 100
	}
	return f.Limit
}

// Record is a stored entry with its id.
type Record struct {
	ID int64 `json:"id"`
	Entry
}

// Query returns the newest entries that match f, newest first.
func (s *SQL) Query(ctx context.Context, f Filter) ([]Record, error) {
	q := "SELECT id, " + columns + " FROM " + s.Table + " WHERE 1 = 1"
	var args []any
	if f.Subject != "" {
		q += " AND subject = ?"
		args = append(args, f.Subject)
	}
	if f.Token != "" {
		q += " AND token = ?"
		args = append(args, f.Token)
	}
	if f.Before > 0 {
		q += " AND id < ?"
		args = append(args, f.Before)
	}
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, f.PageSize())
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		var r Record
		var at, ms int64
		var arguments string
		if err := rows.Scan(&r.ID, &at, &r.Server, &r.Kind, &r.Subject, &r.Name, &r.Token, &r.Remote, &r.Target,
			&arguments, &r.Outcome, &r.Error, &r.Result, &ms, &r.Approval, &r.By); err != nil {
			return nil, err
		}
		r.Time = time.UnixMilli(at)
		r.Duration = time.Duration(ms) * time.Millisecond
		if arguments != "" {
			r.Arguments = json.RawMessage(arguments)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Prune deletes entries older than before.
func (s *SQL) Prune(ctx context.Context, before time.Time) error {
	_, err := s.DB.ExecContext(ctx, "DELETE FROM "+s.Table+" WHERE at < ?", before.UnixMilli())
	return err
}
