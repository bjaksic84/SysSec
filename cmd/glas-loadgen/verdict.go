package main

import (
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"
)

// stats is what every client records, shared and locked.
type stats struct {
	mu sync.Mutex

	Clients      int `json:"clients"`
	Polls        int `json:"polls"`
	VotesOK      int `json:"votes_ok"`
	VotesLate    int `json:"votes_late"`
	VotesFailed  int `json:"votes_failed"`
	VoteRetries  int `json:"vote_retries"`
	JoinFailures int `json:"join_failures"`
	// MissedPolls counts, over every participant that joined, the polls it
	// never voted in: it never read the room's state while they were open.
	MissedPolls int            `json:"missed_polls"`
	Statuses    map[int]int    `json:"http_statuses"`
	Versions    map[string]int `json:"responses_by_version"`
	// PerSecond counts responses by X-Glas-Version, one entry per second
	// since the start, to show a restart or a version change (D-143).
	PerSecond map[string][]int `json:"responses_per_second_by_version"`
	start     time.Time
	Duration  time.Duration               `json:"duration_ns"`
	Failures  []string                    `json:"failures"`
	Notes     []string                    `json:"notes,omitempty"`
	ballots   map[string]map[string]int64 // poll ID, option ID: ballots that counted
}

func newStats() *stats {
	return &stats{Statuses: map[int]int{}, Versions: map[string]int{}, PerSecond: map[string][]int{}, start: time.Now(),
		ballots: map[string]map[string]int64{}}
}

// add changes s under its lock.
func (s *stats) add(f func(*stats)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

// counted records a ballot that counted. Callers hold the lock.
func (s *stats) counted(pollID, option string) {
	if s.ballots[pollID] == nil {
		s.ballots[pollID] = map[string]int64{}
	}
	s.ballots[pollID][option]++
}

// note keeps the first few problems for the report. Callers hold the lock.
func (s *stats) note(msg string) {
	if len(s.Notes) < 20 {
		s.Notes = append(s.Notes, msg)
	}
}

// version counts a response by its X-Glas-Version. Callers hold the lock.
func (s *stats) version(v string) {
	if v == "" {
		v = "none"
	}
	s.Versions[v]++
	sec := int(time.Since(s.start) / time.Second)
	series := s.PerSecond[v]
	for len(series) <= sec {
		series = append(series, 0)
	}
	series[sec]++
	s.PerSecond[v] = series
}

// judge fills s.Failures (spec section 4): no failed vote or join, no poll
// a participant never got to vote in, and for every poll, the final counts
// Glas reports equal the ballots that counted, option by option. final maps a poll ID to its counts by option ID. Callers
// hold no lock.
func (s *stats) judge(final map[string]map[string]int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.VotesFailed > 0 {
		s.Failures = append(s.Failures, fmt.Sprintf("%d votes failed", s.VotesFailed))
	}
	if s.JoinFailures > 0 {
		s.Failures = append(s.Failures, fmt.Sprintf("%d clients couldn't join", s.JoinFailures))
	}
	if s.MissedPolls > 0 {
		s.Failures = append(s.Failures, fmt.Sprintf("participants missed %d polls: they never saw them open", s.MissedPolls))
	}
	for _, id := range slices.Sorted(maps.Keys(final)) {
		options := slices.Collect(maps.Keys(final[id]))
		for o := range s.ballots[id] {
			if _, ok := final[id][o]; !ok {
				options = append(options, o)
			}
		}
		slices.Sort(options)
		for _, o := range options {
			if got, want := final[id][o], s.ballots[id][o]; got != want {
				s.Failures = append(s.Failures, fmt.Sprintf("poll %s, option %s: Glas counted %d, %d ballots counted", id, o, got, want))
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(s.ballots)) {
		if _, ok := final[id]; !ok {
			s.Failures = append(s.Failures, fmt.Sprintf("poll %s took ballots but has no final counts", id))
		}
	}
}
