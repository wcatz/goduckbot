package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/blinklabs-io/adder/event"
	koios "github.com/cardano-community/koios-go-client/v3"
)

func sampleMint() mintNotification {
	return mintNotification{
		PoolName:       "Star Forge",
		TxCount:        5,
		SizePercentage: 3.65,
		Interval:       "22s",
		EpochBlocks:    9,
		TotalBlocks:    5384,
		HasBlock:       true,
		ScriptTxs:      1,
		Steps:          190_000_000,
		Mem:            500_000,
		MaxSteps:       20_000_000_000,
		MaxMem:         72_000_000,
		HasProto:       true,
		ProtoMinor:     69,
	}
}

// xWeightedLen approximates X's character count: URLs count as 23 and
// characters outside Latin ranges (emoji etc.) count as 2.
func xWeightedLen(s string) int {
	n := 0
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(line, "https://") {
			n += 23 + 1
			continue
		}
		for _, r := range line {
			if r > 0x10FF {
				n += 2
			} else {
				n++
			}
		}
		n++
	}
	return n - 1
}

func TestFormatMintMessageTweetFits(t *testing.T) {
	n := sampleMint()
	n.PoolName = ""
	n.TxCount = 300
	n.ScriptTxs = 300
	n.SizePercentage = 100
	n.Interval = "120m59s"
	n.EpochBlocks = 999
	n.TotalBlocks = 9_999_999
	n.HasNodeBlocks = true
	n.NodeBlocks = 9_999_999
	n.Links = []string{adastatBlockURL(MainnetNetworkMagic, strings.Repeat("f", 64))}
	msg := formatMintMessage(n)
	if l := xWeightedLen(msg); l > 280 {
		t.Fatalf("worst-case tweet is %d weighted chars (> 280):\n%s", l, msg)
	}
}

func TestFormatMintMessageContent(t *testing.T) {
	n := sampleMint()
	msg := formatMintMessage(n)
	for _, want := range []string{"Star Forge", "Scripts: 1/5 txs", "Steps 0.9% · Mem 0.7%", "Node: Dingo"} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in:\n%s", want, msg)
		}
	}

	n.ScriptTxs, n.Steps, n.Mem = 0, 0, 0
	n.ProtoMinor = 0
	msg = formatMintMessage(n)
	if strings.Contains(msg, "Steps") || !strings.Contains(msg, "Node: Haskell") {
		t.Errorf("unexpected no-script/Haskell message:\n%s", msg)
	}

	n.HasBlock, n.HasProto = false, false
	msg = formatMintMessage(n)
	if strings.Contains(msg, "Scripts") || strings.Contains(msg, "Node:") {
		t.Errorf("block-less message should omit scripts and node:\n%s", msg)
	}
	if !utf8.ValidString(msg) {
		t.Error("invalid UTF-8")
	}
}

func TestFormatMintMessageNodeBlocks(t *testing.T) {
	n := sampleMint()
	n.HasNodeBlocks = true
	n.NodeBlocks = 43
	if msg := formatMintMessage(n); !strings.Contains(msg, "Node: Dingo(43)\n") {
		t.Errorf("missing Dingo count in:\n%s", msg)
	}
	n.ProtoMinor = 0
	n.NodeBlocks = 5348
	if msg := formatMintMessage(n); !strings.Contains(msg, "Node: Haskell(5348)\n") {
		t.Errorf("missing Haskell count in:\n%s", msg)
	}
}

func TestNodeBlockCount(t *testing.T) {
	if got := nodeBlockCount(dingoProtoMinor, 5391, 43); got != 43 {
		t.Errorf("dingo: got %d, want 43", got)
	}
	if got := nodeBlockCount(0, 5391, 43); got != 5348 {
		t.Errorf("haskell: got %d, want 5348", got)
	}
	if got := nodeBlockCount(0, 10, 43); got != 0 {
		t.Errorf("haskell underflow: got %d, want 0", got)
	}
}

