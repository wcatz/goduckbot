package main

import (
	"context"
	"errors"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	koios "github.com/cardano-community/koios-go-client/v3"
	telebot "gopkg.in/tucnak/telebot.v2"
)

// Inline keyboard buttons for commands with subcommands
var (
	btnLeaderlogNext    = telebot.InlineButton{Unique: "ll_next", Text: "\U0001F4C5 Next Epoch"}
	btnLeaderlogCurrent = telebot.InlineButton{Unique: "ll_current", Text: "\U0001F4C6 Current Epoch"}
	btnNonceNext        = telebot.InlineButton{Unique: "nonce_next", Text: "\U0001F511 Next"}
	btnNonceCurrent     = telebot.InlineButton{Unique: "nonce_current", Text: "\U0001F512 Current"}
	btnDuckGif          = telebot.InlineButton{Unique: "duck_gif", Text: "\U0001F3AC GIF"}
	btnDuckImg          = telebot.InlineButton{Unique: "duck_img", Text: "\U0001F4F7 Image"}

	// Menu buttons
	btnMenuEpoch     = telebot.InlineButton{Unique: "menu_epoch", Text: "\U0001F4C5 Epoch"}
	btnMenuBlocks    = telebot.InlineButton{Unique: "menu_blocks", Text: "\U0001F4E6 Blocks"}
	btnMenuLeaderlog = telebot.InlineButton{Unique: "menu_ll", Text: "\U0001F4CB Leader"}
	btnMenuNonce     = telebot.InlineButton{Unique: "menu_nonce", Text: "\U0001F511 Nonce"}
	btnMenuStake     = telebot.InlineButton{Unique: "menu_stake", Text: "\U0001F4B0 Stake"}
	btnMenuPing      = telebot.InlineButton{Unique: "menu_ping", Text: "\U0001F3D3 Ping"}
	btnMenuNextBlock = telebot.InlineButton{Unique: "menu_next", Text: "\u23F3 Next Block"}
	btnMenuDuck      = telebot.InlineButton{Unique: "menu_duck", Text: "\U0001F986 Duck"}
	btnMenuVersion   = telebot.InlineButton{Unique: "menu_version", Text: "\u2139\uFE0F Version"}
)

