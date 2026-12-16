package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	telebot "gopkg.in/tucnak/telebot.v2"
)

const testDingoPool = "c825168836c5bf850dec38567eb4771c2e03eea28658ff291df768ae"

// dingoMetricsServer serves body as Dingo's /metrics.
func dingoMetricsServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func singlePoolMetrics(epoch, slots int, next uint64, lastEpoch, lastWon int) string {
	return fmt.Sprintf(`# HELP dingo_leader_next_slot absolute slot number of the next scheduled leader slot
# TYPE dingo_leader_next_slot gauge
dingo_leader_next_slot{chain="cardano",network="mainnet"} %g
dingo_leader_schedule_epoch{chain="cardano",network="mainnet"} %d
dingo_leader_schedule_leader_slots{chain="cardano",network="mainnet"} %d
dingo_leader_scheduled_slots_elapsed_total{chain="cardano",network="mainnet"} 0
dingo_metrics_leader_last_epoch_slots_won_int{chain="cardano",network="mainnet"} %d
dingo_metrics_leader_last_evaluated_epoch_int{chain="cardano",network="mainnet"} %d
dingo_metrics_leader_slot_won_total{chain="cardano",network="mainnet"} 0
`, float64(next), epoch, slots, lastWon, lastEpoch)
}

func TestFetchDingoLeaderMetrics(t *testing.T) {
	srv := dingoMetricsServer(t, singlePoolMetrics(674, 6, 205883964, 675, 4))
	m, err := fetchDingoLeaderMetrics(context.Background(), srv.Client(), srv.URL+"/", testDingoPool)
	if err != nil {
		t.Fatalf("fetchDingoLeaderMetrics: %v", err)
	}
	want := dingoLeaderMetrics{Epoch: 674, LeaderSlots: 6, NextSlot: 205883964, LastEvaluatedEpoch: 675, LastEvaluatedSlots: 4}
	if *m != want {
		t.Errorf("got %+v, want %+v", *m, want)
	}
}

func TestFetchDingoLeaderMetricsMultiPool(t *testing.T) {
	other := strings.Repeat("ab", 28)
	body := fmt.Sprintf(`dingo_leader_next_slot{pool_id=%q} 100
dingo_leader_schedule_epoch{pool_id=%q} 674
dingo_leader_schedule_leader_slots{pool_id=%q} 9
dingo_leader_next_slot{network="mainnet",pool_id=%q} 205883964
dingo_leader_schedule_epoch{network="mainnet",pool_id=%q} 674
dingo_leader_schedule_leader_slots{network="mainnet",pool_id=%q} 6
`, other, other, other, testDingoPool, testDingoPool, testDingoPool)
	srv := dingoMetricsServer(t, body)
	m, err := fetchDingoLeaderMetrics(context.Background(), srv.Client(), srv.URL, strings.ToUpper(testDingoPool))
	if err != nil {
		t.Fatalf("fetchDingoLeaderMetrics: %v", err)
	}
	if m.LeaderSlots != 6 || m.NextSlot != 205883964 {
		t.Errorf("picked the wrong pool's series: %+v", *m)
	}
}

func TestFetchDingoLeaderMetricsMissing(t *testing.T) {
	srv := dingoMetricsServer(t, "dingo_chain_tip_slot 5\n")
	if _, err := fetchDingoLeaderMetrics(context.Background(), srv.Client(), srv.URL, testDingoPool); err == nil {
		t.Fatal("expected an error when Dingo exports no leader schedule series")
	}
}

func TestMetricLabel(t *testing.T) {
	labels := `chain="cardano",xpool_id="no",pool_id="abc"`
	if v, ok := metricLabel(labels, "pool_id"); !ok || v != "abc" {
		t.Errorf("metricLabel = %q, %v; want abc", v, ok)
	}
	if _, ok := metricLabel(`chain="cardano"`, "pool_id"); ok {
		t.Error("found a label that is not there")
	}
}

func scheduleWithSlots(epoch int, slots ...uint64) *LeaderSchedule {
	s := &LeaderSchedule{Epoch: epoch, EpochNonce: strings.Repeat("ab", 32), PoolStake: 1, TotalStake: 2}
	for n, slot := range slots {
		s.AssignedSlots = append(s.AssignedSlots, LeaderSlot{No: n + 1, Slot: slot})
	}
	return s
}

