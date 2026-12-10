// Package dispatch serves API requests in process through an application's own HTTP handler, so tools that change
// data go through the same validation, permissions and events as the application's pages.
package dispatch

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
)

// Dispatcher serves requests through Handler. The caller's identity travels in the context, which the application
// reads like it does for its pages.
type Dispatcher struct {
	Handler http.Handler
	// Prefix goes before every path, for example "/api/v1".
	Prefix string
	// Prepare adjusts each request before it is served, for example to set the client address.
	Prepare func(r *http.Request)
	// Error turns a response with a status outside 2xx into the error a tool returns. The default uses the body.
	Error func(status int, body []byte) error
	// Logger gets handler panics. The default is slog.Default.
	Logger *slog.Logger
}

// Response is a served response.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

type recorder struct {
	status int
	header http.Header
	body   bytes.Buffer
}

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) Write(b []byte) (int, error) { return r.body.Write(b) }
func (r *recorder) WriteHeader(code int)        { r.status = cmp.Or(r.status, code) }

// Do serves a request with a body of contentType. A response outside 2xx comes back as an error.
func (d *Dispatcher) Do(ctx context.Context, method, path, contentType string, body io.Reader) (res *Response, err error) {
	if body == nil {
		body = http.NoBody
	}
	req, err := http.NewRequestWithContext(ctx, method, d.Prefix+path, body)
	if err != nil {
		return nil, err
	}
	req.RemoteAddr = "127.0.0.1:0"
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	if d.Prepare != nil {
		d.Prepare(req)
	}
	rec := &recorder{header: http.Header{}}
	defer func() {
		if p := recover(); p != nil {
			cmp.Or(d.Logger, slog.Default()).Error("dispatch panic", "method", method, "path", path, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
			res, err = nil, errors.New("the server failed to handle the request")
		}
	}()
	d.Handler.ServeHTTP(rec, req)
	status := cmp.Or(rec.status, http.StatusOK)
	if status < 200 || status > 299 {
		if d.Error != nil {
			return nil, d.Error(status, rec.body.Bytes())
		}
		return nil, fmt.Errorf("API error %d: %s", status, strings.TrimSpace(rec.body.String()))
	}
	return &Response{Status: status, Header: rec.header, Body: rec.body.Bytes()}, nil
}

// JSON sends in as a JSON body, unless it is nil, and decodes the answer into out, unless it is nil or the answer
// has no content.
func (d *Dispatcher) JSON(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	ct := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, ct = bytes.NewReader(b), "application/json"
	}
	res, err := d.Do(ctx, method, path, ct, body)
	if err != nil {
		return err
	}
	if out == nil || res.Status == http.StatusNoContent || len(res.Body) == 0 {
		return nil
	}
	return json.Unmarshal(res.Body, out)
}
