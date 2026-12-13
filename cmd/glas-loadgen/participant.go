package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"sync"
	"time"
)

// voteRetries are the waits before a ballot's second and third attempts.
var voteRetries = []time.Duration{time.Second, 3 * time.Second}

// readEvery is how often a participant reads the room's state.
const readEvery = time.Second

// participant is one student: a cookie, and a ballot per poll.
type participant struct {
	base   *url.URL
	code   string
	client *http.Client // with the participant's cookie jar
	stats  *stats
	joined bool
	voted  map[string]bool // poll IDs it has voted in, or tried to; only run touches it
	votes  sync.WaitGroup  // ballots in flight
}

func newParticipant(base *url.URL, code string, transport http.RoundTripper, st *stats) *participant {
	jar, _ := cookiejar.New(nil) // never fails without options
	return &participant{base: base, code: code, client: &http.Client{Transport: transport, Jar: jar}, stats: st,
		voted: map[string]bool{}}
}

func (p *participant) url(path string) string { return p.base.JoinPath(path).String() }

// run joins, then reads the room's state every second and votes once in
// each open poll, until the room closes or ctx ends. A failed read is tried
// again a second later. Each ballot runs on its own, so a slow one doesn't
// keep the participant from the next poll. run returns when its ballots
// have.
func (p *participant) run(ctx context.Context) {
	defer p.votes.Wait()
	if _, err := retry(ctx, func() (struct{}, error) { return struct{}{}, p.join(ctx) }); err != nil {
		p.stats.add(func(s *stats) { s.JoinFailures++; s.note("join: " + err.Error()) })
		return
	}
	p.joined = true
	tick := time.NewTicker(readEvery)
	defer tick.Stop()
	for {
		if s, err := p.state(ctx); err == nil {
			if s.Room.Status != "open" {
				return
			}
			if s.Poll != nil && s.Poll.Status == "open" && s.MyBallot == nil && !p.voted[s.Poll.ID] && len(s.Poll.Options) > 0 {
				p.voted[s.Poll.ID] = true
				pollID, option := s.Poll.ID, s.Poll.Options[rand.IntN(len(s.Poll.Options))].ID //nolint:gosec // G404: a simulated choice.
				p.votes.Go(func() { p.vote(ctx, pollID, option) })
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// join opens the room's page, which sets the participant's cookie.
func (p *participant) join(ctx context.Context) error {
	a, err := do(ctx, p.client, http.MethodGet, p.url("/r/"+p.code), nil, "")
	if err == nil && a.status != http.StatusOK {
		err = fmt.Errorf("answered %d", a.status)
	}
	return err
}

// state reads GET /r/{code}/state.
func (p *participant) state(ctx context.Context) (state, error) {
	var s state
	a, err := do(ctx, p.client, http.MethodGet, p.url("/r/"+p.code+"/state"), nil, "application/json")
	if err != nil {
		return s, err
	}
	if a.status != http.StatusOK {
		return s, fmt.Errorf("state: %d", a.status)
	}
	return s, json.Unmarshal(a.body, &s)
}

// vote waits 0 to 3 s, as a person reads the question, then sends the
// ballot and records the outcome.
func (p *participant) vote(ctx context.Context, pollID, option string) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(think()):
	}
	err := p.ballot(context.WithoutCancel(ctx), pollID, option)
	p.stats.add(func(s *stats) {
		switch {
		case errors.Is(err, errLate):
			s.VotesLate++ // the poll closed first; the final counts still catch a lost vote
		case err != nil:
			s.VotesFailed++
			s.note(fmt.Sprintf("vote in poll %s: %v", pollID, err))
		default:
			s.VotesOK++
			s.counted(pollID, option)
		}
	})
}

// errLate is a ballot for a poll that closed before it arrived.
var errLate = errors.New("the poll had closed")

// ballot posts a ballot, retried after about 1 s and 3 s on a network error,
// 502 or 503. ok and already_voted both mean it counted, once: a retry of a
// ballot that committed answers already_voted.
func (p *participant) ballot(ctx context.Context, pollID, option string) error {
	for attempt := 0; ; attempt++ {
		err := p.ballotOnce(ctx, pollID, option)
		if err == nil || !errors.Is(err, errRetry) || attempt == len(voteRetries) {
			return err
		}
		p.stats.add(func(s *stats) { s.VoteRetries++ })
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(voteRetries[attempt]):
		}
	}
}

func (p *participant) ballotOnce(ctx context.Context, pollID, option string) error {
	a, err := do(ctx, p.client, http.MethodPost, p.url("/r/"+p.code+"/polls/"+pollID+"/ballot"),
		url.Values{"option": {option}}, "application/json")
	if err != nil {
		return err
	}
	var reply struct {
		Status string
		Error  struct{ Code string }
	}
	_ = json.Unmarshal(a.body, &reply)
	switch {
	case a.status == http.StatusOK && (reply.Status == "ok" || reply.Status == "already_voted"):
		return nil
	case a.status == http.StatusConflict && reply.Error.Code == "poll_not_open":
		return errLate
	default:
		return fmt.Errorf("answered %d %q %q", a.status, reply.Status, reply.Error.Code)
	}
}