// registerCommands registers all Telegram bot command handlers and sets the command menu.
func (i *Indexer) registerCommands() {
	i.bot.Handle("/help", i.cmdHelp)
	i.bot.Handle("/menu", i.cmdMenu)
	i.bot.Handle("/status", i.cmdStatus)
	i.bot.Handle("/tip", i.cmdTip)
	i.bot.Handle("/epoch", i.cmdEpoch)
	i.bot.Handle("/leaderlog", i.cmdLeaderlog)
	i.bot.Handle("/nonce", i.cmdNonce)
	i.bot.Handle("/validate", i.cmdValidate)
	i.bot.Handle("/stake", i.cmdStake)
	i.bot.Handle("/blocks", i.cmdBlocks)
	i.bot.Handle("/ping", i.cmdPing)
	i.bot.Handle("/duck", i.cmdDuck)
	i.bot.Handle("/nextblock", i.cmdNextBlock)
	i.bot.Handle("/version", i.cmdVersion)

	// Inline keyboard callback handlers
	i.bot.Handle(&btnLeaderlogNext, func(c *telebot.Callback) {
		i.bot.Respond(c, &telebot.CallbackResponse{})
		m := c.Message
		m.Payload = "next"
		m.Sender = c.Sender
		i.cmdLeaderlog(m)
	})
	i.bot.Handle(&btnLeaderlogCurrent, func(c *telebot.Callback) {
		i.bot.Respond(c, &telebot.CallbackResponse{})
		m := c.Message
		m.Payload = "current"
		m.Sender = c.Sender
		i.cmdLeaderlog(m)
	})
	i.bot.Handle(&btnNonceNext, func(c *telebot.Callback) {
		i.bot.Respond(c, &telebot.CallbackResponse{})
		m := c.Message
		m.Payload = "next"
		m.Sender = c.Sender
		i.cmdNonce(m)
	})
	i.bot.Handle(&btnNonceCurrent, func(c *telebot.Callback) {
		i.bot.Respond(c, &telebot.CallbackResponse{})
		m := c.Message
		m.Payload = "current"
		m.Sender = c.Sender
		i.cmdNonce(m)
	})
	i.bot.Handle(&btnDuckGif, func(c *telebot.Callback) {
		i.bot.Respond(c, &telebot.CallbackResponse{})
		m := c.Message
		m.Payload = "gif"
		m.Sender = c.Sender
		i.cmdDuck(m)
	})
	i.bot.Handle(&btnDuckImg, func(c *telebot.Callback) {
		i.bot.Respond(c, &telebot.CallbackResponse{})
		m := c.Message
		m.Payload = "img"
		m.Sender = c.Sender
		i.cmdDuck(m)
	})

	// Menu inline keyboard callbacks
	i.bot.Handle(&btnMenuEpoch, func(c *telebot.Callback) {
		i.bot.Respond(c, &telebot.CallbackResponse{Text: "\U0001F4C5 Loading epoch..."})
		m := c.Message
		m.Sender = c.Sender
		i.cmdEpoch(m)
	})
	i.bot.Handle(&btnMenuVersion, func(c *telebot.Callback) {
		i.bot.Respond(c, &telebot.CallbackResponse{Text: "\u2139\uFE0F Loading version..."})
		m := c.Message
		m.Sender = c.Sender
		i.cmdVersion(m)
	})
	i.bot.Handle(&btnMenuBlocks, func(c *telebot.Callback) {
		i.bot.Respond(c, &telebot.CallbackResponse{Text: "\U0001F4E6 Loading blocks..."})
		m := c.Message
		m.Sender = c.Sender
		i.cmdBlocks(m)
	})
	i.bot.Handle(&btnMenuLeaderlog, func(c *telebot.Callback) {
		i.bot.Respond(c, &telebot.CallbackResponse{Text: "\U0001F4CB Loading leaderlog..."})
		m := c.Message
		m.Sender = c.Sender
		i.cmdLeaderlog(m)
	})
	i.bot.Handle(&btnMenuNonce, func(c *telebot.Callback) {
		i.bot.Respond(c, &telebot.CallbackResponse{Text: "\U0001F511 Loading nonce..."})
		m := c.Message
		m.Sender = c.Sender
		i.cmdNonce(m)
	})
	i.bot.Handle(&btnMenuStake, func(c *telebot.Callback) {
		i.bot.Respond(c, &telebot.CallbackResponse{Text: "\U0001F4B0 Loading stake..."})
		m := c.Message
		m.Sender = c.Sender
		i.cmdStake(m)
	})
	i.bot.Handle(&btnMenuPing, func(c *telebot.Callback) {
		i.bot.Respond(c, &telebot.CallbackResponse{Text: "\U0001F3D3 Pinging node..."})
		m := c.Message
		m.Sender = c.Sender
		i.cmdPing(m)
	})
	i.bot.Handle(&btnMenuDuck, func(c *telebot.Callback) {
		i.bot.Respond(c, &telebot.CallbackResponse{Text: "\U0001F986 Pick a duck type!"})
		markup := &telebot.ReplyMarkup{
			InlineKeyboard: [][]telebot.InlineButton{
				{btnDuckGif, btnDuckImg},
			},
		}
		i.bot.Send(c.Message.Chat, "\U0001F986 Choose duck type:", markup)
	})
	i.bot.Handle(&btnMenuNextBlock, func(c *telebot.Callback) {
		i.bot.Respond(c, &telebot.CallbackResponse{Text: "\u23F3 Loading next block..."})
		m := c.Message
		m.Sender = c.Sender
		i.cmdNextBlock(m)
	})

	// Register command menu with Telegram so users see / autocomplete
	commands := []telebot.Command{
		{Text: "menu", Description: "Interactive command menu"},
		{Text: "help", Description: "Show available commands"},
		{Text: "status", Description: "DB sync status"},
		{Text: "tip", Description: "Current chain tip"},
		{Text: "epoch", Description: "Current epoch info"},
		{Text: "leaderlog", Description: "Leader schedule (next/current/epoch)"},
		{Text: "nextblock", Description: "Next scheduled block"},
		{Text: "nonce", Description: "Epoch nonce (next/current)"},
		{Text: "validate", Description: "Check block hash on-chain"},
		{Text: "stake", Description: "Pool & network stake"},
		{Text: "blocks", Description: "Pool block count"},
		{Text: "ping", Description: "Node connectivity check"},
		{Text: "duck", Description: "Random duck (gif|img)"},
		{Text: "version", Description: "Bot version info"},
	}

	// Set default scope (private chats)
	if err := i.bot.SetCommands(commands); err != nil {
		log.Printf("Failed to set default command menu: %v", err)
	}

	// Set group chat scope — only show /menu so users tap it instead of
	// typing /command@botname. All other commands accessible via inline keyboard.
	groupCmds := []telebot.Command{
		{Text: "menu", Description: "Interactive command menu"},
	}
	groupCmdsJSON, _ := json.Marshal(groupCmds)
	scopeJSON, _ := json.Marshal(map[string]string{"type": "all_group_chats"})
	_, err := i.bot.Raw("setMyCommands", map[string]string{
		"commands": string(groupCmdsJSON),
		"scope":    string(scopeJSON),
	})
	if err != nil {
		log.Printf("Failed to set group command menu: %v", err)
	}

	log.Println("Bot commands registered")
}

// isAllowed checks if the sender is an admin user (has access to all commands).
func (i *Indexer) isAllowed(m *telebot.Message) bool {
	if m.Sender == nil {
		return false
	}
	_, ok := i.allowedUsers[int64(m.Sender.ID)]
	return ok
}

