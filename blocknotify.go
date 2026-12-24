package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/babbage"
	"github.com/blinklabs-io/gouroboros/ledger/conway"
	koios "github.com/cardano-community/koios-go-client/v3"
)

// dingoProtoMinor is the header protocol minor version Dingo stamps on blocks
// it forges (e.g. 11.69). cardano-node (Haskell) uses a different minor.
const dingoProtoMinor = 69

// mintNotification holds everything shown in a minted-block notification.
type mintNotification struct {
	PoolName       string // omitted from the message when empty
	TxCount        uint64
	SizePercentage float64
	Interval       string
	EpochBlocks    int
	TotalBlocks    uint64
	// Script usage; HasBlock is false when the ledger block wasn't available.
	HasBlock  bool
	ScriptTxs int
	Steps     int64
	Mem       int64
	MaxSteps  int64 // 0 when the protocol limit is unknown
	MaxMem    int64
	// Forging node, from the header protocol version.
	HasProto   bool
	ProtoMinor uint64
	// Lifetime blocks forged by that node implementation; omitted when unknown.
	HasNodeBlocks bool
	NodeBlocks    uint64
	Links         []string // appended at the end, one per line
}

// formatMintMessage renders a minted-block notification for Telegram or X.
func formatMintMessage(n mintNotification) string {
	var b strings.Builder
	b.WriteString("Quack!(attention) \U0001F986\nduckBot notification!\n\n")
	if n.PoolName != "" {
		b.WriteString(n.PoolName + "\n")
	}
	b.WriteString("\U0001F4A5 New Block!\n")
	if n.HasProto {
		if n.HasNodeBlocks {
			fmt.Fprintf(&b, "Node: %s(%d)\n", nodeImplementation(n.ProtoMinor), n.NodeBlocks)
		} else {
			fmt.Fprintf(&b, "Node: %s\n", nodeImplementation(n.ProtoMinor))
		}
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "Tx Count: %d\nBlock Size: %.2f%%\nInterval: %s\n\n",
		n.TxCount, n.SizePercentage, n.Interval)

	if n.HasBlock {
		fmt.Fprintf(&b, "Scripts: %d/%d txs\n", n.ScriptTxs, n.TxCount)
		if n.ScriptTxs > 0 {
			if n.MaxSteps > 0 && n.MaxMem > 0 {
				fmt.Fprintf(&b, "Steps %.1f%% · Mem %.1f%%\n",
					float64(n.Steps)/float64(n.MaxSteps)*100,
					float64(n.Mem)/float64(n.MaxMem)*100)
			} else {
				fmt.Fprintf(&b, "Steps %.2f bn · Mem %.2f M\n",
					float64(n.Steps)/1e9, float64(n.Mem)/1e6)
			}
		}
		b.WriteString("\n")
	}

	fmt.Fprintf(&b, "Epoch Blocks: %d\nLifetime Blocks: %d",
		n.EpochBlocks, n.TotalBlocks)

	if len(n.Links) > 0 {
		b.WriteString("\n\n" + strings.Join(n.Links, "\n"))
	}
	return b.String()
}

// nodeImplementation names the node that forged a block from its header
// protocol minor version.
func nodeImplementation(protoMinor uint64) string {
	if protoMinor == dingoProtoMinor {
		return "Dingo"
	}
	return "Haskell"
}

// nodeBlockCount returns the lifetime blocks forged by the node implementation
// identified by protoMinor. Haskell is everything not forged by Dingo.
func nodeBlockCount(protoMinor, totalBlocks, dingoBlocks uint64) uint64 {
	if protoMinor == dingoProtoMinor {
		return dingoBlocks
	}
	if dingoBlocks > totalBlocks {
		return 0
	}
	return totalBlocks - dingoBlocks
}