func TestFetchPoolBlockCountByProtoMinor(t *testing.T) {
	var gotQuery, gotPrefer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery, gotPrefer = r.URL.RawQuery, r.Header.Get("Prefer")
		w.Header().Set("Content-Range", "0-0/43")
		w.Write([]byte(`[{"block_height":1}]`))
	}))
	defer srv.Close()

	n, err := fetchPoolBlockCountByProtoMinor(context.Background(), srv.URL, "pool1abc", dingoProtoMinor)
	if err != nil || n != 43 {
		t.Fatalf("got %d, %v; want 43", n, err)
	}
	if gotPrefer != "count=exact" {
		t.Errorf("Prefer header = %q", gotPrefer)
	}
	for _, want := range []string{"pool=eq.pool1abc", "proto_minor=eq.69"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("query %q missing %q", gotQuery, want)
		}
	}

	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "*/0")
		w.Write([]byte(`[]`))
	}))
	defer empty.Close()
	if n, err := fetchPoolBlockCountByProtoMinor(context.Background(), empty.URL, "pool1abc", dingoProtoMinor); err != nil || n != 0 {
		t.Errorf("empty: got %d, %v; want 0", n, err)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer bad.Close()
	if _, err := fetchPoolBlockCountByProtoMinor(context.Background(), bad.URL, "pool1abc", dingoProtoMinor); err == nil {
		t.Error("want error on 429")
	}
}

func TestAdastatBlockURL(t *testing.T) {
	h := strings.Repeat("a", 64)
	cases := map[int]string{
		MainnetNetworkMagic: "https://adastat.net/blocks/" + h,
		PreprodNetworkMagic: "https://preprod.adastat.net/blocks/" + h,
		PreviewNetworkMagic: "https://preview.adastat.net/blocks/" + h,
	}
	for magic, want := range cases {
		if got := adastatBlockURL(magic, h); got != want {
			t.Errorf("magic %d: got %q, want %q", magic, got, want)
		}
	}
}

func TestNodeImplementation(t *testing.T) {
	if nodeImplementation(69) != "Dingo" || nodeImplementation(0) != "Haskell" {
		t.Error("wrong node implementation mapping")
	}
}

func TestCountNodeBlockUnknownUntilLoaded(t *testing.T) {
	i := &Indexer{totalBlocks: 100}
	if _, ok := i.countNodeBlock(dingoProtoMinor); ok {
		t.Fatal("count reported before Dingo blocks were loaded")
	}
	if err := i.loadDingoBlocks(context.Background(), func(context.Context) (uint64, error) { return 40, nil }); err != nil {
		t.Fatal(err)
	}
	if n, ok := i.countNodeBlock(dingoProtoMinor); !ok || n != 41 {
		t.Errorf("dingo: got %d, %v; want 41, true", n, ok)
	}
	if n, ok := i.countNodeBlock(0); !ok || n != 59 {
		t.Errorf("haskell: got %d, %v; want 59, true", n, ok)
	}
}

func TestRetryDingoBlocksRecovers(t *testing.T) {
	i := &Indexer{totalBlocks: 100}
	var calls atomic.Int32
	fetch := func(context.Context) (uint64, error) {
		if calls.Add(1) < 3 {
			return 0, errors.New("context deadline exceeded")
		}
		return 81, nil
	}
	done := make(chan struct{})
	go func() {
		i.retryDingoBlocks(context.Background(), fetch, time.Millisecond, 4*time.Millisecond)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("retry did not finish")
	}
	if calls.Load() != 3 {
		t.Errorf("fetch calls = %d, want 3", calls.Load())
	}
	if n, ok := i.countNodeBlock(dingoProtoMinor); !ok || n != 82 {
		t.Errorf("got %d, %v; want 82, true", n, ok)
	}
}

func TestRetryDingoBlocksStopsOnCancel(t *testing.T) {
	i := &Indexer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		i.retryDingoBlocks(ctx, func(context.Context) (uint64, error) { return 0, errors.New("down") }, time.Millisecond, time.Millisecond)
		close(done)
	}()
	time.Sleep(10 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("retry did not stop after cancel")
	}
	if _, ok := i.countNodeBlock(dingoProtoMinor); ok {
		t.Error("count enabled without a successful fetch")
	}
}

