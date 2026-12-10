package approval

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func request(args string) Request {
	return Request{Server: "mail", Subject: "user:1", Name: "kevin", Tool: "send_draft", Arguments: json.RawMessage(args)}
}

func TestPendingRequestExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var changes []Status
		b := New(Options{TTL: time.Minute, OnChange: func(r Request) {
			mu.Lock()
			defer mu.Unlock()
			changes = append(changes, r.Status)
		}})
		got, err := b.Await(t.Context(), request(`{"id":1}`), time.Second)
		if err != nil || got.Status != Pending {
			t.Fatalf("Await = %v, %v; want a pending request", got.Status, err)
		}
		time.Sleep(90 * time.Second)
		synctest.Wait()
		if _, ok := b.Get(got.ID); ok {
			t.Error("an expired request is still listed")
		}
		got2, err := b.Await(t.Context(), request(`{ "id": 1 }`), time.Second)
		if err != nil || got2.Status != Expired || got2.ID != got.ID {
			t.Fatalf("Await after expiry = %v %s, %v; want the expired request %s", got2.Status, got2.ID, err, got.ID)
		}
		got3, _ := b.Await(t.Context(), request(`{"id":1}`), time.Second)
		if got3.Status != Pending || got3.ID == got.ID {
			t.Errorf("Await after reporting the expiry = %v %s; want a new pending request", got3.Status, got3.ID)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(changes) != 3 || changes[0] != Pending || changes[1] != Expired || changes[2] != Pending {
			t.Errorf("changes = %v; want pending, expired, pending", changes)
		}
	})
}

func TestAwaitWakesOnDecision(t *testing.T) {
	b := New(Options{})
	done := make(chan Request)
	go func() {
		r, _ := b.Await(context.Background(), request(`{}`), time.Minute)
		done <- r
	}()
	var id string
	for id == "" {
		if p := b.Pending("user:1"); len(p) == 1 {
			id = p[0].ID
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := b.Decide(id, true, "kevin"); err != nil {
		t.Fatal(err)
	}
	if r := <-done; r.Status != Used || r.By != "kevin" {
		t.Errorf("Await = %v by %q; want used, approved by kevin", r.Status, r.By)
	}
	if _, err := b.Decide(id, true, "kevin"); !errors.Is(err, ErrUnknown) {
		t.Errorf("Decide on a used approval = %v; want ErrUnknown", err)
	}
}

func TestDifferentArgumentsAskSeparately(t *testing.T) {
	b := New(Options{})
	r1, _ := b.Await(t.Context(), request(`{"to":"a@example.com"}`), time.Millisecond)
	r2, _ := b.Await(t.Context(), request(`{"to":"b@example.com"}`), time.Millisecond)
	if r1.ID == r2.ID || len(b.Pending("")) != 2 {
		t.Errorf("requests with different arguments share id %s", r1.ID)
	}
	if len(b.Pending("user:2")) != 0 {
		t.Error("another subject sees the requests")
	}
}