// loadDingoBlocks seeds the lifetime Dingo block count from Koios. On success
// it enables per-node counts in mint notifications.
func (i *Indexer) loadDingoBlocks(parent context.Context, fetch func(context.Context) (uint64, error)) error {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	n, err := fetch(ctx)
	if err != nil {
		return err
	}
	i.nodeBlocksMu.Lock()
	i.dingoBlocks = n
	i.nodeBlocksKnown = true
	i.nodeBlocksMu.Unlock()
	return nil
}

// retryDingoBlocks keeps retrying loadDingoBlocks with exponential backoff
// (from initial, capped at max) until it succeeds or ctx is done, so one slow
// Koios call at startup does not disable node counts until the next restart.
// We see our own blocks before Koios indexes them, so a count fetched late
// cannot include a block the live tail has not handled yet.
func (i *Indexer) retryDingoBlocks(ctx context.Context, fetch func(context.Context) (uint64, error), initial, max time.Duration) {
	delay := initial
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if err := i.loadDingoBlocks(ctx, fetch); err != nil {
			log.Printf("warning: retry of pool Dingo block count failed: %s (next in %s)", err, min(delay*2, max))
			delay = min(delay*2, max)
			continue
		}
		i.nodeBlocksMu.Lock()
		n := i.dingoBlocks
		i.nodeBlocksMu.Unlock()
		log.Printf("pool Dingo block count loaded on retry: %d (node counts enabled)", n)
		return
	}
}

// countNodeBlock records a newly minted block with the given header protocol
// minor and returns the lifetime count for its node implementation. ok is
// false while the Dingo count has not been loaded from Koios yet.
func (i *Indexer) countNodeBlock(protoMinor uint64) (count uint64, ok bool) {
	i.nodeBlocksMu.Lock()
	defer i.nodeBlocksMu.Unlock()
	if !i.nodeBlocksKnown {
		return 0, false
	}
	if protoMinor == dingoProtoMinor {
		i.dingoBlocks++
	}
	return nodeBlockCount(protoMinor, i.totalBlocks, i.dingoBlocks), true
}

// fetchPoolBlockCountByProtoMinor returns how many blocks a pool has forged
// with the given header protocol minor version, using Koios' exact row count
// (Content-Range) so only one row is transferred.
func fetchPoolBlockCountByProtoMinor(ctx context.Context, baseURL, poolBech32 string, protoMinor uint64) (uint64, error) {
	u := fmt.Sprintf("%s/blocks?pool=eq.%s&proto_minor=eq.%d&select=block_height&limit=1",
		baseURL, url.QueryEscape(poolBech32), protoMinor)
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Prefer", "count=exact")
	resp, err := koiosHTTPClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("koios returned %d", resp.StatusCode)
	}
	cr := resp.Header.Get("Content-Range")
	slash := strings.LastIndex(cr, "/")
	if slash < 0 {
		return 0, fmt.Errorf("missing count in Content-Range %q", cr)
	}
	return strconv.ParseUint(cr[slash+1:], 10, 64)
}

// headerProtoMinor returns the protocol minor version from a Babbage/Conway header.
func headerProtoMinor(header ledger.BlockHeader) (minor uint64, ok bool) {
	switch h := header.(type) {
	case *conway.ConwayBlockHeader:
		return h.Body.ProtoVersion.Minor, true
	case *babbage.BabbageBlockHeader:
		return h.Body.ProtoVersion.Minor, true
	default:
		return 0, false
	}
}

// blockScriptUsage sums redeemer execution units across a block's
// transactions and counts the transactions that ran scripts.
func blockScriptUsage(block ledger.Block) (scriptTxs int, steps, mem int64) {
	for _, tx := range block.Transactions() {
		wits := tx.Witnesses()
		if wits == nil || wits.Redeemers() == nil {
			continue
		}
		hasRedeemer := false
		for _, rv := range wits.Redeemers().Iter() {
			hasRedeemer = true
			steps += rv.ExUnits.Steps
			mem += rv.ExUnits.Memory
		}
		if hasRedeemer {
			scriptTxs++
		}
	}
	return scriptTxs, steps, mem
}

