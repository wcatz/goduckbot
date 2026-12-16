package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	telebot "gopkg.in/tucnak/telebot.v2"
)

const (
	testDingoPool  = "c825168836c5bf850dec38567eb4771c2e03eea28658ff291df768ae"
	testDingoNonce = "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"
)

func testSlotToTime(slot uint64) time.Time { return time.Unix(int64(slot), 0).UTC() }

// dingoServer serves body with status for GET /leader/schedule and records
// the epoch query it was asked for.
func dingoServer(t *testing.T, status int, body string, gotEpoch *string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/leader/schedule" {
			http.NotFound(w, r)
			return
		}
		if gotEpoch != nil {
			*gotEpoch = r.URL.Query().Get("epoch")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func dingoBody(epoch int, pool, nonce string, start, count uint64, slots string) string {
	return fmt.Sprintf(`{"schedules":[{"format_version":3,"epoch":%d,"pool_id":%q,"pool_stake":1000,"total_stake":100000,"epoch_nonce":%q,"epoch_start_slot":%d,"epoch_slot_count":%d,"era_id":6,"leader_slots":%s}]}`,
		epoch, pool, nonce, start, count, slots)
}

func TestFetchDingoSchedule(t *testing.T) {
	var gotEpoch string
	srv := dingoServer(t, http.StatusOK, dingoBody(674, strings.ToUpper(testDingoPool), testDingoNonce, 1000, 500, "[1400,1003,1200]"), &gotEpoch)

	s, err := fetchDingoSchedule(context.Background(), srv.Client(), srv.URL+"/", 674, testDingoPool, testSlotToTime)
	if err != nil {
		t.Fatalf("fetchDingoSchedule: %v", err)
	}
	if gotEpoch != "674" {
		t.Errorf("asked dingo for epoch %q, want 674", gotEpoch)
	}
	if s.Epoch != 674 || s.EpochNonce != testDingoNonce || s.PoolStake != 1000 || s.TotalStake != 100000 {
		t.Errorf("schedule header = %+v", s)
	}
	if s.Sigma != 0.01 || s.IdealSlots != 500*ActiveSlotCoeff*0.01 {
		t.Errorf("sigma %v ideal %v", s.Sigma, s.IdealSlots)
	}
	want := []LeaderSlot{
		{No: 1, Slot: 1003, SlotInEpoch: 3, At: testSlotToTime(1003)},
		{No: 2, Slot: 1200, SlotInEpoch: 200, At: testSlotToTime(1200)},
		{No: 3, Slot: 1400, SlotInEpoch: 400, At: testSlotToTime(1400)},
	}
	if len(s.AssignedSlots) != len(want) {
		t.Fatalf("got %d slots, want %d: %+v", len(s.AssignedSlots), len(want), s.AssignedSlots)
	}
	for n := range want {
		if s.AssignedSlots[n] != want[n] {
			t.Errorf("slot %d = %+v, want %+v", n, s.AssignedSlots[n], want[n])
		}
	}
}

func TestFetchDingoScheduleEmptyEpoch(t *testing.T) {
	srv := dingoServer(t, http.StatusOK, dingoBody(674, testDingoPool, testDingoNonce, 1000, 500, "[]"), nil)
	s, err := fetchDingoSchedule(context.Background(), srv.Client(), srv.URL, 674, testDingoPool, testSlotToTime)
	if err != nil {
		t.Fatalf("fetchDingoSchedule: %v", err)
	}
	if len(s.AssignedSlots) != 0 {
		t.Errorf("got %d slots, want none", len(s.AssignedSlots))
	}
}

func TestFetchDingoScheduleNotFound(t *testing.T) {
	cases := map[string]*httptest.Server{
		"404":        dingoServer(t, http.StatusNotFound, `{"error":"no schedule"}`, nil),
		"other pool": dingoServer(t, http.StatusOK, dingoBody(674, strings.Repeat("ab", 28), testDingoNonce, 1000, 500, "[1003]"), nil),
		"no entries": dingoServer(t, http.StatusOK, `{"schedules":[]}`, nil),
	}
	for name, srv := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := fetchDingoSchedule(context.Background(), srv.Client(), srv.URL, 674, testDingoPool, testSlotToTime)
			if !errors.Is(err, errDingoScheduleNotFound) {
				t.Errorf("err = %v, want errDingoScheduleNotFound", err)
			}
		})
	}
}

func TestFetchDingoScheduleRejectsBadRecords(t *testing.T) {
	cases := map[string]*httptest.Server{
		"server error":  dingoServer(t, http.StatusServiceUnavailable, `{"error":"not a producer"}`, nil),
		"disabled":      plainNotFoundServer(t),
		"wrong epoch":   dingoServer(t, http.StatusOK, dingoBody(673, testDingoPool, testDingoNonce, 1000, 500, "[1003]"), nil),
		"short nonce":   dingoServer(t, http.StatusOK, dingoBody(674, testDingoPool, "0102", 1000, 500, "[1003]"), nil),
		"slot past end": dingoServer(t, http.StatusOK, dingoBody(674, testDingoPool, testDingoNonce, 1000, 500, "[1500]"), nil),
		"slot before":   dingoServer(t, http.StatusOK, dingoBody(674, testDingoPool, testDingoNonce, 1000, 500, "[999]"), nil),
		"bad json":      dingoServer(t, http.StatusOK, `{"schedules":`, nil),
	}
	for name, srv := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := fetchDingoSchedule(context.Background(), srv.Client(), srv.URL, 674, testDingoPool, testSlotToTime)
			if err == nil || errors.Is(err, errDingoScheduleNotFound) {
				t.Errorf("err = %v, want a hard error", err)
			}
		})
	}
}

