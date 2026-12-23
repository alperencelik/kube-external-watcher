package watcher

import (
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
)

// pollNowDelay is the shortest time from a PollNow call to its poll. Right
// after a status write, the informer cache can still return the old status. A
// poll that reads it is lost: it finds the change in progress, and nothing asks
// for another poll.
const pollNowDelay = time.Second

// pollNowSchedule decides when run polls for PollNow.
//
// It is also the brake for a loop, where a poll starts a reconcile that calls
// PollNow. The cause can be drift that the reconciler can't fix, but also a
// status write on each poll. So it looks only at the time, and not at the
// result of a poll.
type pollNowSchedule struct {
	due  time.Time     // start of the next poll for PollNow, or zero
	last time.Time     // end of the last poll for PollNow
	gap  time.Duration // shortest time from last to the next due
}

// request schedules the poll for a call that arrived now. Only call it while
// due is zero. With spread, the polls for calls to many resources at the same
// moment start at different times.
func (s *pollNowSchedule) request(spread bool) {
	delay := pollNowDelay
	if spread {
		delay = wait.Jitter(pollNowDelay, 1)
	}
	sinceLast := time.Since(s.last)
	if sinceLast >= DefaultPollInterval {
		s.gap = 0
	}
	s.due = time.Now().Add(max(delay, s.gap-sinceLast))
	s.gap = min(max(2*s.gap, 2*pollNowDelay), DefaultPollInterval)
}

// polled notes the end of a poll. A regular poll that started before due does
// not serve the call: it can have read the old state.
func (s *pollNowSchedule) polled(start time.Time) {
	if s.due.IsZero() || start.Before(s.due) {
		return
	}
	s.due, s.last = time.Time{}, time.Now()
}