// adastatBlockURL returns the AdaStat explorer link for a block hash.
func adastatBlockURL(networkMagic int, blockHash string) string {
	switch networkMagic {
	case PreprodNetworkMagic:
		return "https://preprod.adastat.net/blocks/" + blockHash
	case PreviewNetworkMagic:
		return "https://preview.adastat.net/blocks/" + blockHash
	default:
		return "https://adastat.net/blocks/" + blockHash
	}
}

// Minted-block confirmation. A block this pool forges reaches the live tail
// at zero depth and can still lose a same-slot (or same-height) battle a few
// seconds later. Each one is held as a pendingMint until it is
// defaultMintConfirmBlocks deep on the local chain AND Koios reports it
// on-chain. Only then do the counters move and the notification go out.
// Rollbacks or a competing block in the same slot cancel it first.
const (
	defaultMintConfirmBlocks  = 3                // local blocks on top before asking Koios
	defaultMintPollInterval   = 10 * time.Second // between Koios checks
	defaultMintPollAttempts   = 12               // ~2 minutes of Koios checks
	mintKoiosOrphanSlots      = 60               // Koios tip this far past the slot without our hash = orphaned
	mintUnverifiedCountBlocks = 10               // local depth at which an unverifiable block still counts (never posts)
	mintSeenRetainSlots       = 2 * 86400        // prune dedupe records older than this
	mintKoiosRequestTimeout   = 30 * time.Second
)

type mintStatus int

const (
	mintPending  mintStatus = iota // waiting for depth / Koios
	mintNotified                   // counted (and posted unless unverified)
	mintDropped                    // rolled back, replaced or absent on Koios
)

// pendingMint is a minted block waiting for confirmation. All block metadata
// for the notification is captured at arrival time in base.
type pendingMint struct {
	Slot        uint64
	BlockNumber uint64
	BlockHash   string
	BlockEpoch  int
	base        mintNotification // everything except the counters

	ctx       context.Context    // done when the mint is cancelled or finalized
	cancel    context.CancelFunc // closes ctx.Done(), aborting in-flight Koios checks
	done      bool               // finalized or cancelled; guarded by mintMu
	verifying bool               // verification goroutine started; guarded by mintMu
}

// mintRecord remembers what happened to a minted block hash in this process,
// so replays after a reconnect neither re-notify nor re-enqueue it.
type mintRecord struct {
	slot   uint64
	status mintStatus
}

// mintState is embedded in Indexer. mintMu also guards epoch, epochBlocks,
// totalBlocks and prevEpoch/prevEpochBlocks writes, since confirmation runs
// on its own goroutine. Lock order: mintMu before nodeBlocksMu.
type mintState struct {
	mintMu          sync.Mutex
	pendingMints    map[string]*pendingMint
	mintSeen        map[string]mintRecord
	mintTipBlockNo  uint64 // highest block number seen by the live tail
	prevEpoch       int    // epoch before the last rollover
	prevEpochBlocks int    // its block count, for mints confirmed after rollover
	mintWG          sync.WaitGroup

	// Test hooks; nil/zero means the production defaults.
	verifyBlockOnChain func(ctx context.Context, blockHash string) (onChain bool, koiosTipSlot uint64, err error)
	mintNotifySink     func(n mintNotification, blockHash string)
	mintConfirmBlocks  uint64
	mintPollInterval   time.Duration
	mintPollAttempts   int
}

func (i *Indexer) mintSettings() (confirmBlocks uint64, interval time.Duration, attempts int) {
	confirmBlocks, interval, attempts = i.mintConfirmBlocks, i.mintPollInterval, i.mintPollAttempts
	if confirmBlocks == 0 {
		confirmBlocks = defaultMintConfirmBlocks
	}
	if interval == 0 {
		interval = defaultMintPollInterval
	}
	if attempts == 0 {
		attempts = defaultMintPollAttempts
	}
	return
}