// --- Minted-block confirmation (pendingMint) ---

const (
	mintTestPool  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	mintTestOther = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	mintTestEpoch = 600
	mintTestBlock = 12_000_000 // block number of our minted block
)

var (
	mintTestSlot = GetEpochStartSlot(mintTestEpoch, MainnetNetworkMagic) + 1000
	mintTestHash = strings.Repeat("3", 64)
)

func otherHash(n uint64) string { return fmt.Sprintf("%064x", n) }

// mintSink records notifications instead of posting them.
type mintSink struct {
	mu     sync.Mutex
	sent   []mintNotification
	hashes []string
}

func (s *mintSink) notify(n mintNotification, blockHash string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, n)
	s.hashes = append(s.hashes, blockHash)
}

func (s *mintSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sent)
}

type verifyFunc = func(ctx context.Context, blockHash string) (bool, uint64, error)

// newMintTestIndexer returns an Indexer with 5 epoch blocks, 100 lifetime
// blocks and 40 Dingo blocks, a mock Koios verifier and a recording sink.
// Polling has no wall-clock delay.
func newMintTestIndexer(t *testing.T, verify verifyFunc) (*Indexer, *mintSink) {
	t.Helper()
	prevSlotNumber = 0
	i := &Indexer{
		poolId:       mintTestPool,
		store:        &stubStore{},
		networkMagic: MainnetNetworkMagic,
		epoch:        mintTestEpoch,
		epochBlocks:  5,
		totalBlocks:  100,
	}
	sink := &mintSink{}
	i.verifyBlockOnChain = verify
	i.mintNotifySink = sink.notify
	i.mintPollInterval = time.Nanosecond
	i.mintPollAttempts = 3
	if err := i.loadDingoBlocks(context.Background(), func(context.Context) (uint64, error) { return 40, nil }); err != nil {
		t.Fatal(err)
	}
	return i, sink
}

func sendBlock(t *testing.T, i *Indexer, slot, blockNo uint64, hash, issuer string) {
	t.Helper()
	evt := event.Event{
		Type:      "input.block",
		Timestamp: time.Now(),
		Context:   event.BlockContext{SlotNumber: slot, BlockNumber: blockNo},
		Payload:   event.BlockEvent{IssuerVkey: issuer, BlockHash: hash, BlockBodySize: 4096, TransactionCount: 7},
	}
	if err := i.handleEvent(evt); err != nil {
		t.Fatalf("handleEvent block: %v", err)
	}
}

func sendRollback(t *testing.T, i *Indexer, slot uint64) {
	t.Helper()
	evt := event.Event{Type: "input.rollback", Timestamp: time.Now(), Payload: event.RollbackEvent{SlotNumber: slot}}
	if err := i.handleEvent(evt); err != nil {
		t.Fatalf("handleEvent rollback: %v", err)
	}
}

// sendFollowers extends the chain by n other-pool blocks after our block.
func sendFollowers(t *testing.T, i *Indexer, from, n uint64) {
	t.Helper()
	for k := from; k < from+n; k++ {
		sendBlock(t, i, mintTestSlot+k*20, mintTestBlock+k, otherHash(k), mintTestOther)
	}
}

func waitMints(t *testing.T, i *Indexer) {
	t.Helper()
	done := make(chan struct{})
	go func() { i.mintWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second): // deadlock guard only; never hit when passing
		t.Fatal("mint verification goroutines did not finish")
	}
}

func assertCountersUnchanged(t *testing.T, i *Indexer) {
	t.Helper()
	i.mintMu.Lock()
	eb, tb := i.epochBlocks, i.totalBlocks
	i.mintMu.Unlock()
	i.nodeBlocksMu.Lock()
	db := i.dingoBlocks
	i.nodeBlocksMu.Unlock()
	if eb != 5 || tb != 100 || db != 40 {
		t.Errorf("counters moved: epochBlocks=%d totalBlocks=%d dingoBlocks=%d; want 5/100/40", eb, tb, db)
	}
}

