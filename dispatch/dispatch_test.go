package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

type userKey struct{}

func TestJSON(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/notes", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Text string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"text": in.Text, "by": r.Context().Value(userKey{}), "ip": r.RemoteAddr})
	})
	mux.HandleFunc("DELETE /api/notes/1", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"not yours"}`))
	})
	mux.HandleFunc("GET /api/panic", func(http.ResponseWriter, *http.Request) { panic("boom") })
	d := &Dispatcher{Handler: mux, Prefix: "/api", Error: func(status int, body []byte) error {
		var e struct{ Message string }
		_ = json.Unmarshal(body, &e)
		return fmt.Errorf("%d %s", status, e.Message)
	}}
	ctx := context.WithValue(t.Context(), userKey{}, "kevin")

	var out map[string]string
	if err := d.JSON(ctx, http.MethodPost, "/notes", map[string]string{"text": "hi"}, &out); err != nil {
		t.Fatal(err)
	}
	if out["text"] != "hi" || out["by"] != "kevin" || out["ip"] != "127.0.0.1:0" {
		t.Errorf("POST /notes = %v; want the note by kevin from 127.0.0.1", out)
	}
	if err := d.JSON(ctx, http.MethodDelete, "/notes/1", nil, nil); err == nil || err.Error() != "403 not yours" {
		t.Errorf("DELETE /notes/1 = %v; want the decoded 403", err)
	}
	if err := d.JSON(ctx, http.MethodGet, "/panic", nil, nil); err == nil || err.Error() != "the server failed to handle the request" {
		t.Errorf("GET /panic = %v; want a recovered panic", err)
	}
}
