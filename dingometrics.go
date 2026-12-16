// dingometrics.go - cross-check duckBot's leader schedule against Dingo
//
// When leaderlog.dingoURL is set (the forging Dingo node's metrics listener),
// duckBot still computes the full schedule itself, but compares it with the
// schedule summary Dingo exports as Prometheus metrics: the schedule epoch,
// its leader slot count and the next leader slot. A disagreement is logged
// with the inputs duckBot used, so a wrong schedule can be traced. /nextblock
// answers from Dingo's next slot.

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

var dingoHTTPClient = &http.Client{Timeout: 15 * time.Second}

// dingoScheduleCheckInterval is how often the stored schedule is compared
// with Dingo's metrics.
const dingoScheduleCheckInterval = 10 * time.Minute

// dingoLeaderMetrics is the schedule summary a Dingo block producer exports.
type dingoLeaderMetrics struct {
	Epoch       int    // dingo_leader_schedule_epoch; 0 before any schedule
	LeaderSlots int    // dingo_leader_schedule_leader_slots, for Epoch
	NextSlot    uint64 // dingo_leader_next_slot; 0 when no cached schedule has one
	// The schedule Dingo last computed in this process, usually the next
	// epoch's, set once Dingo computes it after the stability window.
	// Both are 0 when Dingo loaded its schedules from disk after a restart.
	LastEvaluatedEpoch int // dingo_metrics_leader_last_evaluated_epoch_int
	LastEvaluatedSlots int // dingo_metrics_leader_last_epoch_slots_won_int
}

// fetchDingoLeaderMetrics reads the leader schedule metrics from Dingo's
// metrics listener at baseURL. With several producer pools Dingo labels the
// series with pool_id; only poolIDHex's series are used then.
func fetchDingoLeaderMetrics(ctx context.Context, client *http.Client, baseURL, poolIDHex string) (*dingoLeaderMetrics, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/metrics", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("querying dingo metrics: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("dingo metrics: HTTP %d", resp.StatusCode)
	}

	values := map[string]float64{}
	scanner := bufio.NewScanner(io.LimitReader(resp.Body, 64<<20))
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "dingo_leader_") && !strings.HasPrefix(line, "dingo_metrics_leader_last_") {
			continue
		}
		name, labels, value, ok := parseMetricLine(line)
		if !ok {
			continue
		}
		switch name {
		case "dingo_leader_schedule_epoch", "dingo_leader_schedule_leader_slots", "dingo_leader_next_slot",
			"dingo_metrics_leader_last_evaluated_epoch_int", "dingo_metrics_leader_last_epoch_slots_won_int":
		default:
			continue
		}
		if pool, has := metricLabel(labels, "pool_id"); has && !strings.EqualFold(pool, poolIDHex) {
			continue
		}
		values[name] = value
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("reading dingo metrics: %w", err)
	}

	epoch, okEpoch := values["dingo_leader_schedule_epoch"]
	slots, okSlots := values["dingo_leader_schedule_leader_slots"]
	next, okNext := values["dingo_leader_next_slot"]
	if !okEpoch || !okSlots || !okNext {
		return nil, fmt.Errorf("dingo metrics have no leader schedule series for pool %s (not a block producer, or Dingo too old)", poolIDHex)
	}
	return &dingoLeaderMetrics{
		Epoch:              int(epoch),
		LeaderSlots:        int(slots),
		NextSlot:           uint64(next),
		LastEvaluatedEpoch: int(values["dingo_metrics_leader_last_evaluated_epoch_int"]),
		LastEvaluatedSlots: int(values["dingo_metrics_leader_last_epoch_slots_won_int"]),
	}, nil
}

// parseMetricLine splits a Prometheus text-format sample line into its name,
// label block (without braces) and value.
func parseMetricLine(line string) (name, labels string, value float64, ok bool) {
	rest := line
	if open := strings.IndexByte(line, '{'); open >= 0 {
		end := strings.LastIndexByte(line, '}')
		if end < open {
			return "", "", 0, false
		}
		name, labels, rest = line[:open], line[open+1:end], line[end+1:]
	} else {
		sp := strings.IndexByte(line, ' ')
		if sp < 0 {
			return "", "", 0, false
		}
		name, rest = line[:sp], line[sp:]
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return "", "", 0, false
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return "", "", 0, false
	}
	return name, labels, v, true
}