func dingoPending() *pendingMint {
	return &pendingMint{
		Slot:        mintTestSlot,
		BlockNumber: mintTestBlock,
		BlockHash:   mintTestHash,
		BlockEpoch:  mintTestEpoch,
		base: mintNotification{
			PoolName: "Star Forge", TxCount: 7, SizePercentage: 4.5, Interval: "20s",
			HasBlock: true, HasProto: true, ProtoMinor: dingoProtoMinor,
		},
	}
}

// Scenario 1: our block loses the slot battle and is rolled back before it is
// 3 blocks deep. Koios is never asked and nothing is posted or counted.
func TestMintRolledBackBeforeConfirmations(t *testing.T) {
	var calls atomic.Int32
	i, sink := newMintTestIndexer(t, func(context.Context, string) (bool, uint64, error) {
		calls.Add(1)
		return true, mintTestSlot, nil
	})

	sendBlock(t, i, mintTestSlot, mintTestBlock, mintTestHash, mintTestPool)
	sendFollowers(t, i, 1, 1)
	sendRollback(t, i, mintTestSlot-5)
	// The winning fork continues well past the confirmation depth.
	sendBlock(t, i, mintTestSlot, mintTestBlock, otherHash(999), mintTestOther)
	sendFollowers(t, i, 1, 10)
	waitMints(t, i)

	if n := sink.count(); n != 0 {
		t.Fatalf("sent %d notifications for a rolled-back block, want 0", n)
	}
	if calls.Load() != 0 {
		t.Errorf("Koios asked %d times about a rolled-back block", calls.Load())
	}
	assertCountersUnchanged(t, i)
}

// Scenario 1b: a competing block for the same slot arrives without an
// explicit rollback event; our block is orphaned.
func TestMintReplacedInSameSlot(t *testing.T) {
	i, sink := newMintTestIndexer(t, func(context.Context, string) (bool, uint64, error) {
		return true, mintTestSlot, nil
	})
	sendBlock(t, i, mintTestSlot, mintTestBlock, mintTestHash, mintTestPool)
	sendBlock(t, i, mintTestSlot, mintTestBlock, otherHash(999), mintTestOther)
	sendFollowers(t, i, 1, 10)
	waitMints(t, i)
	if n := sink.count(); n != 0 {
		t.Fatalf("sent %d notifications for a replaced block, want 0", n)
	}
	assertCountersUnchanged(t, i)
}

// Scenario 2: the block reaches 3 confirmations, Koios has not indexed it yet,
// and a rollback arrives while the verifier waits for its next poll.
func TestMintRolledBackWhileWaitingOnKoios(t *testing.T) {
	called := make(chan struct{}, 16)
	var calls atomic.Int32
	i, sink := newMintTestIndexer(t, func(context.Context, string) (bool, uint64, error) {
		calls.Add(1)
		called <- struct{}{}
		return false, mintTestSlot + 10, nil // Koios not caught up
	})
	i.mintPollInterval = time.Hour // the next poll would only come after the rollback

	sendBlock(t, i, mintTestSlot, mintTestBlock, mintTestHash, mintTestPool)
	sendFollowers(t, i, 1, 3)
	select {
	case <-called:
	case <-time.After(10 * time.Second):
		t.Fatal("verification did not start at 3 confirmations")
	}
	sendRollback(t, i, mintTestSlot-1)
	waitMints(t, i)

	if n := sink.count(); n != 0 {
		t.Fatalf("sent %d notifications after rollback, want 0", n)
	}
	if calls.Load() != 1 {
		t.Errorf("Koios polled %d times, want 1", calls.Load())
	}
	assertCountersUnchanged(t, i)
}