// queueMint records a newly arrived minted block as pending. It returns false
// (and does nothing) when the hash is already pending or already notified.
// fenced is true for blocks inside the replay fence: those are only queued
// when this process saw them before and they were rolled back without being
// notified (the reconnect rollback to the intersect point cancels them).
func (i *Indexer) queueMint(pm *pendingMint, fenced bool) bool {
	confirmBlocks, _, _ := i.mintSettings()
	i.mintMu.Lock()
	defer i.mintMu.Unlock()
	if i.pendingMints == nil {
		i.pendingMints = make(map[string]*pendingMint)
	}
	if i.mintSeen == nil {
		i.mintSeen = make(map[string]mintRecord)
	}
	rec, seen := i.mintSeen[pm.BlockHash]
	switch {
	case seen && rec.status == mintPending:
		return false
	case seen && rec.status == mintNotified:
		log.Printf("[MINTED-REPLAY] slot %d | hash %s already notified, skipping", pm.Slot, pm.BlockHash)
		return false
	case fenced && !seen:
		log.Printf("[MINTED-REPLAY] slot %d (fenced, skipping count/notify)", pm.Slot)
		return false
	}
	for h, r := range i.mintSeen {
		if r.status != mintPending && r.slot+mintSeenRetainSlots < pm.Slot {
			delete(i.mintSeen, h)
		}
	}
	pm.ctx, pm.cancel = context.WithCancel(context.Background())
	i.pendingMints[pm.BlockHash] = pm
	i.mintSeen[pm.BlockHash] = mintRecord{slot: pm.Slot, status: mintPending}
	log.Printf("[MINTED-PENDING] slot %d | hash %s | waiting for %d block confirmations + Koios verification",
		pm.Slot, pm.BlockHash, confirmBlocks)
	return true
}

// dropMintLocked cancels pm and records it as dropped. Caller holds mintMu.
func (i *Indexer) dropMintLocked(pm *pendingMint) {
	pm.done = true
	pm.cancel()
	delete(i.pendingMints, pm.BlockHash)
	i.mintSeen[pm.BlockHash] = mintRecord{slot: pm.Slot, status: mintDropped}
}

// cancelMintsAfterRollback cancels every pending mint above the rollback slot.
func (i *Indexer) cancelMintsAfterRollback(slot uint64) {
	i.mintMu.Lock()
	defer i.mintMu.Unlock()
	for _, pm := range i.pendingMints {
		if pm.Slot > slot {
			i.dropMintLocked(pm)
			log.Printf("[MINTED-ORPHANED] slot %d | hash %s rolled back (target slot %d) — notification suppressed",
				pm.Slot, pm.BlockHash, slot)
		}
	}
}

// observeChainBlock updates pending mints for a block the live tail received:
// a different block in the same slot or at the same height orphans the mint,
// and a mint that is now deep enough starts Koios verification.
func (i *Indexer) observeChainBlock(slot, blockNumber uint64, blockHash string) {
	confirmBlocks, _, _ := i.mintSettings()
	i.mintMu.Lock()
	defer i.mintMu.Unlock()
	// The live tail's current height; after a rollback the next block lowers it.
	i.mintTipBlockNo = blockNumber
	for _, pm := range i.pendingMints {
		if blockHash == pm.BlockHash {
			continue
		}
		if slot == pm.Slot || (blockNumber != 0 && blockNumber == pm.BlockNumber) {
			i.dropMintLocked(pm)
			log.Printf("[MINTED-ORPHANED] slot %d | hash %s replaced by %s at slot %d — notification suppressed",
				pm.Slot, pm.BlockHash, blockHash, slot)
			continue
		}
		if pm.verifying || slot <= pm.Slot || blockNumber <= pm.BlockNumber {
			continue
		}
		if blockNumber-pm.BlockNumber >= confirmBlocks {
			pm.verifying = true
			i.mintWG.Add(1)
			go i.verifyPendingMint(pm)
		}
	}
}

