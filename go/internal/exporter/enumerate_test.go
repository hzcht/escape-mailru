package exporter

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"mexporter/internal/mailapi"
)

func TestExpandThreadsParallelAndOrdered(t *testing.T) {
	f := newFake()
	f.expandDelay = 20 * time.Millisecond
	threads := make([]mailapi.Thread, 4)
	for i := range threads {
		id := fmt.Sprintf("t%d", i)
		threads[i] = mailapi.Thread{ID: id, Length: 2, Last: "m"}
		f.threads[id] = []mailapi.Message{{ID: id + "-a"}, {ID: id + "-b"}}
	}
	s := New(f, nil, Options{Workers: 4, AccountDir: t.TempDir()})

	got, err := s.expandThreads(context.Background(), threads)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(threads) {
		t.Fatalf("results = %d, want %d", len(got), len(threads))
	}
	for i, exp := range got {
		if exp.failed || len(exp.msgs) != 2 {
			t.Fatalf("result %d = %+v", i, exp)
		}
		if want := fmt.Sprintf("t%d-a", i); exp.msgs[0].ID != want {
			t.Fatalf("result %d starts with %q, want %q", i, exp.msgs[0].ID, want)
		}
	}
	f.mu.Lock()
	max := f.maxInflight
	f.mu.Unlock()
	if max < 2 || max > maxThreadWorkers {
		t.Fatalf("max in flight = %d, want 2..%d", max, maxThreadWorkers)
	}
}

func TestExpandThreadsSerialWhenOneWorker(t *testing.T) {
	f := newFake()
	f.expandDelay = 5 * time.Millisecond
	threads := make([]mailapi.Thread, 3)
	for i := range threads {
		id := fmt.Sprintf("t%d", i)
		threads[i] = mailapi.Thread{ID: id, Length: 2, Last: "m"}
		f.threads[id] = []mailapi.Message{{ID: id + "-a"}, {ID: id + "-b"}}
	}
	s := New(f, nil, Options{Workers: 1})
	if _, err := s.expandThreads(context.Background(), threads); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	max := f.maxInflight
	f.mu.Unlock()
	if max != 1 {
		t.Fatalf("max in flight = %d, want 1", max)
	}
}

func TestExpandThreadsAbortsOnAuth(t *testing.T) {
	f := newFake()
	threads := make([]mailapi.Thread, 4)
	for i := range threads {
		id := fmt.Sprintf("t%d", i)
		threads[i] = mailapi.Thread{ID: id, Length: 2, Last: "m"}
		f.threads[id] = []mailapi.Message{{ID: id + "-a"}, {ID: id + "-b"}}
	}
	f.threadErr["t1"] = mailapi.ErrAuth
	s := New(f, nil, Options{Workers: 4})
	if _, err := s.expandThreads(context.Background(), threads); !errors.Is(err, mailapi.ErrAuth) {
		t.Fatalf("err = %v, want ErrAuth", err)
	}
}

func TestHandleThreadsKeepsPageOrder(t *testing.T) {
	f := newFake()
	f.expandDelay = 10 * time.Millisecond
	threads := make([]mailapi.Thread, 3)
	for i := range threads {
		id := fmt.Sprintf("t%d", i)
		threads[i] = mailapi.Thread{ID: id, Length: 2, Last: "m"}
		f.threads[id] = []mailapi.Message{{ID: id + "-a"}, {ID: id + "-b"}}
	}
	s := New(f, nil, Options{Workers: 3})
	var got []string
	emit := func(j job) error {
		got = append(got, j.messageID)
		return nil
	}
	var stats enumStats
	if err := s.handleThreads(context.Background(), threads, node("0", "Inbox", 6), "0", emit, &stats); err != nil {
		t.Fatal(err)
	}
	want := []string{"t0-a", "t0-b", "t1-a", "t1-b", "t2-a", "t2-b"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("emitted %v, want %v", got, want)
	}
}