// Scenario 2b: the rollback arrives while a Koios request is in flight; the
// request is cancelled and its result is never acted on.
func TestMintRolledBackDuringKoiosRequest(t *testing.T) {
	inFlight := make(chan struct{})
	i, sink := newMintTestIndexer(t, func(ctx context.Context, _ string) (bool, uint64, error) {
		close(inFlight)
		<-ctx.Done()
		return true, mintTestSlot, nil // would confirm if not cancelled
	})
	sendBlock(t, i, mintTestSlot, mintTestBlock, mintTestHash, mintTestPool)
	sendFollowers(t, i, 1, 3)
	select {
	case <-inFlight:
	case <-time.After(10 * time.Second):
		t.Fatal("verification did not start")
	}
	sendRollback(t, i, mintTestSlot-1)
	waitMints(t, i)
	if n := sink.count(); n != 0 {
		t.Fatalf("sent %d notifications after rollback, want 0", n)
	}
	assertCountersUnchanged(t, i)
}

// Scenario 3: Koios has indexed well past our slot and the hash is absent.
func TestMintOrphanedOnKoios(t *testing.T) {
	var calls atomic.Int32
	i, sink := newMintTestIndexer(t, func(context.Context, string) (bool, uint64, error) {
		calls.Add(1)
		return false, mintTestSlot + 80, nil
	})
	sendBlock(t, i, mintTestSlot, mintTestBlock, mintTestHash, mintTestPool)
	sendFollowers(t, i, 1, 3)
	waitMints(t, i)
	sendFollowers(t, i, 4, 5) // more depth must not restart verification
	waitMints(t, i)

	if n := sink.count(); n != 0 {
		t.Fatalf("sent %d notifications for a Koios-orphaned block, want 0", n)
	}
	if calls.Load() != 1 {
		t.Errorf("Koios polled %d times, want 1", calls.Load())
	}
	assertCountersUnchanged(t, i)
}

// Scenario 4: 3 confirmations + Koios on-chain sends exactly one notification
// with the right counts; replays of the same block do not send another.
func TestMintConfirmedNotifiesOnce(t *testing.T) {
	var calls atomic.Int32
	i, sink := newMintTestIndexer(t, func(_ context.Context, h string) (bool, uint64, error) {
		calls.Add(1)
		if h != mintTestHash {
			t.Errorf("verified hash %s, want %s", h, mintTestHash)
		}
		return true, mintTestSlot, nil
	})

	if !i.queueMint(dingoPending(), false) {
		t.Fatal("block not queued")
	}
	sendFollowers(t, i, 1, 2)
	if calls.Load() != 0 {
		t.Fatal("Koios asked before 3 confirmations")
	}
	sendFollowers(t, i, 3, 1)
	waitMints(t, i)

	if n := sink.count(); n != 1 {
		t.Fatalf("sent %d notifications, want 1", n)
	}
	got := sink.sent[0]
	if sink.hashes[0] != mintTestHash {
		t.Errorf("notified hash %s", sink.hashes[0])
	}
	if got.EpochBlocks != 6 || got.TotalBlocks != 101 {
		t.Errorf("EpochBlocks=%d TotalBlocks=%d, want 6/101", got.EpochBlocks, got.TotalBlocks)
	}
	if !got.HasNodeBlocks || got.NodeBlocks != 41 {
		t.Errorf("node blocks = %d (known %v), want 41", got.NodeBlocks, got.HasNodeBlocks)
	}
	if msg := formatMintMessage(got); !strings.Contains(msg, "Node: Dingo(41)\n") || !strings.Contains(msg, "Epoch Blocks: 6\nLifetime Blocks: 101") {
		t.Errorf("unexpected message:\n%s", msg)
	}

	// Replays: same block re-queued directly, via the live tail, and fenced.
	if i.queueMint(dingoPending(), false) {
		t.Error("confirmed block queued again")
	}
	atomic.StoreUint64(&i.replayFenceSlot, mintTestSlot+1000)
	sendBlock(t, i, mintTestSlot, mintTestBlock, mintTestHash, mintTestPool)
	atomic.StoreUint64(&i.replayFenceSlot, 0)
	sendBlock(t, i, mintTestSlot, mintTestBlock, mintTestHash, mintTestPool)
	sendFollowers(t, i, 1, 5)
	waitMints(t, i)

	if n := sink.count(); n != 1 {
		t.Fatalf("replay sent a second notification (%d total)", n)
	}
	if i.epochBlocks != 6 || i.totalBlocks != 101 || i.dingoBlocks != 41 {
		t.Errorf("replay moved counters: %d/%d/%d, want 6/101/41", i.epochBlocks, i.totalBlocks, i.dingoBlocks)
	}
}

