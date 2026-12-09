// Package activity keeps an in-memory picture of what the daemon is doing
// right now (the poll cycle, reviews in flight) and a short feed of recent
// events, for the live status page. Nothing here is persisted: it starts
// empty when the daemon starts. A nil *Tracker is valid and records nothing.
package activity

import (
	"sort"
	"sync"
	"time"
)

// DefaultMaxEvents is how many recent events a Tracker keeps.
const DefaultMaxEvents = 200

// Event levels.
const (
	LevelInfo  = "info"
	LevelOK    = "ok"
	LevelWarn  = "warn"
	LevelError = "error"
)

// Event kinds name what a routine (info) event is about, so the page can give
// each its own icon. Verdicts, warnings and errors are marked by Verdict and
// Level instead.
const (
	KindStart          = "start"           // a model run started
	KindPoll           = "poll"            // a poll was requested
	KindDaemon         = "daemon"          // the daemon started
	KindScheduleOpen   = "schedule-open"   // the schedule window opened
	KindScheduleClosed = "schedule-closed" // the schedule window closed
	KindUnpark         = "unpark"          // failed attempts were cleared
	KindConfig         = "config"          // repository settings changed
)

// Run is a review whose model run is in progress.
type Run struct {
	Repo      string    `json:"repo"`
	PRNumber  int64     `json:"pr_number"`
	Title     string    `json:"title"`
	Kind      string    `json:"kind"` // "review" or "follow-up"
	StartedAt time.Time `json:"started_at"`
}

// Event is one line of the live feed.
type Event struct {
	Seq      uint64    `json:"seq"` // increasing; a stable identity for the page
	At       time.Time `json:"at"`
	Level    string    `json:"level"`
	Repo     string    `json:"repo,omitempty"`
	PRNumber int64     `json:"pr_number,omitempty"`
	Message  string    `json:"message"`
	// Verdict is set on a published review ("approve", "comment",
	// "request-changes") so the page can mark it by verdict.
	Verdict string `json:"verdict,omitempty"`
	// Kind is one of the Kind constants on an info event; "" for others.
	Kind string `json:"kind,omitempty"`
}

// Cycle is the state of the poll loop.
type Cycle struct {
	Running    bool      `json:"running"`
	Number     int       `json:"number"`
	StartedAt  time.Time `json:"started_at,omitzero"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
	Polling    string    `json:"polling,omitempty"` // repo being fetched, "" once reviews start
	Queued     int       `json:"queued"`            // reviews queued this cycle
	NextPollAt time.Time `json:"next_poll_at,omitzero"`
	LastResult string    `json:"last_result,omitempty"`
}

// Snapshot is a consistent copy of the tracker's state.
type Snapshot struct {
	Cycle   Cycle   `json:"cycle"`
	Running []Run   `json:"running"`
	Events  []Event `json:"events"` // newest first
}

type runKey struct {
	repo string
	pr   int64
}

// Tracker records daemon activity. It is safe for concurrent use.
type Tracker struct {
	mu        sync.Mutex
	maxEvents int
	cycle     Cycle
	running   map[runKey]Run
	events    []Event // oldest first; trimmed to maxEvents
	seq       uint64
	now       func() time.Time
}

// New returns a Tracker that keeps up to maxEvents events
// (DefaultMaxEvents when maxEvents <= 0).
func New(maxEvents int) *Tracker {
	if maxEvents <= 0 {
		maxEvents = DefaultMaxEvents
	}
	return &Tracker{maxEvents: maxEvents, running: map[runKey]Run{}, now: time.Now}
}

// CycleStarted marks the start of a poll cycle.
func (t *Tracker) CycleStarted() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cycle.Running = true
	t.cycle.Number++
	t.cycle.StartedAt = t.now()
	t.cycle.Polling = ""
	t.cycle.Queued = 0
	t.cycle.NextPollAt = time.Time{}
}

// PollingRepo records which repo the cycle is fetching.
func (t *Tracker) PollingRepo(repo string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cycle.Polling = repo
}

// Queued records how many reviews the cycle will run; fetching is done.
func (t *Tracker) Queued(n int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cycle.Polling = ""
	t.cycle.Queued = n
}

// CycleFinished marks the end of a poll cycle with a one-line summary.
func (t *Tracker) CycleFinished(summary string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cycle.Running = false
	t.cycle.Polling = ""
	t.cycle.FinishedAt = t.now()
	t.cycle.LastResult = summary
}

// NextPollAt records when the next cycle is due.
func (t *Tracker) NextPollAt(at time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cycle.NextPollAt = at
}

// ReviewStarted records a model run starting and adds a feed event.
func (t *Tracker) ReviewStarted(r Run) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if r.StartedAt.IsZero() {
		r.StartedAt = t.now()
	}
	t.running[runKey{r.Repo, r.PRNumber}] = r
	kind := "review"
	if r.Kind == "follow-up" {
		kind = "follow-up review"
	}
	t.addLocked(Event{Level: LevelInfo, Repo: r.Repo, PRNumber: r.PRNumber, Kind: KindStart, Message: "Started " + kind + ": " + r.Title})
}

// ReviewEnded removes a model run from the in-progress list. The outcome is
// reported separately with Add, once it has been published.
func (t *Tracker) ReviewEnded(repo string, pr int64) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.running, runKey{repo, pr})
}

// Add appends an event to the feed.
func (t *Tracker) Add(level, repo string, pr int64, message string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.addLocked(Event{Level: level, Repo: repo, PRNumber: pr, Message: message})
}

// Note appends a routine info event of the given kind (a Kind constant).
func (t *Tracker) Note(kind, repo string, pr int64, message string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.addLocked(Event{Level: LevelInfo, Kind: kind, Repo: repo, PRNumber: pr, Message: message})
}

// AddReview appends a published review's outcome, tagged with its verdict.
func (t *Tracker) AddReview(repo string, pr int64, verdict, message string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.addLocked(Event{Level: LevelOK, Repo: repo, PRNumber: pr, Verdict: verdict, Message: message})
}

func (t *Tracker) addLocked(e Event) {
	t.seq++
	e.Seq = t.seq
	e.At = t.now()
	t.events = append(t.events, e)
	if over := len(t.events) - t.maxEvents; over > 0 {
		t.events = append(t.events[:0], t.events[over:]...)
	}
}

// Snapshot returns a copy of the current state. A nil Tracker returns an
// empty snapshot.
func (t *Tracker) Snapshot() Snapshot {
	if t == nil {
		return Snapshot{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	s := Snapshot{Cycle: t.cycle, Running: make([]Run, 0, len(t.running)), Events: make([]Event, len(t.events))}
	for _, r := range t.running {
		s.Running = append(s.Running, r)
	}
	sort.Slice(s.Running, func(i, j int) bool { return s.Running[i].StartedAt.Before(s.Running[j].StartedAt) })
	for i, e := range t.events {
		s.Events[len(t.events)-1-i] = e
	}
	return s
}