func TestSameLeaderSchedule(t *testing.T) {
	base := func() *LeaderSchedule {
		return &LeaderSchedule{Epoch: 674, EpochNonce: testDingoNonce, PoolStake: 1, TotalStake: 2,
			AssignedSlots: []LeaderSlot{{Slot: 10}, {Slot: 20}}}
	}
	if !sameLeaderSchedule(base(), base()) {
		t.Error("identical schedules reported different")
	}
	other := base()
	other.AssignedSlots[1].Slot = 21
	if sameLeaderSchedule(base(), other) {
		t.Error("different slots reported same")
	}
	other = base()
	other.EpochNonce = strings.Repeat("00", 32)
	if sameLeaderSchedule(base(), other) {
		t.Error("different nonce reported same")
	}
	if sameLeaderSchedule(nil, base()) {
		t.Error("nil schedule reported same")
	}
}

// A schedule stored before Dingo became the source (or one Dingo has since
// recomputed) is marked stale so the trigger reposts Dingo's version; one that
// matches Dingo is left alone.
func TestVerifyDingoScheduleMarksStale(t *testing.T) {
	srv := dingoServer(t, http.StatusOK, dingoBody(674, testDingoPool, testDingoNonce, 1000, 500, "[1003,1200]"), nil)
	idx := &Indexer{
		dingoScheduleURL: srv.URL,
		poolId:           testDingoPool,
		networkMagic:     MainnetNetworkMagic,
		scheduleExists:   map[int]bool{674: true},
		leaderlogFailed:  map[int]time.Time{},
	}

	matching, err := idx.dingoSchedule(context.Background(), 674)
	if err != nil {
		t.Fatalf("dingoSchedule: %v", err)
	}
	idx.store = &stubStore{schedule: matching}
	idx.verifyDingoSchedule(674)
	if idx.scheduleStale[674] || !idx.scheduleExists[674] {
		t.Fatalf("matching schedule marked stale")
	}

	wrong := *matching
	wrong.AssignedSlots = matching.AssignedSlots[:1]
	idx.store = &stubStore{schedule: &wrong}
	idx.verifyDingoSchedule(674)
	if !idx.scheduleStale[674] || idx.scheduleExists[674] {
		t.Fatalf("differing schedule not marked stale: stale=%v exists=%v", idx.scheduleStale[674], idx.scheduleExists[674])
	}
}

// /leaderlog in Dingo mode serves and stores Dingo's schedule without
// computing one.
func TestComputeAndReplyLeaderlogFromDingo(t *testing.T) {
	srv := dingoServer(t, http.StatusOK, dingoBody(674, testDingoPool, testDingoNonce, 1000, 500, "[1003]"), nil)
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":1,"date":0,"chat":{"id":1}}}`)
	}))
	defer tgSrv.Close()
	bot, err := telebot.NewBot(telebot.Settings{URL: tgSrv.URL, Token: "test", Offline: true})
	if err != nil {
		t.Fatalf("telebot: %v", err)
	}
	store := &stubStore{}
	idx := &Indexer{
		bot:              bot,
		store:            store,
		dingoScheduleURL: srv.URL,
		poolId:           testDingoPool,
		networkMagic:     MainnetNetworkMagic,
		// No VRF key and no nonce tracker: computing would panic.
	}
	idx.computeAndReplyLeaderlog(&telebot.Chat{ID: 1}, 674)
	if store.insertedSchedule == nil || len(store.insertedSchedule.AssignedSlots) != 1 ||
		store.insertedSchedule.AssignedSlots[0].Slot != 1003 {
		t.Fatalf("dingo schedule not stored: %+v", store.insertedSchedule)
	}
}

type errScheduleStore struct{ stubStore }

func (s *errScheduleStore) GetLeaderSchedule(ctx context.Context, epoch int) (*LeaderSchedule, error) {
	return nil, errors.New("db down")
}

// A DB read error is not a schedule change: it must not trigger a repost.
func TestVerifyDingoScheduleIgnoresStoreError(t *testing.T) {
	srv := dingoServer(t, http.StatusOK, dingoBody(674, testDingoPool, testDingoNonce, 1000, 500, "[1003]"), nil)
	idx := &Indexer{
		store:            &errScheduleStore{},
		dingoScheduleURL: srv.URL,
		poolId:           testDingoPool,
		networkMagic:     MainnetNetworkMagic,
		scheduleExists:   map[int]bool{674: true},
		leaderlogFailed:  map[int]time.Time{},
	}
	idx.verifyDingoSchedule(674)
	if idx.scheduleStale[674] || !idx.scheduleExists[674] {
		t.Fatalf("store error marked the schedule stale")
	}
}

// plainNotFoundServer answers like Dingo with the schedule endpoint disabled:
// Go's mux plain-text 404.
func plainNotFoundServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	return srv
}