// End-to-end through handleEvent: nothing is counted or sent at zero depth.
func TestMintHandleEventPendingThenConfirmed(t *testing.T) {
	i, sink := newMintTestIndexer(t, func(context.Context, string) (bool, uint64, error) {
		return true, mintTestSlot, nil
	})
	sendBlock(t, i, mintTestSlot, mintTestBlock, mintTestHash, mintTestPool)
	if sink.count() != 0 || i.totalBlocks != 100 || i.epochBlocks != 5 {
		t.Fatalf("counted or sent at zero depth: sent=%d total=%d epoch=%d", sink.count(), i.totalBlocks, i.epochBlocks)
	}
	sendFollowers(t, i, 1, 3)
	waitMints(t, i)
	if n := sink.count(); n != 1 {
		t.Fatalf("sent %d notifications, want 1", n)
	}
	if got := sink.sent[0]; got.EpochBlocks != 6 || got.TotalBlocks != 101 || got.TxCount != 7 || got.Interval != "first" {
		t.Errorf("unexpected notification %+v", got)
	}
}

// A block confirmed after the epoch rolled over counts toward its own epoch,
// not the new one.
func TestMintConfirmedAfterEpochRollover(t *testing.T) {
	gate := make(chan struct{})
	i, sink := newMintTestIndexer(t, func(ctx context.Context, _ string) (bool, uint64, error) {
		select {
		case <-gate:
		case <-ctx.Done():
		}
		return true, mintTestSlot, nil
	})
	sendBlock(t, i, mintTestSlot, mintTestBlock, mintTestHash, mintTestPool)
	sendFollowers(t, i, 1, 3)
	// Next epoch begins while Koios is being checked.
	next := GetEpochStartSlot(mintTestEpoch+1, MainnetNetworkMagic)
	sendBlock(t, i, next, mintTestBlock+4, otherHash(4), mintTestOther)
	close(gate)
	waitMints(t, i)

	if n := sink.count(); n != 1 {
		t.Fatalf("sent %d notifications, want 1", n)
	}
	if got := sink.sent[0]; got.EpochBlocks != 6 || got.TotalBlocks != 101 {
		t.Errorf("EpochBlocks=%d TotalBlocks=%d, want 6/101", got.EpochBlocks, got.TotalBlocks)
	}
	if i.epoch != mintTestEpoch+1 || i.epochBlocks != 0 {
		t.Errorf("new epoch %d has %d blocks, want %d with 0", i.epoch, i.epochBlocks, mintTestEpoch+1)
	}
}

// A full-mode reconnect rolls back to an intersect ~100 blocks earlier, which
// cancels a pending mint, then replays it inside the replay fence. The mint
// must be re-queued and confirmed, while fenced blocks this process never saw
// stay skipped.
func TestMintReconnectReplayRequeues(t *testing.T) {
	i, sink := newMintTestIndexer(t, func(context.Context, string) (bool, uint64, error) {
		return true, mintTestSlot, nil
	})
	sendBlock(t, i, mintTestSlot, mintTestBlock, mintTestHash, mintTestPool)
	sendFollowers(t, i, 1, 1)
	sendRollback(t, i, mintTestSlot-2000) // reconnect intersect
	atomic.StoreUint64(&i.replayFenceSlot, mintTestSlot+20)

	// A fenced pool block from before this process started: still skipped.
	sendBlock(t, i, mintTestSlot-1000, mintTestBlock-50, strings.Repeat("4", 64), mintTestPool)
	sendBlock(t, i, mintTestSlot, mintTestBlock, mintTestHash, mintTestPool)
	sendFollowers(t, i, 1, 3)
	waitMints(t, i)

	if n := sink.count(); n != 1 || sink.hashes[0] != mintTestHash {
		t.Fatalf("sent %d notifications (%v), want 1 for the replayed block", n, sink.hashes)
	}
	if i.totalBlocks != 101 {
		t.Errorf("totalBlocks = %d, want 101", i.totalBlocks)
	}
}