// metricLabel returns the value of label key in a Prometheus label block.
func metricLabel(labels, key string) (string, bool) {
	needle := key + `="`
	idx := strings.Index(labels, needle)
	for idx > 0 && labels[idx-1] != ',' && labels[idx-1] != ' ' {
		next := strings.Index(labels[idx+1:], needle)
		if next < 0 {
			return "", false
		}
		idx += next + 1
	}
	if idx < 0 {
		return "", false
	}
	start := idx + len(needle)
	end := strings.IndexByte(labels[start:], '"')
	if end < 0 {
		return "", false
	}
	return labels[start : start+end], true
}

// dingoScheduleComparison is the outcome of comparing duckBot's stored
// schedule for Dingo's schedule epoch with Dingo's metrics.
type dingoScheduleComparison struct {
	Epoch      int
	DuckSlots  int
	DingoSlots int
	NextSlot   uint64
	NextFound  bool // NextSlot is in duckBot's schedule (true when not checkable)
	Match      bool
}

// dingoSlotCount returns how many leader slots Dingo has for epoch, if its
// metrics cover that epoch: the current schedule, or the one it last computed.
func (m *dingoLeaderMetrics) dingoSlotCount(epoch int) (int, bool) {
	switch {
	case epoch <= 0:
		return 0, false
	case m.Epoch == epoch:
		return m.LeaderSlots, true
	case m.LastEvaluatedEpoch == epoch:
		return m.LastEvaluatedSlots, true
	}
	return 0, false
}

// compareScheduleWithDingo compares duckBot's schedule with Dingo's slot
// count for the same epoch, and checks that Dingo's next slot, when it falls
// in that epoch, is one of duckBot's slots. ok is false when Dingo's metrics
// do not cover the schedule's epoch yet.
func compareScheduleWithDingo(schedule *LeaderSchedule, m *dingoLeaderMetrics, networkMagic int) (c dingoScheduleComparison, ok bool) {
	dingoSlots, ok := m.dingoSlotCount(schedule.Epoch)
	if !ok {
		return dingoScheduleComparison{}, false
	}
	c = dingoScheduleComparison{
		Epoch:      schedule.Epoch,
		DuckSlots:  len(schedule.AssignedSlots),
		DingoSlots: dingoSlots,
		NextSlot:   m.NextSlot,
		NextFound:  true,
	}
	if m.NextSlot > 0 && SlotToEpoch(m.NextSlot, networkMagic) == schedule.Epoch {
		c.NextFound = slices.ContainsFunc(schedule.AssignedSlots, func(s LeaderSlot) bool {
			return s.Slot == m.NextSlot
		})
	}
	c.Match = c.DuckSlots == c.DingoSlots && c.NextFound
	return c, true
}

// dingoCheckState remembers the last logged comparison per epoch so a
// steady result is logged once, not every interval.
type dingoCheckState struct {
	mu   sync.Mutex
	last map[int]dingoScheduleComparison
}

func (s *dingoCheckState) changed(c dingoScheduleComparison) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		s.last = make(map[int]dingoScheduleComparison)
	}
	prev, ok := s.last[c.Epoch]
	s.last[c.Epoch] = c
	return !ok || prev != c
}

// checkScheduleAgainstDingo compares the stored schedule for Dingo's
// schedule epoch with Dingo's metrics and logs the result when it changes.
// A mismatch is logged with the nonce and stake duckBot computed from.
func (i *Indexer) checkScheduleAgainstDingo(ctx context.Context) {
	m, err := fetchDingoLeaderMetrics(ctx, dingoHTTPClient, i.dingoURL, i.poolId)
	if err != nil {
		log.Printf("[dingo-check] %v", err)
		return
	}
	if m.Epoch == 0 {
		return
	}
	for _, epoch := range []int{m.Epoch, m.LastEvaluatedEpoch} {
		if epoch == 0 {
			continue
		}
		schedule, err := i.store.GetLeaderSchedule(ctx, epoch)
		if err != nil || schedule == nil {
			continue // duckBot has not computed this epoch yet
		}
		c, ok := compareScheduleWithDingo(schedule, m, i.networkMagic)
		if !ok || !i.dingoCheck.changed(c) {
			continue
		}
		logDingoComparison("[dingo-check]", c, schedule)
	}
}