// verifyPendingMint polls Koios until the mint is confirmed on-chain, shown
// orphaned, cancelled by a rollback, or the attempts run out (fail closed:
// nothing is ever posted without Koios confirmation).
func (i *Indexer) verifyPendingMint(pm *pendingMint) {
	defer i.mintWG.Done()
	_, interval, attempts := i.mintSettings()
	verify := i.verifyBlockOnChain
	if verify == nil {
		verify = koiosVerifyBlockOnChain(koiosRESTBase(i.networkMagic))
	}
	for attempt := 1; attempt <= attempts; attempt++ {
		if pm.ctx.Err() != nil {
			return
		}
		reqCtx, reqCancel := context.WithTimeout(pm.ctx, mintKoiosRequestTimeout)
		onChain, tipSlot, err := verify(reqCtx, pm.BlockHash)
		reqCancel()
		if pm.ctx.Err() != nil {
			return
		}
		switch {
		case err != nil:
			log.Printf("[MINTED-PENDING] slot %d | hash %s | Koios check %d/%d failed: %v",
				pm.Slot, pm.BlockHash, attempt, attempts, err)
		case onChain:
			i.confirmMint(pm)
			return
		case tipSlot >= pm.Slot+mintKoiosOrphanSlots:
			i.mintMu.Lock()
			if !pm.done {
				i.dropMintLocked(pm)
				log.Printf("[MINTED-ORPHANED] slot %d | hash %s absent on Koios (koios tip slot %d) — notification suppressed",
					pm.Slot, pm.BlockHash, tipSlot)
			}
			i.mintMu.Unlock()
			return
		default:
			log.Printf("[MINTED-PENDING] slot %d | hash %s | Koios not caught up (tip slot %d), check %d/%d",
				pm.Slot, pm.BlockHash, tipSlot, attempt, attempts)
		}
		if attempt < attempts {
			t := time.NewTimer(interval)
			select {
			case <-pm.ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
	}
	i.unverifiedMint(pm)
}

// confirmMint finalizes a Koios-confirmed mint: counters move and the
// notification is sent, unless a rollback cancelled it meanwhile.
func (i *Indexer) confirmMint(pm *pendingMint) {
	i.mintMu.Lock()
	if pm.done {
		i.mintMu.Unlock()
		return
	}
	n := i.countMintLocked(pm)
	i.mintMu.Unlock()

	log.Printf("[MINTED-CONFIRMED] slot %d | hash %s | epoch %d | lifetime %d",
		pm.Slot, pm.BlockHash, n.EpochBlocks, n.TotalBlocks)
	if i.mintNotifySink != nil {
		i.mintNotifySink(n, pm.BlockHash)
	} else {
		i.sendMintNotifications(n, pm.BlockHash)
	}
}

// unverifiedMint handles a mint Koios never confirmed. It is never posted. If
// the local chain is mintUnverifiedCountBlocks deep on top of it with no
// rollback it is almost certainly on-chain, so the counters still include it
// (totalBlocks is only reseeded from Koios at startup); otherwise it is dropped.
func (i *Indexer) unverifiedMint(pm *pendingMint) {
	i.mintMu.Lock()
	defer i.mintMu.Unlock()
	if pm.done {
		return
	}
	depth := uint64(0)
	if i.mintTipBlockNo > pm.BlockNumber {
		depth = i.mintTipBlockNo - pm.BlockNumber
	}
	if depth >= mintUnverifiedCountBlocks {
		n := i.countMintLocked(pm)
		log.Printf("[MINTED-UNVERIFIED] slot %d | hash %s | Koios never confirmed it; %d blocks deep locally, counted (epoch %d, lifetime %d) but NOT posted",
			pm.Slot, pm.BlockHash, depth, n.EpochBlocks, n.TotalBlocks)
		return
	}
	i.dropMintLocked(pm)
	log.Printf("[MINTED-UNVERIFIED] slot %d | hash %s | Koios never confirmed it and only %d blocks deep locally — not counted, NOT posted",
		pm.Slot, pm.BlockHash, depth)
}

// countMintLocked marks pm notified, moves the counters and returns the
// filled-in notification. Caller holds mintMu.
func (i *Indexer) countMintLocked(pm *pendingMint) mintNotification {
	pm.done = true
	pm.cancel()
	delete(i.pendingMints, pm.BlockHash)
	i.mintSeen[pm.BlockHash] = mintRecord{slot: pm.Slot, status: mintNotified}

	n := pm.base
	i.totalBlocks++
	switch {
	case pm.BlockEpoch == i.epoch:
		i.epochBlocks++
		n.EpochBlocks = i.epochBlocks
	default:
		// The epoch rolled over while the mint was pending; it belongs to the
		// previous epoch and must not count toward the new one.
		i.prevEpochBlocks++
		n.EpochBlocks = i.prevEpochBlocks
	}
	n.TotalBlocks = i.totalBlocks
	if n.HasProto {
		n.NodeBlocks, n.HasNodeBlocks = i.countNodeBlock(n.ProtoMinor)
	}
	return n
}

// isMintPendingLocked reports whether blockHash is a mint still awaiting
// confirmation. Koios epoch-count resyncs exclude these so a later
// confirmation does not count them twice. Caller holds mintMu.
func (i *Indexer) isMintPendingLocked(blockHash string) bool {
	_, ok := i.pendingMints[blockHash]
	return ok
}

// resyncEpochBlocks sets epochBlocks from a Koios pool_blocks listing,
// leaving out mints still pending here: their confirmation will count them.
func (i *Indexer) resyncEpochBlocks(blocks []koios.PoolBlockInfo) int {
	i.mintMu.Lock()
	defer i.mintMu.Unlock()
	n := 0
	for _, b := range blocks {
		if !i.isMintPendingLocked(string(b.BlockHash)) {
			n++
		}
	}
	i.epochBlocks = n
	return n
}

// koiosVerifyBlockOnChain returns a verifier that asks Koios whether a block
// hash is on-chain and, when it is not, how far Koios has indexed.
func koiosVerifyBlockOnChain(baseURL string) func(context.Context, string) (bool, uint64, error) {
	return func(ctx context.Context, blockHash string) (bool, uint64, error) {
		var rows []struct {
			Hash    string `json:"hash"`
			AbsSlot uint64 `json:"abs_slot"`
		}
		if err := koiosGet(ctx, fmt.Sprintf("%s/blocks?hash=eq.%s&select=hash,abs_slot",
			baseURL, url.QueryEscape(blockHash)), &rows); err != nil {
			return false, 0, err
		}
		for _, r := range rows {
			if r.Hash == blockHash {
				return true, r.AbsSlot, nil
			}
		}
		var tip []struct {
			AbsSlot uint64 `json:"abs_slot"`
		}
		if err := koiosGet(ctx, baseURL+"/tip", &tip); err != nil {
			return false, 0, err
		}
		if len(tip) == 0 {
			return false, 0, fmt.Errorf("koios /tip returned no rows")
		}
		return false, tip[0].AbsSlot, nil
	}
}

// getMaxBlockExUnits returns the per-block execution unit limits for an epoch
// from Koios, cached per epoch. Returns zeros when unavailable.
func (i *Indexer) getMaxBlockExUnits(epoch int) (steps, mem int64) {
	if i.exUnitsEpoch == epoch && i.maxBlockSteps > 0 {
		return i.maxBlockSteps, i.maxBlockMem
	}
	if i.koios == nil {
		return 0, 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	e := koios.EpochNo(epoch)
	res, err := i.koios.GetEpochParams(ctx, &e, nil)
	if err != nil || res == nil || len(res.Data) == 0 {
		log.Printf("failed to fetch epoch %d params from Koios: %v", epoch, err)
		return 0, 0
	}
	i.exUnitsEpoch = epoch
	i.maxBlockSteps = int64(res.Data[0].MaxBlockExSteps)
	i.maxBlockMem = int64(res.Data[0].MaxBlockExMem)
	return i.maxBlockSteps, i.maxBlockMem
}