// isGroupAllowed checks if the message came from an allowed group or an admin user.
// Used for safe, non-sensitive commands that any group member can use.
func (i *Indexer) isGroupAllowed(m *telebot.Message) bool {
	if i.isAllowed(m) {
		return true
	}
	if m.Chat == nil {
		return false
	}
	_, ok := i.allowedGroups[m.Chat.ID]
	return ok
}

func (i *Indexer) requireNodeQuery(m *telebot.Message) bool {
	if i.nodeQuery == nil {
		i.bot.Send(m.Chat, "Node query not configured")
		return false
	}
	return true
}

func (i *Indexer) requireSynced(m *telebot.Message) bool {
	if !i.isSynced() {
		i.bot.Send(m.Chat, "\u23F3 Historical sync in progress. Commands available after sync completes.")
		return false
	}
	return true
}

func (i *Indexer) cmdHelp(m *telebot.Message) {
	if !i.isGroupAllowed(m) {
		return
	}
	msg := "\U0001F986 duckBot Commands\n\n" +
		"`/help` \u2014 Show this help message\n" +
		"`/status` \u2014 DB sync status\n" +
		"`/tip` \u2014 Current chain tip\n" +
		"`/epoch` \u2014 Current epoch info\n" +
		"`/leaderlog` \\[next|current|epoch] \u2014 Leader schedule\n" +
		"`/nextblock` \u2014 Next scheduled block slot & time\n" +
		"`/nonce` \\[next|current] \u2014 Epoch nonce\n" +
		"`/validate` <hash> \u2014 Check block on-chain\n" +
		"`/stake` \u2014 Pool & network stake\n" +
		"`/blocks` \\[epoch] \u2014 Pool block count\n" +
		"`/ping` \u2014 Node connectivity check\n" +
		"`/duck` \\[gif|img] \u2014 Random duck pic\n" +
		"`/version` \u2014 Bot version info"
	i.bot.Send(m.Chat, msg, telebot.ModeMarkdown)
}

func (i *Indexer) cmdMenu(m *telebot.Message) {
	if !i.isGroupAllowed(m) {
		return
	}
	markup := &telebot.ReplyMarkup{
		InlineKeyboard: [][]telebot.InlineButton{
			{btnMenuDuck, btnMenuNextBlock, btnMenuEpoch},
			{btnMenuBlocks, btnMenuLeaderlog, btnMenuNonce},
			{btnMenuStake, btnMenuPing, btnMenuVersion},
		},
	}
	i.bot.Send(m.Chat, "\U0001F986 duckBot Menu", markup)
}