// logDingoComparison logs a comparison; a mismatch carries the nonce and
// stake duckBot computed from, to trace why it differs.
func logDingoComparison(prefix string, c dingoScheduleComparison, schedule *LeaderSchedule) {
	if c.Match {
		log.Printf("%s epoch %d: duckBot schedule matches Dingo (%d slots)", prefix, c.Epoch, c.DuckSlots)
		return
	}
	log.Printf("%s epoch %d: MISMATCH duckBot %d slots, Dingo %d slots; Dingo next slot %d in duckBot schedule: %v; duckBot computed from nonce %s, pool stake %d, total stake %d",
		prefix, c.Epoch, c.DuckSlots, c.DingoSlots, c.NextSlot, c.NextFound,
		schedule.EpochNonce, schedule.PoolStake, schedule.TotalStake)
}

// errScheduleNotConfirmed means Dingo has not confirmed a schedule (its
// metrics do not cover the epoch yet, or it is unreachable); the schedule is
// held back and retried.
var errScheduleNotConfirmed = errors.New("not confirmed by Dingo yet")

// errScheduleMismatch means Dingo's schedule differs from duckBot's.
var errScheduleMismatch = errors.New("differs from Dingo's schedule")

// confirmScheduleWithDingo reports whether Dingo agrees with schedule. It
// returns nil when Dingo confirms it, errScheduleNotConfirmed when Dingo
// cannot say yet, and errScheduleMismatch (logged with duckBot's inputs) when
// Dingo disagrees. Without leaderlog.dingoURL every schedule is confirmed.
func (i *Indexer) confirmScheduleWithDingo(ctx context.Context, schedule *LeaderSchedule) error {
	if i.dingoURL == "" {
		return nil
	}
	m, err := fetchDingoLeaderMetrics(ctx, dingoHTTPClient, i.dingoURL, i.poolId)
	if err != nil {
		log.Printf("[dingo-check] %v", err)
		return errScheduleNotConfirmed
	}
	c, ok := compareScheduleWithDingo(schedule, m, i.networkMagic)
	if !ok {
		return errScheduleNotConfirmed
	}
	if i.dingoCheck.changed(c) {
		logDingoComparison("[dingo-check]", c, schedule)
	}
	if !c.Match {
		return errScheduleMismatch
	}
	return nil
}

// runDingoScheduleCheck runs checkScheduleAgainstDingo now and then every
// dingoScheduleCheckInterval until ctx is done.
func (i *Indexer) runDingoScheduleCheck(ctx context.Context) {
	ticker := time.NewTicker(dingoScheduleCheckInterval)
	defer ticker.Stop()
	for {
		checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		i.checkScheduleAgainstDingo(checkCtx)
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// dingoNextSlot returns Dingo's next leader slot and its time, or ok=false
// when Dingo is not configured, unreachable, or has no upcoming slot.
func (i *Indexer) dingoNextSlot(ctx context.Context) (slot uint64, at time.Time, ok bool) {
	if i.dingoURL == "" {
		return 0, time.Time{}, false
	}
	m, err := fetchDingoLeaderMetrics(ctx, dingoHTTPClient, i.dingoURL, i.poolId)
	if err != nil {
		log.Printf("[nextblock] dingo: %v", err)
		return 0, time.Time{}, false
	}
	if m.NextSlot == 0 {
		return 0, time.Time{}, false
	}
	at = makeSlotToTime(i.networkMagic)(m.NextSlot)
	if !at.After(time.Now()) {
		return 0, time.Time{}, false
	}
	return m.NextSlot, at, true
}
