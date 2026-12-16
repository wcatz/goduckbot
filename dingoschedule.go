// dingoschedule.go - leader schedule read from the block producer (Dingo)
//
// When leaderlog.dingoURL is set, duckBot no longer computes the leader
// schedule itself. It reads the schedule the forging Dingo node persisted,
// from Dingo's opt-in GET /leader/schedule endpoint on its metrics listener,
// so the posted schedule is exactly the one the node forges from.

package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// errDingoScheduleNotFound means Dingo answered but has no persisted schedule
// for the pool and epoch yet (it has not computed it, or no longer keeps it).
var errDingoScheduleNotFound = errors.New("dingo has no persisted schedule for this pool and epoch")

var dingoHTTPClient = &http.Client{Timeout: 15 * time.Second}

// dingoScheduleRecord is one entry of Dingo's GET /leader/schedule response:
// the leader schedule record Dingo persisted for one local pool.
type dingoScheduleRecord struct {
	Epoch          uint64   `json:"epoch"`
	PoolID         string   `json:"pool_id"`
	PoolStake      uint64   `json:"pool_stake"`
	TotalStake     uint64   `json:"total_stake"`
	EpochNonce     string   `json:"epoch_nonce"`
	EpochStartSlot uint64   `json:"epoch_start_slot"`
	EpochSlotCount uint64   `json:"epoch_slot_count"`
	LeaderSlots    []uint64 `json:"leader_slots"`
}

type dingoScheduleResponse struct {
	Schedules []dingoScheduleRecord `json:"schedules"`
}

// fetchDingoSchedule reads poolIDHex's persisted schedule for epoch from the
// Dingo endpoint at baseURL and converts it to a LeaderSchedule. It returns
// errDingoScheduleNotFound when Dingo has no schedule for that pool and epoch.
func fetchDingoSchedule(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	epoch int,
	poolIDHex string,
	slotToTime func(uint64) time.Time,
) (*LeaderSchedule, error) {
	if epoch < 0 {
		return nil, fmt.Errorf("invalid epoch %d", epoch)
	}
	u, err := url.Parse(strings.TrimRight(baseURL, "/") + "/leader/schedule")
	if err != nil {
		return nil, fmt.Errorf("parsing leaderlog.dingoURL: %w", err)
	}
	q := u.Query()
	q.Set("epoch", strconv.Itoa(epoch))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("querying dingo schedule: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("reading dingo schedule: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		// Dingo's "no schedule" 404 is JSON. A plain-text 404 is Go's mux:
		// the endpoint is not enabled (or this is not Dingo's metrics port).
		if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
			return nil, errDingoScheduleNotFound
		}
		return nil, fmt.Errorf("dingo schedule endpoint not found at %s (enable leaderScheduleEndpoint on the Dingo node)", u.Redacted())
	default:
		return nil, fmt.Errorf("dingo schedule: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed dingoScheduleResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decoding dingo schedule: %w", err)
	}
	for _, rec := range parsed.Schedules {
		if !strings.EqualFold(rec.PoolID, poolIDHex) {
			continue
		}
		return dingoRecordToSchedule(rec, epoch, slotToTime)
	}
	return nil, errDingoScheduleNotFound
}