func TestCompareScheduleWithDingo(t *testing.T) {
	// Epoch 674 on mainnet starts at slot 205804800.
	cur := &dingoLeaderMetrics{Epoch: 674, LeaderSlots: 2, NextSlot: 205883964, LastEvaluatedEpoch: 675, LastEvaluatedSlots: 1}

	cases := []struct {
		name      string
		schedule  *LeaderSchedule
		wantOK    bool
		wantMatch bool
	}{
		{"current epoch matches", scheduleWithSlots(674, 205850000, 205883964), true, true},
		{"current epoch count differs", scheduleWithSlots(674, 205883964), true, false},
		{"next slot missing", scheduleWithSlots(674, 205850000, 205883965), true, false},
		{"next epoch from last computed", scheduleWithSlots(675, 206300000), true, true},
		{"next epoch count differs", scheduleWithSlots(675, 206300000, 206300001), true, false},
		{"epoch Dingo does not cover", scheduleWithSlots(676, 206700000), false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, ok := compareScheduleWithDingo(tc.schedule, cur, MainnetNetworkMagic)
			if ok != tc.wantOK || c.Match != tc.wantMatch {
				t.Errorf("ok=%v match=%v, want ok=%v match=%v (%+v)", ok, c.Match, tc.wantOK, tc.wantMatch, c)
			}
		})
	}

	// After a Dingo restart the last-computed gauges are 0: the next epoch
	// can't be confirmed until it becomes the current schedule.
	restarted := &dingoLeaderMetrics{Epoch: 674, LeaderSlots: 2, NextSlot: 205883964}
	if _, ok := compareScheduleWithDingo(scheduleWithSlots(675, 206300000), restarted, MainnetNetworkMagic); ok {
		t.Error("next epoch confirmed without Dingo data for it")
	}
}

// postedStore is a stubStore that records the posted flag.
type postedStore struct {
	stubStore
	posted bool
}

func (s *postedStore) IsSchedulePosted(ctx context.Context, epoch int) bool { return s.posted }
func (s *postedStore) MarkSchedulePosted(ctx context.Context, epoch int) error {
	s.posted = true
	return nil
}

// telegramCounter is a fake Telegram API that counts sent messages.
func telegramCounter(t *testing.T) (*telebot.Bot, *atomic.Int32) {
	t.Helper()
	var sends atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			sends.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":1,"date":0,"chat":{"id":1}}}`)
	}))
	t.Cleanup(srv.Close)
	bot, err := telebot.NewBot(telebot.Settings{URL: srv.URL, Token: "test", Offline: true})
	if err != nil {
		t.Fatalf("telebot: %v", err)
	}
	return bot, &sends
}

func TestConfirmAndPostLeaderlog(t *testing.T) {
	metrics := singlePoolMetrics(674, 6, 205883964, 675, 2)
	cases := []struct {
		name       string
		schedule   *LeaderSchedule
		posted     bool
		wantResult bool
		wantSends  int32
	}{
		{"confirmed: posted once", scheduleWithSlots(675, 206300000, 206300001), false, true, 1},
		{"mismatch: held back", scheduleWithSlots(675, 206300000), false, false, 0},
		{"not covered yet: held back", scheduleWithSlots(676, 206700000), false, false, 0},
		{"already posted: never reposted", scheduleWithSlots(675, 206300000, 206300001), true, true, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := dingoMetricsServer(t, metrics)
			bot, sends := telegramCounter(t)
			store := &postedStore{posted: tc.posted}
			idx := &Indexer{
				bot:             bot,
				store:           store,
				telegramEnabled: true,
				telegramChannel: "-100123",
				dingoURL:        srv.URL,
				poolId:          testDingoPool,
				networkMagic:    MainnetNetworkMagic,
				leaderlogTZ:     "UTC",
			}
			got := idx.confirmAndPostLeaderlog(context.Background(), tc.schedule)
			if got != tc.wantResult || sends.Load() != tc.wantSends {
				t.Errorf("result=%v sends=%d, want result=%v sends=%d", got, sends.Load(), tc.wantResult, tc.wantSends)
			}
		})
	}
}

func TestConfirmScheduleWithDingoUnreachable(t *testing.T) {
	idx := &Indexer{dingoURL: "http://127.0.0.1:1", poolId: testDingoPool, networkMagic: MainnetNetworkMagic}
	err := idx.confirmScheduleWithDingo(context.Background(), scheduleWithSlots(675, 1))
	if !errors.Is(err, errScheduleNotConfirmed) {
		t.Errorf("err = %v, want errScheduleNotConfirmed", err)
	}
	if err := (&Indexer{}).confirmScheduleWithDingo(context.Background(), scheduleWithSlots(675, 1)); err != nil {
		t.Errorf("without dingoURL every schedule is confirmed, got %v", err)
	}
}

// The slot times duckBot posts must be the slots' real wall-clock times.
func TestMainnetSlotTime(t *testing.T) {
	got := makeSlotToTime(MainnetNetworkMagic)(205883964)
	want := time.Unix(1591566291+205883964, 0).UTC()
	if !got.Equal(want) {
		t.Errorf("slot 205883964 at %s, want %s", got, want)
	}
}
