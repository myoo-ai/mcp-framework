package relay

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestCallReachesPreferredTab(t *testing.T) {
	r := New[int64]()
	first, detachFirst := r.Attach(1, "a")
	defer detachFirst()
	second, detachSecond := r.Attach(1, "b")
	defer detachSecond()
	r.Focus(1, "b", true)

	go func() {
		c := <-first
		_ = r.Resolve(1, c.ID, Result{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"from a"}`)}})
	}()
	res, err := r.Call(t.Context(), 1, "a", "get_current_page", nil, time.Second)
	if err != nil || res.Text() != "from a" {
		t.Fatalf("Call to tab a = %v, %v; want the answer of tab a", res, err)
	}

	go func() {
		c := <-second
		if err := r.Resolve(2, c.ID, Result{}); !errors.Is(err, ErrUnknownCall) {
			t.Errorf("another user resolved the call: %v", err)
		}
		_ = r.Resolve(1, c.ID, Result{IsError: true})
	}()
	res, err = r.Call(t.Context(), 1, "", "get_current_page", nil, time.Second)
	if err != nil || !res.IsError {
		t.Fatalf("Call without a preference = %v, %v; want the focused tab's error answer", res, err)
	}
}

func TestCallFailures(t *testing.T) {
	r := New[string]()
	if _, err := r.Call(t.Context(), "kevin", "", "op", nil, time.Second); !errors.Is(err, ErrNoTab) {
		t.Errorf("Call without tabs = %v; want ErrNoTab", err)
	}
	calls, detach := r.Attach("kevin", "t")
	go func() {
		<-calls
		detach()
	}()
	if _, err := r.Call(t.Context(), "kevin", "t", "op", nil, time.Second); !errors.Is(err, ErrTabClosed) {
		t.Errorf("Call to a tab that closed = %v; want ErrTabClosed", err)
	}
	_, detach = r.Attach("kevin", "t")
	defer detach()
	if _, err := r.Call(t.Context(), "kevin", "t", "op", nil, 20*time.Millisecond); !errors.Is(err, ErrTimeout) {
		t.Errorf("Call to a silent tab = %v; want ErrTimeout", err)
	}
}

func TestToolResult(t *testing.T) {
	res := Result{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"hi"}`)}, StructuredContent: json.RawMessage(`{"n":1}`)}
	tr, err := res.ToolResult()
	if err != nil || len(tr.Content) != 1 || tr.IsError {
		t.Fatalf("ToolResult = %+v, %v", tr, err)
	}
	if got, _ := json.Marshal(tr.StructuredContent); string(got) != `{"n":1}` {
		t.Errorf("structured content = %s; want {\"n\":1}", got)
	}
}

func TestWaiting(t *testing.T) {
	r := New[int64]()
	calls, detach := r.Attach(1, "a")
	defer detach()
	go func() {
		c := <-calls
		if r.Waiting(2, c.ID) || !r.Waiting(1, c.ID) {
			t.Error("Waiting doesn't match the pending call to its user")
		}
		_ = r.Resolve(1, c.ID, Result{})
	}()
	if _, err := r.Call(t.Context(), 1, "a", "op", nil, time.Second); err != nil {
		t.Fatal(err)
	}
	if r.Waiting(1, "nope") {
		t.Error("Waiting reports an unknown call")
	}
}