func (i *Indexer) cmdStatus(m *telebot.Message) {
	if !i.isGroupAllowed(m) {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	lastSlot, err := i.store.GetLastSyncedSlot(ctx)
	if err != nil {
		i.bot.Send(m.Chat, fmt.Sprintf("Error: %v", err))
		return
	}

	msg := fmt.Sprintf("\U0001F4CA Sync Status\n\n"+
		"Last synced slot: %d\n"+
		"Epoch: %d\n"+
		"Mode: %s\n",
		lastSlot, i.epoch, i.mode)

	if i.nodeQuery == nil {
		i.bot.Send(m.Chat, msg)
		return
	}

	tipSlot, _, tipEpoch, tipErr := i.nodeQuery.QueryTip(ctx)
	if tipErr == nil {
		distance := int64(tipSlot) - int64(lastSlot)
		syncPct := 0.0
		if tipSlot > 0 {
			syncPct = float64(lastSlot) / float64(tipSlot) * 100
		}
		msg += fmt.Sprintf("\nChain tip: slot %d (epoch %d)\n"+
			"Distance: %d slots\n"+
			"Synced: %.2f%%\n",
			tipSlot, tipEpoch, distance, syncPct)
	} else {
		msg += fmt.Sprintf("\nNode tip unavailable: %v", tipErr)
	}

	i.bot.Send(m.Chat, msg)
}

func (i *Indexer) cmdTip(m *telebot.Message) {
	if !i.isGroupAllowed(m) || !i.requireNodeQuery(m) {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	slot, blockHash, epoch, err := i.nodeQuery.QueryTip(ctx)
	if err != nil {
		i.bot.Send(m.Chat, fmt.Sprintf("Error querying tip: %v", err))
		return
	}

	progress := i.getEpochProgress(slot)
	hashDisplay := blockHash
	if len(hashDisplay) > 16 {
		hashDisplay = blockHash[:16] + "..."
	}

	msg := fmt.Sprintf("\U0001F517 Chain Tip\n\n"+
		"Slot: %d\n"+
		"Block: %s\n"+
		"Epoch: %d (%.1f%%)\n",
		slot, hashDisplay, epoch, progress)

	i.bot.Send(m.Chat, msg)
}

func (i *Indexer) cmdEpoch(m *telebot.Message) {
	if !i.isGroupAllowed(m) || !i.requireNodeQuery(m) {
		return
	}

	epoch := i.getCurrentEpoch()
	epochStart := GetEpochStartSlot(epoch, i.networkMagic)
	epochLen := GetEpochLength(i.networkMagic)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var slotsIntoEpoch uint64
	tipSlot, blockHash, _, tipErr := i.nodeQuery.QueryTip(ctx)
	if tipErr == nil && tipSlot >= epochStart {
		slotsIntoEpoch = tipSlot - epochStart
	}
	if slotsIntoEpoch > epochLen {
		slotsIntoEpoch = epochLen
	}

	slotsRemaining := epochLen - slotsIntoEpoch
	progress := float64(slotsIntoEpoch) / float64(epochLen) * 100
	timeRemaining := time.Duration(slotsRemaining) * time.Second
	days := int(timeRemaining.Hours()) / 24
	hours := int(timeRemaining.Hours()) % 24
	minutes := int(timeRemaining.Minutes()) % 60

	msg := fmt.Sprintf("\U0001F4C5 Epoch %d\n\n", epoch)
	if tipErr == nil {
		hashDisplay := blockHash
		if len(hashDisplay) > 16 {
			hashDisplay = blockHash[:16] + "..."
		}
		msg += fmt.Sprintf("Tip: slot %d\nBlock: %s\n\n", tipSlot, hashDisplay)
	}
	msg += fmt.Sprintf("Progress: %.1f%%\n"+
		"Slots: %d / %d\n"+
		"Remaining: %dd %dh %dm\n",
		progress, slotsIntoEpoch, epochLen, days, hours, minutes)

	if progress >= 60 {
		msg += "\n\u2705 Past stability window (60%)"
	}

	i.bot.Send(m.Chat, msg)
}


func (i *Indexer) cmdLeaderlog(m *telebot.Message) {
	if !i.isAllowed(m) {
		return
	}

	if !i.leaderlogEnabled || i.vrfKey == nil {
		i.bot.Send(m.Chat, "Leaderlog not enabled (no VRF key configured)")
		return
	}

	args := strings.TrimSpace(m.Payload)

	// No args: show inline keyboard
	if args == "" {
		markup := &telebot.ReplyMarkup{
			InlineKeyboard: [][]telebot.InlineButton{
				{btnLeaderlogNext, btnLeaderlogCurrent},
			},
		}
		i.bot.Send(m.Chat, "\U0001F4CB Leader Schedule — choose epoch:", markup)
		return
	}

	// Parse argument: "next", "current", or epoch number
	var targetEpoch int
	switch {
	case args == "next":
		targetEpoch = i.getCurrentEpoch() + 1
	case args == "current":
		targetEpoch = i.getCurrentEpoch()
	default:
		parsed, err := strconv.Atoi(args)
		if err != nil {
			i.bot.Send(m.Chat, "Usage: `/leaderlog` \\[next|current|<epoch>]", telebot.ModeMarkdown)
			return
		}
		targetEpoch = parsed
	}

	i.computeAndReplyLeaderlog(m.Chat, targetEpoch)
}

// computeAndReplyLeaderlog checks the DB for an existing schedule, computes one
// if missing, stores it, and sends the result to the given Telegram chat.
func (i *Indexer) computeAndReplyLeaderlog(chat *telebot.Chat, targetEpoch int) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	if i.dingoScheduleURL != "" {
		i.replyLeaderlogFromDingo(ctx, chat, targetEpoch)
		return
	}

	// Check DB first — only return the cached schedule when the stored nonce is
	// verified to match the current epoch nonce. If we cannot fetch the nonce
	// (error or nil) we cannot confirm freshness, so fall through and recompute.
	stored, err := i.store.GetLeaderSchedule(ctx, targetEpoch)
	if err == nil && stored != nil {
		currentNonce, nonceErr := i.store.GetFinalNonce(ctx, targetEpoch)
		if nonceErr == nil && currentNonce != nil {
			if hex.EncodeToString(currentNonce) == stored.EpochNonce {
				// Nonce match alone isn't enough (#132): a schedule can be stored
				// with wrong stake (e.g. the #131 Koios-fallback bug substituting a
				// neighboring epoch's stake) while still carrying the correct nonce.
				// Re-verify against a fresh stake lookup before serving the cache.
				// If the lookup itself fails, serve the cache anyway — a transient
				// Koios error shouldn't force a 15-minute VRF recompute for an
				// otherwise nonce-verified schedule.
				poolStake, totalStake, stakeErr := i.queryStakeForLeaderlog(ctx, targetEpoch)
				if stakeErr != nil {
					log.Printf("[leaderlog] epoch %d: stake re-verification failed (%v), serving cached schedule",
						targetEpoch, stakeErr)
					msg := FormatScheduleForTelegram(stored, i.poolName, i.leaderlogTZ, i.leaderlogTimeFormat)
					i.bot.Send(chat, msg)
					return
				}
				if poolStake == stored.PoolStake && totalStake == stored.TotalStake {
					msg := FormatScheduleForTelegram(stored, i.poolName, i.leaderlogTZ, i.leaderlogTimeFormat)
					i.bot.Send(chat, msg)
					return
				}
				log.Printf("[leaderlog] epoch %d: stored stake (pool=%d total=%d) stale vs fresh (pool=%d total=%d) — recomputing",
					targetEpoch, stored.PoolStake, stored.TotalStake, poolStake, totalStake)
			} else {
				storedTrunc := stored.EpochNonce
				if len(storedTrunc) > 16 {
					storedTrunc = storedTrunc[:16]
				}
				curTrunc := hex.EncodeToString(currentNonce)
				if len(curTrunc) > 16 {
					curTrunc = curTrunc[:16]
				}
				log.Printf("[leaderlog] epoch %d: stored nonce %s… stale (current %s…) — recomputing",
					targetEpoch, storedTrunc, curTrunc)
			}
		}
	}

	// Calculate live — send progress message
	sent, sendErr := i.bot.Send(chat, fmt.Sprintf("\u23F3 Calculating leader schedule for epoch %d...", targetEpoch))
	reply := func(text string) {
		if sendErr == nil {
			i.bot.Edit(sent, text)
		} else {
			i.bot.Send(chat, text)
		}
	}

	epochNonce, err := i.nonceTracker.GetNonceForEpoch(targetEpoch)
	if err != nil {
		reply(fmt.Sprintf("Failed to get nonce for epoch %d: %v", targetEpoch, err))
		return
	}

	poolStake, totalStake, stakeErr := i.queryStakeForLeaderlog(ctx, targetEpoch)
	if stakeErr != nil {
		reply(fmt.Sprintf("Failed to get stake for epoch %d: %v", targetEpoch, stakeErr))
		return
	}

	epochLength := GetEpochLength(i.networkMagic)
	epochStartSlot := GetEpochStartSlot(targetEpoch, i.networkMagic)
	slotToTimeFn := makeSlotToTime(i.networkMagic)

	schedule, err := CalculateLeaderSchedule(
		targetEpoch, epochNonce, i.vrfKey,
		poolStake, totalStake,
		epochLength, epochStartSlot, slotToTimeFn,
	)
	if err != nil {
		reply(fmt.Sprintf("Failed to calculate schedule: %v", err))
		return
	}

	if storeErr := i.store.InsertLeaderSchedule(ctx, schedule); storeErr != nil {
		log.Printf("Failed to store schedule for epoch %d: %v", targetEpoch, storeErr)
	}

	msg := FormatScheduleForTelegram(schedule, i.poolName, i.leaderlogTZ, i.leaderlogTimeFormat)
	reply(msg)
}

// replyLeaderlogFromDingo answers /leaderlog with the schedule Dingo persisted
// for targetEpoch, storing it. When Dingo has none (not computed yet, or an
// epoch it no longer keeps), it falls back to the stored copy.
func (i *Indexer) replyLeaderlogFromDingo(ctx context.Context, chat *telebot.Chat, targetEpoch int) {
	schedule, err := i.dingoSchedule(ctx, targetEpoch)
	if err == nil {
		if storeErr := i.store.InsertLeaderSchedule(ctx, schedule); storeErr != nil {
			log.Printf("Failed to store schedule for epoch %d: %v", targetEpoch, storeErr)
		}
		i.bot.Send(chat, FormatScheduleForTelegram(schedule, i.poolName, i.leaderlogTZ, i.leaderlogTimeFormat))
		return
	}
	if !errors.Is(err, errDingoScheduleNotFound) {
		log.Printf("[leaderlog] epoch %d: dingo schedule: %v", targetEpoch, err)
	}
	if stored, storedErr := i.store.GetLeaderSchedule(ctx, targetEpoch); storedErr == nil && stored != nil {
		i.bot.Send(chat, FormatScheduleForTelegram(stored, i.poolName, i.leaderlogTZ, i.leaderlogTimeFormat))
		return
	}
	if errors.Is(err, errDingoScheduleNotFound) {
		i.bot.Send(chat, fmt.Sprintf("Dingo has no leader schedule for epoch %d yet.", targetEpoch))
		return
	}
	i.bot.Send(chat, fmt.Sprintf("Failed to read the leader schedule for epoch %d from Dingo.", targetEpoch))
}

func (i *Indexer) cmdNonce(m *telebot.Message) {
	if !i.isGroupAllowed(m) {
		return
	}

	if i.nonceTracker == nil {
		i.bot.Send(m.Chat, "Nonce tracking not enabled")
		return
	}

	args := strings.TrimSpace(m.Payload)

	// No args: show inline keyboard
	if args == "" {
		markup := &telebot.ReplyMarkup{
			InlineKeyboard: [][]telebot.InlineButton{
				{btnNonceCurrent, btnNonceNext},
			},
		}
		i.bot.Send(m.Chat, "\U0001F511 Epoch Nonce — choose:", markup)
		return
	}

	epoch := i.getCurrentEpoch()
	label := "current"
	if args == "next" {
		epoch = epoch + 1
		label = "next"
	}

	nonce, err := i.nonceTracker.GetNonceForEpoch(epoch)
	if err != nil {
		i.bot.Send(m.Chat, fmt.Sprintf("Error getting %s epoch nonce: %v", label, err))
		return
	}

	msg := fmt.Sprintf("\U0001F511 Epoch Nonce (%s)\n\n"+
		"Epoch: %d\n"+
		"Nonce: %s\n",
		label, epoch, hex.EncodeToString(nonce))

	i.bot.Send(m.Chat, msg)
}

func (i *Indexer) cmdValidate(m *telebot.Message) {
	if !i.isAllowed(m) {
		return
	}
	if !i.requireSynced(m) {
		return
	}

	hash := strings.TrimSpace(m.Payload)
	if hash == "" {
		i.bot.Send(m.Chat, "Usage: `/validate` <block\\_hash>", telebot.ModeMarkdown)
		return
	}

	if len(hash) < 8 {
		i.bot.Send(m.Chat, "Hash prefix must be at least 8 characters")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	records, err := i.store.GetBlockByHash(ctx, hash)
	if err != nil {
		i.bot.Send(m.Chat, fmt.Sprintf("Error: %v", err))
		return
	}

	if len(records) == 0 {
		display := hash
		if len(display) > 16 {
			display = hash[:16]
		}
		i.bot.Send(m.Chat, fmt.Sprintf("Block %s... not found in local DB\n(may be from another pool or not yet synced)", display))
		return
	}

	suffix := ""
	if len(records) != 1 {
		suffix = "es"
	}
	msg := fmt.Sprintf("\u2705 Block Found (%d match%s)\n\n", len(records), suffix)
	for _, r := range records {
		msg += fmt.Sprintf("Slot: %d\nEpoch: %d\nHash: %s\n\n", r.Slot, r.Epoch, r.BlockHash)
	}

	i.bot.Send(m.Chat, msg)
}

func (i *Indexer) cmdStake(m *telebot.Message) {
	if !i.isAllowed(m) {
		return
	}

	var poolStake, totalStake uint64
	source := "NtC"

	// Try NtC first with 2min timeout (fresh context so Koios fallback isn't starved)
	if i.nodeQuery != nil {
		ntcCtx, ntcCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		snapshots, err := i.nodeQuery.QueryPoolStakeSnapshots(ntcCtx, i.bech32PoolId)
		ntcCancel()
		if err != nil {
			log.Printf("/stake NtC query failed: %v", err)
		} else {
			poolStake = snapshots.PoolStakeMark
			totalStake = snapshots.TotalStakeMark
		}
	}

	// Koios fallback (fresh context so NtC timeout doesn't starve it)
	if poolStake == 0 && i.koios != nil {
		source = "Koios"
		koiosCtx, koiosCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer koiosCancel()
		currentEpoch := i.getCurrentEpoch()
		for _, tryEpoch := range []int{currentEpoch, currentEpoch - 1, currentEpoch - 2} {
			epochNo := koios.EpochNo(tryEpoch)
			poolHist, histErr := i.koios.GetPoolHistory(koiosCtx, koios.PoolID(i.bech32PoolId), &epochNo, nil)
			if histErr != nil || len(poolHist.Data) == 0 {
				continue
			}
			poolStake = uint64(poolHist.Data[0].ActiveStake.IntPart())
			epochInfo, infoErr := i.koios.GetEpochInfo(koiosCtx, &epochNo, nil)
			if infoErr != nil || len(epochInfo.Data) == 0 {
				poolStake = 0
				continue
			}
			totalStake = uint64(epochInfo.Data[0].ActiveStake.IntPart())
			break
		}
	}

	if poolStake == 0 || totalStake == 0 {
		i.bot.Send(m.Chat, "Failed to get stake data from NtC and Koios")
		return
	}

	sigma := float64(poolStake) / float64(totalStake)

	msg := fmt.Sprintf("\U0001F4B0 Stake Info (%s)\n\n"+
		"Pool: %s\u20B3\n"+
		"Network: %s\u20B3\n"+
		"Sigma: %.10f\n",
		source, formatNumber(int64(poolStake)), formatNumber(int64(totalStake)), sigma)

	i.bot.Send(m.Chat, msg)
}

func (i *Indexer) cmdBlocks(m *telebot.Message) {
	if !i.isGroupAllowed(m) {
		return
	}

	args := strings.TrimSpace(m.Payload)
	epoch := i.getCurrentEpoch()
	if args != "" {
		parsed, err := strconv.Atoi(args)
		if err != nil {
			i.bot.Send(m.Chat, "Usage: `/blocks` \\[epoch\\_number]", telebot.ModeMarkdown)
			return
		}
		epoch = parsed
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Get forged slots for this epoch
	forgedSlots, _ := i.store.GetForgedSlots(ctx, epoch)
	forgedSet := make(map[uint64]bool, len(forgedSlots))
	for _, s := range forgedSlots {
		forgedSet[s] = true
	}

	// Try stored leader schedule for assigned slot count
	schedule, err := i.store.GetLeaderSchedule(ctx, epoch)
	if err == nil && schedule != nil {
		forgedCount := 0
		for _, slot := range schedule.AssignedSlots {
			if forgedSet[slot.Slot] {
				forgedCount++
			}
		}

		msg := fmt.Sprintf("\U0001F4E6 Blocks \u2014 Epoch %d\n\n"+
			"Assigned: %d slots\n"+
			"Forged: %d / %d\n"+
			"Expected: %.2f\n\n",
			epoch, len(schedule.AssignedSlots), forgedCount, len(schedule.AssignedSlots), schedule.IdealSlots)

		loc := time.UTC
		if i.leaderlogTZ != "" {
			if l, err := time.LoadLocation(i.leaderlogTZ); err == nil {
				loc = l
			}
		}
		timeFmt := "01/02 03:04 PM"
		if i.leaderlogTimeFormat == "24h" {
			timeFmt = "01/02 15:04"
		}

		for _, slot := range schedule.AssignedSlots {
			check := "\u2B1C"
			if forgedSet[slot.Slot] {
				check = "\u2705"
			}
			localTime := slot.At.In(loc)
			msg += fmt.Sprintf("%s %s  Slot %d\n", check, localTime.Format(timeFmt), slot.SlotInEpoch)
		}

		i.bot.Send(m.Chat, msg)
		return
	}

	// Current epoch: use in-memory counter
	if epoch == i.getCurrentEpoch() {
		msg := fmt.Sprintf("\U0001F4E6 Blocks \u2014 Epoch %d\n\n"+
			"Minted this epoch: %d\n",
			epoch, i.epochBlocks)
		i.bot.Send(m.Chat, msg)
		return
	}

	i.bot.Send(m.Chat, fmt.Sprintf("No data for epoch %d", epoch))
}

func (i *Indexer) cmdPing(m *telebot.Message) {
	if !i.isGroupAllowed(m) || !i.requireNodeQuery(m) {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	start := time.Now()
	slot, _, epoch, err := i.nodeQuery.QueryTip(ctx)
	elapsed := time.Since(start)

	if err != nil {
		i.bot.Send(m.Chat, fmt.Sprintf("\u274C Node unreachable: %v", err))
		return
	}

	msg := fmt.Sprintf("\U0001F3D3 Pong!\n\n"+
		"Node: %dms\n"+
		"Tip: slot %d (epoch %d)\n",
		elapsed.Milliseconds(), slot, epoch)

	if len(i.nodeAddresses) > 0 {
		msg += fmt.Sprintf("Node: %s\n", i.nodeAddresses[0])
	}

	i.bot.Send(m.Chat, msg)
}

func (i *Indexer) cmdDuck(m *telebot.Message) {
	if !i.isGroupAllowed(m) {
		return
	}

	// /duck gif → force GIF, /duck img → force image, /duck → use config default
	var mediaURL string
	var isGif bool
	var err error
	arg := strings.ToLower(strings.TrimSpace(m.Payload))
	switch arg {
	case "gif":
		mediaURL, isGif, err = i.fetchDuckByType("gif")
	case "img", "image":
		mediaURL, isGif, err = i.fetchDuckByType("jpg")
	default:
		mediaURL, isGif, err = i.getDuckMedia()
	}

	if err != nil {
		i.bot.Send(m.Chat, fmt.Sprintf("Failed to fetch duck: %v", err))
		return
	}

	markup := &telebot.ReplyMarkup{
		InlineKeyboard: [][]telebot.InlineButton{
			{btnDuckGif, btnDuckImg},
		},
	}

	if isGif {
		animation := &telebot.Animation{File: telebot.FromURL(mediaURL)}
		if _, err := i.bot.Send(m.Chat, animation, markup); err != nil {
			log.Printf("failed to send duck GIF: %v", err)
			i.bot.Send(m.Chat, mediaURL)
		}
	} else {
		photo := &telebot.Photo{File: telebot.FromURL(mediaURL)}
		if _, err := i.bot.Send(m.Chat, photo, markup); err != nil {
			log.Printf("failed to send duck photo: %v", err)
			i.bot.Send(m.Chat, mediaURL)
		}
	}
}

func (i *Indexer) cmdNextBlock(m *telebot.Message) {
	if !i.isAllowed(m) {
		return
	}

	if !i.leaderlogEnabled || i.vrfKey == nil {
		i.bot.Send(m.Chat, "Leaderlog not enabled")
		return
	}

	currentEpoch := i.getCurrentEpoch()

	// Try DB first with short timeout
	ctxShort, cancelShort := context.WithTimeout(context.Background(), 10*time.Second)
	schedule, err := i.store.GetLeaderSchedule(ctxShort, currentEpoch)
	cancelShort()

	// Dingo mode: a missing schedule comes from Dingo, never a local compute.
	if (err != nil || schedule == nil) && i.dingoScheduleURL != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		fromDingo, dErr := i.dingoSchedule(ctx, currentEpoch)
		if dErr != nil {
			cancel()
			log.Printf("[nextblock] epoch %d: dingo schedule: %v", currentEpoch, dErr)
			i.bot.Send(m.Chat, fmt.Sprintf("No leader schedule from Dingo for epoch %d yet.", currentEpoch))
			return
		}
		if storeErr := i.store.InsertLeaderSchedule(ctx, fromDingo); storeErr != nil {
			log.Printf("Failed to store schedule from /nextblock: %v", storeErr)
		}
		cancel()
		schedule, err = fromDingo, nil
	}

	// If no schedule, auto-compute it
	if err != nil || schedule == nil {
		sent, sendErr := i.bot.Send(m.Chat, "\U0001F986 Schedule not in database. Running leaderlog... standby quack")
		reply := func(text string) {
			if sendErr == nil {
				i.bot.Edit(sent, text)
			} else {
				i.bot.Send(m.Chat, text)
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()

		epochNonce, nonceErr := i.nonceTracker.GetNonceForEpoch(currentEpoch)
		if nonceErr != nil {
			reply(fmt.Sprintf("Failed to get nonce for epoch %d: %v", currentEpoch, nonceErr))
			return
		}

		poolStake, totalStake, stakeErr := i.queryStakeForLeaderlog(ctx, currentEpoch)
		if stakeErr != nil {
			reply(fmt.Sprintf("No stake data available: %v", stakeErr))
			return
		}

		epochLength := GetEpochLength(i.networkMagic)
		epochStartSlot := GetEpochStartSlot(currentEpoch, i.networkMagic)
		slotToTimeFn := makeSlotToTime(i.networkMagic)

		computed, calcErr := CalculateLeaderSchedule(
			currentEpoch, epochNonce, i.vrfKey,
			poolStake, totalStake,
			epochLength, epochStartSlot, slotToTimeFn,
		)
		if calcErr != nil {
			reply(fmt.Sprintf("Failed to calculate schedule: %v", calcErr))
			return
		}

		if storeErr := i.store.InsertLeaderSchedule(ctx, computed); storeErr != nil {
			log.Printf("Failed to store schedule from /nextblock: %v", storeErr)
		}

		schedule = computed
	}

	if len(schedule.AssignedSlots) == 0 {
		i.bot.Send(m.Chat, "No blocks scheduled this epoch")
		return
	}

	// Find the next slot that hasn't passed yet
	now := time.Now().UTC()
	var nextSlot *LeaderSlot

	for idx := range schedule.AssignedSlots {
		slot := &schedule.AssignedSlots[idx]
		if slot.At.After(now) {
			nextSlot = slot
			break
		}
	}

	if nextSlot == nil {
		i.bot.Send(m.Chat, "No more blocks scheduled this epoch")
		return
	}

	// Load timezone for display
	loc, err := time.LoadLocation(i.leaderlogTZ)
	if err != nil {
		loc = time.UTC
	}

	// Calculate time remaining
	timeUntil := time.Until(nextSlot.At)
	hours := int(timeUntil.Hours())
	minutes := int(timeUntil.Minutes()) % 60
	seconds := int(timeUntil.Seconds()) % 60

	// Format countdown
	var countdown string
	if hours > 0 {
		countdown = fmt.Sprintf("%dh %dm %ds", hours, minutes, seconds)
	} else if minutes > 0 {
		countdown = fmt.Sprintf("%dm %ds", minutes, seconds)
	} else {
		countdown = fmt.Sprintf("%ds", seconds)
	}

	localTime := nextSlot.At.In(loc)

	timeFmt := "01/02/2006 03:04:05 PM MST"
	if i.leaderlogTimeFormat == "24h" {
		timeFmt = "01/02/2006 15:04:05 MST"
	}

	msg := fmt.Sprintf("\U0001F4C5 Next Scheduled Block\n\n"+
		"Slot: %d\n"+
		"Time: %s\n"+
		"Countdown: %s\n",
		nextSlot.Slot,
		localTime.Format(timeFmt),
		countdown)

	i.bot.Send(m.Chat, msg)
}


func (i *Indexer) cmdVersion(m *telebot.Message) {
	if !i.isGroupAllowed(m) {
		return
	}

	sha := commitSHA
	if len(sha) > 8 {
		sha = sha[:8]
	}

	msg := fmt.Sprintf("\U0001F986 duckBot %s\n\n"+
		"Commit: %s\n"+
		"Built: %s\n"+
		"Mode: %s",
		version, sha, buildDate, i.mode)

	i.bot.Send(m.Chat, msg)
}
