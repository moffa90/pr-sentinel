package activity

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestTracker_LifecycleAndSnapshot(t *testing.T) {
	tr := New(3)
	base := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	tick := 0
	tr.now = func() time.Time { tick++; return base.Add(time.Duration(tick) * time.Second) }

	tr.CycleStarted()
	tr.PollingRepo("o/r")
	if s := tr.Snapshot(); !s.Cycle.Running || s.Cycle.Number != 1 || s.Cycle.Polling != "o/r" {
		t.Fatalf("cycle = %+v", s.Cycle)
	}
	tr.Queued(2)
	tr.ReviewStarted(Run{Repo: "o/r", PRNumber: 2, Title: "b", Kind: "review"})
	tr.ReviewStarted(Run{Repo: "o/r", PRNumber: 1, Title: "a", Kind: "follow-up"})

	s := tr.Snapshot()
	if s.Cycle.Polling != "" || s.Cycle.Queued != 2 {
		t.Errorf("cycle = %+v, want fetching done and 2 queued", s.Cycle)
	}
	if len(s.Running) != 2 || s.Running[0].PRNumber != 2 {
		t.Errorf("running = %+v, want both, oldest first", s.Running)
	}

	tr.ReviewEnded("o/r", 2)
	tr.Add(LevelOK, "o/r", 2, "posted")
	tr.Add(LevelError, "o/r", 1, "failed")
	tr.CycleFinished("1 reviewed")
	tr.NextPollAt(base.Add(10 * time.Minute))

	s = tr.Snapshot()
	if len(s.Running) != 1 || s.Running[0].PRNumber != 1 {
		t.Errorf("running = %+v, want only PR 1", s.Running)
	}
	if len(s.Events) != 3 || s.Events[0].Message != "failed" || s.Events[2].Message != "Started follow-up review: a" {
		t.Errorf("events = %+v, want the newest 3, newest first", s.Events)
	}
	if s.Cycle.Running || s.Cycle.LastResult != "1 reviewed" || s.Cycle.NextPollAt.IsZero() {
		t.Errorf("cycle = %+v", s.Cycle)
	}

	// The snapshot is a copy.
	s.Events[0].Message = "changed"
	if tr.Snapshot().Events[0].Message != "failed" {
		t.Error("snapshot shares memory with the tracker")
	}
}

func TestTracker_NilIsSafe(t *testing.T) {
	var tr *Tracker
	tr.CycleStarted()
	tr.PollingRepo("x")
	tr.Queued(1)
	tr.ReviewStarted(Run{})
	tr.ReviewEnded("x", 1)
	tr.Add(LevelInfo, "", 0, "x")
	tr.CycleFinished("")
	tr.NextPollAt(time.Now())
	if s := tr.Snapshot(); s.Cycle.Running || len(s.Events) != 0 {
		t.Errorf("snapshot = %+v", s)
	}
}

func TestTracker_Concurrent(t *testing.T) {
	tr := New(50)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tr.ReviewStarted(Run{Repo: "o/r", PRNumber: int64(i), Kind: "review"})
			tr.Add(LevelOK, "o/r", int64(i), fmt.Sprint(i))
			_ = tr.Snapshot()
			tr.ReviewEnded("o/r", int64(i))
		}(i)
	}
	wg.Wait()
	if s := tr.Snapshot(); len(s.Running) != 0 || len(s.Events) != 40 {
		t.Errorf("running=%d events=%d, want 0/40", len(s.Running), len(s.Events))
	}
}