// Koios unreachable for every attempt: never posted. A shallow block is not
// counted; one 10+ blocks deep locally is counted but still not posted.
func TestMintUnverifiedFailsClosed(t *testing.T) {
	down := func(context.Context, string) (bool, uint64, error) { return false, 0, errors.New("koios down") }

	t.Run("shallow", func(t *testing.T) {
		i, sink := newMintTestIndexer(t, down)
		sendBlock(t, i, mintTestSlot, mintTestBlock, mintTestHash, mintTestPool)
		sendFollowers(t, i, 1, 3)
		waitMints(t, i)
		if sink.count() != 0 {
			t.Fatal("unverified block was posted")
		}
		assertCountersUnchanged(t, i)
	})

	t.Run("deep", func(t *testing.T) {
		i, sink := newMintTestIndexer(t, down)
		i.mintConfirmBlocks = mintUnverifiedCountBlocks
		sendBlock(t, i, mintTestSlot, mintTestBlock, mintTestHash, mintTestPool)
		sendFollowers(t, i, 1, mintUnverifiedCountBlocks)
		waitMints(t, i)
		if sink.count() != 0 {
			t.Fatal("unverified block was posted")
		}
		if i.totalBlocks != 101 || i.epochBlocks != 6 {
			t.Errorf("deep unverified block not counted: total=%d epoch=%d", i.totalBlocks, i.epochBlocks)
		}
		// A later replay must not post it either.
		sendBlock(t, i, mintTestSlot, mintTestBlock, mintTestHash, mintTestPool)
		sendFollowers(t, i, 1, mintUnverifiedCountBlocks)
		waitMints(t, i)
		if sink.count() != 0 {
			t.Fatal("unverified block posted on replay")
		}
	})
}

// Koios epoch-count resyncs leave out mints still pending confirmation.
func TestResyncEpochBlocksSkipsPending(t *testing.T) {
	i, _ := newMintTestIndexer(t, func(context.Context, string) (bool, uint64, error) { return false, 0, nil })
	i.queueMint(dingoPending(), false)
	n := i.resyncEpochBlocks([]koios.PoolBlockInfo{
		{BlockHash: koios.BlockHash(otherHash(1))},
		{BlockHash: koios.BlockHash(mintTestHash)},
	})
	if n != 1 || i.epochBlocks != 1 {
		t.Errorf("resync = %d (epochBlocks %d), want 1", n, i.epochBlocks)
	}
}

func TestKoiosVerifyBlockOnChain(t *testing.T) {
	var indexed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/blocks":
			if got := r.URL.Query().Get("hash"); got != "eq."+mintTestHash {
				t.Errorf("hash filter = %q", got)
			}
			if indexed.Load() {
				fmt.Fprintf(w, `[{"hash":%q,"abs_slot":%d}]`, mintTestHash, mintTestSlot)
				return
			}
			fmt.Fprint(w, `[]`)
		case "/tip":
			fmt.Fprintf(w, `[{"hash":"x","epoch_no":600,"abs_slot":%d}]`, mintTestSlot+80)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	verify := koiosVerifyBlockOnChain(srv.URL)

	onChain, tip, err := verify(context.Background(), mintTestHash)
	if err != nil || onChain || tip != mintTestSlot+80 {
		t.Errorf("absent: got %v, %d, %v; want false, %d, nil", onChain, tip, err, mintTestSlot+80)
	}
	indexed.Store(true)
	onChain, _, err = verify(context.Background(), mintTestHash)
	if err != nil || !onChain {
		t.Errorf("indexed: got %v, %v; want true, nil", onChain, err)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer bad.Close()
	if _, _, err := koiosVerifyBlockOnChain(bad.URL)(context.Background(), mintTestHash); err == nil {
		t.Error("want error on 429")
	}
}