// dingoRecordToSchedule validates a Dingo schedule record for epoch and
// converts it to duckBot's LeaderSchedule.
func dingoRecordToSchedule(rec dingoScheduleRecord, epoch int, slotToTime func(uint64) time.Time) (*LeaderSchedule, error) {
	if rec.Epoch != uint64(epoch) {
		return nil, fmt.Errorf("dingo schedule is for epoch %d, asked for %d", rec.Epoch, epoch)
	}
	nonce, err := hex.DecodeString(rec.EpochNonce)
	if err != nil || len(nonce) != 32 {
		return nil, fmt.Errorf("dingo schedule epoch %d: bad epoch nonce %q", epoch, rec.EpochNonce)
	}
	if rec.TotalStake == 0 {
		return nil, fmt.Errorf("dingo schedule epoch %d: total stake is zero", epoch)
	}
	if rec.EpochSlotCount == 0 {
		return nil, fmt.Errorf("dingo schedule epoch %d: epoch slot count is zero", epoch)
	}

	slots := slices.Clone(rec.LeaderSlots)
	slices.Sort(slots)
	slots = slices.Compact(slots)
	endSlot := rec.EpochStartSlot + rec.EpochSlotCount

	sigma := float64(rec.PoolStake) / float64(rec.TotalStake)
	schedule := &LeaderSchedule{
		Epoch:        epoch,
		EpochNonce:   hex.EncodeToString(nonce),
		PoolStake:    rec.PoolStake,
		TotalStake:   rec.TotalStake,
		Sigma:        sigma,
		IdealSlots:   float64(rec.EpochSlotCount) * ActiveSlotCoeff * sigma,
		CalculatedAt: time.Now().UTC(),
	}
	for n, slot := range slots {
		if slot < rec.EpochStartSlot || slot >= endSlot {
			return nil, fmt.Errorf("dingo schedule epoch %d: slot %d outside the epoch [%d, %d)",
				epoch, slot, rec.EpochStartSlot, endSlot)
		}
		schedule.AssignedSlots = append(schedule.AssignedSlots, LeaderSlot{
			No:          n + 1,
			Slot:        slot,
			SlotInEpoch: slot - rec.EpochStartSlot,
			At:          slotToTime(slot),
		})
	}
	return schedule, nil
}

// sameLeaderSchedule reports whether two schedules assign the same slots from
// the same nonce and stake.
func sameLeaderSchedule(a, b *LeaderSchedule) bool {
	if a == nil || b == nil {
		return false
	}
	if a.Epoch != b.Epoch || !strings.EqualFold(a.EpochNonce, b.EpochNonce) ||
		a.PoolStake != b.PoolStake || a.TotalStake != b.TotalStake ||
		len(a.AssignedSlots) != len(b.AssignedSlots) {
		return false
	}
	for n := range a.AssignedSlots {
		if a.AssignedSlots[n].Slot != b.AssignedSlots[n].Slot {
			return false
		}
	}
	return true
}

// dingoSchedule reads this pool's schedule for epoch from Dingo.
func (i *Indexer) dingoSchedule(ctx context.Context, epoch int) (*LeaderSchedule, error) {
	return fetchDingoSchedule(ctx, dingoHTTPClient, i.dingoScheduleURL, epoch, i.poolId, makeSlotToTime(i.networkMagic))
}

// verifyDingoSchedule compares the stored schedule for epoch with Dingo's.
// When they differ (a schedule stored before Dingo became the source, or one
// Dingo recomputed), it marks the epoch stale so checkLeaderlogTrigger fetches,
// stores and reposts Dingo's version.
func (i *Indexer) verifyDingoSchedule(epoch int) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	fromDingo, err := i.dingoSchedule(ctx, epoch)
	if err != nil {
		if !errors.Is(err, errDingoScheduleNotFound) {
			log.Printf("[leaderlog] epoch %d: dingo schedule check: %v", epoch, err)
		}
		return
	}
	stored, err := i.store.GetLeaderSchedule(ctx, epoch)
	if err != nil {
		// Only called for an epoch whose schedule is stored; a read error is
		// a DB problem, not a schedule change, so don't repost over it.
		log.Printf("[leaderlog] epoch %d: reading stored schedule for dingo check: %v", epoch, err)
		return
	}
	if sameLeaderSchedule(stored, fromDingo) {
		return
	}
	log.Printf("[leaderlog] epoch %d: stored schedule differs from dingo (%d slots) — reposting dingo's",
		epoch, len(fromDingo.AssignedSlots))

	i.leaderlogMu.Lock()
	defer i.leaderlogMu.Unlock()
	if i.scheduleStale == nil {
		i.scheduleStale = make(map[int]bool)
	}
	i.scheduleStale[epoch] = true
	delete(i.scheduleExists, epoch)
	delete(i.leaderlogFailed, epoch)
}
