package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	crypto_rand "crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blinklabs-io/adder/event"
	filter_event "github.com/blinklabs-io/adder/filter/event"
	"github.com/blinklabs-io/adder/input/chainsync"
	output_embedded "github.com/blinklabs-io/adder/output/embedded"
	"github.com/blinklabs-io/adder/pipeline"
	"github.com/blinklabs-io/gouroboros/ledger"
	ocommon "github.com/blinklabs-io/gouroboros/protocol/common"
	"github.com/blinklabs-io/gouroboros/ledger/allegra"
	"github.com/blinklabs-io/gouroboros/ledger/alonzo"
	"github.com/blinklabs-io/gouroboros/ledger/babbage"
	"github.com/blinklabs-io/gouroboros/ledger/conway"
	"github.com/blinklabs-io/gouroboros/ledger/mary"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"
	koios "github.com/cardano-community/koios-go-client/v3"
	"github.com/cenkalti/backoff/v4"
	"github.com/gorilla/websocket"
	"github.com/michimani/gotwi"
	"github.com/michimani/gotwi/media/upload"
	upload_types "github.com/michimani/gotwi/media/upload/types"
	"github.com/spf13/viper"
	telebot "gopkg.in/tucnak/telebot.v2"
)

// Build-time version metadata (set via -ldflags)
var (
	version   = "dev"
	commitSHA = "unknown"
	buildDate = "unknown"
)

const (
	fullBlockSize       = 87.97
	EpochDurationInDays = 5
	SecondsInDay        = 24 * 60 * 60
	ShelleyEpochStart   = "2020-07-29T21:44:51Z"
	StartingEpoch       = 208
	maxRetryDuration    = time.Minute

)

// koiosRESTBase returns the Koios REST API base URL for the given network magic.
// Operators running a private Koios mirror can override via koios.url in config.
func koiosRESTBase(networkMagic int) string {
	if override := viper.GetString("koios.url"); override != "" {
		return override
	}
	switch networkMagic {
	case PreprodNetworkMagic:
		return "https://preprod.koios.rest/api/v1"
	case PreviewNetworkMagic:
		return "https://preview.koios.rest/api/v1"
	default:
		return "https://api.koios.rest/api/v1"
	}
}

// koiosClientHost returns the hostname for the Koios Go client.
// Extracts the host from koios.url config override if set, otherwise uses the
// public koios.rest endpoint for the network.
func koiosClientHost(networkMagic int) string {
	if rawURL := viper.GetString("koios.url"); rawURL != "" {
		if parsed, err := url.Parse(rawURL); err == nil && parsed.Host != "" {
			return parsed.Host
		}
	}
	switch networkMagic {
	case PreprodNetworkMagic:
		return koios.PreProdHost
	case PreviewNetworkMagic:
		return koios.PreviewHost
	default:
		return koios.MainnetHost
	}
}

// Channel to broadcast block events to connected clients
var clients = make(map[*websocket.Conn]bool) // connected clients
var clientsMutex sync.RWMutex                // protects clients map
var broadcast = make(chan interface{}, 100)  // broadcast channel (buffered to prevent deadlock)
var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		return true
	},
}

// Singleton instance of the Indexer
var globalIndexer = &Indexer{}

// Block interval tracking for adder live tail
var prevSlotNumber uint64
var timeDiffString string

// Tracks goroutines leaked when pipeline.Stop() times out
var abandonedPipelines int64 // atomic

// Indexer struct to manage the adder pipeline and block events
type Indexer struct {
	pipeline        *pipeline.Pipeline
	bot             *telebot.Bot
	poolId          string
	telegramChannel string
	telegramToken string
	koios         *koios.Client
	bech32PoolId    string
	epochBlocks     int
	nodeAddresses   []string
	totalBlocks     uint64
	dingoBlocks     uint64 // lifetime blocks forged by Dingo (header proto minor 69)
	nodeBlocksKnown bool   // dingoBlocks was seeded from Koios
	nodeBlocksMu    sync.Mutex // guards dingoBlocks and nodeBlocksKnown
	poolName        string
	epoch           int
	networkMagic    int
	wg              sync.WaitGroup
	// Mode: "lite" (adder tail + Koios) or "full" (historical sync + adder tail)
	mode string
	// Duck media settings
	duckMedia     string // "gif", "image", or "both" (default)
	duckCustomUrl string // custom override URL
	duckApiUrl    string // API base URL (default: random-d.uk)
	// Social network toggles
	telegramEnabled bool
	twitterEnabled  bool
	twitterClient   *gotwi.Client // used for media upload only
	// Raw OAuth1 credentials for tweet posting (signs with api.x.com)
	twitterAPIKey       string
	twitterAPISecret    string
	twitterAccessToken  string
	twitterAccessSecret string
	// Bot command access control
	allowedUsers  map[int64]bool
	allowedGroups map[int64]bool
	nodeQuery     *NodeQueryClient
	// Leaderlog fields
	vrfKey              *VRFKey
	leaderlogEnabled    bool
	leaderlogTZ         string
	leaderlogTimeFormat string
	store               Store
	nonceTracker        *NonceTracker
	leaderlogMu         sync.Mutex
	leaderlogCalcing    map[int]bool      // epochs currently being calculated
	leaderlogFailed     map[int]time.Time // cooldown: epoch -> last failure time
	scheduleExists      map[int]bool      // cached: epoch -> schedule already in DB
	nonceVerified       map[int]bool      // epoch -> schedule nonce confirmed against Koios
	nonceVerifyAt       map[int]time.Time // epoch -> last Koios nonce check
	dingoURL            string            // leaderlog.dingoURL: forging Dingo's metrics listener; schedules post only once it confirms them
	dingoCheck          dingoCheckState   // last logged Dingo comparison per epoch
	syncer              *ChainSyncer      // nil in lite mode
	lastBlockTime       int64             // atomic: unix timestamp of last block received
	historicalSyncDone  int32             // atomic: 0 = syncing, 1 = done (lite mode starts at 1)
	replayFenceSlot     uint64            // atomic: slots <= this are replays on full-mode reconnect
	liveTailSlot        uint64            // atomic: highest block slot the live tail has handled
	liveTailRestart     chan struct{}     // full mode: restarts the live tail from the DB after historical sync
	leaderlogArmedAt    time.Time         // don't auto-trigger leaderlog before this time
	// Per-block execution unit limits for mint notifications, cached per epoch
	exUnitsEpoch  int
	maxBlockSteps int64
	maxBlockMem   int64
	// Minted blocks awaiting chain depth + Koios confirmation (blocknotify.go)
	mintState
}

// isSynced returns true when historical sync is complete (or in lite mode).
func (i *Indexer) isSynced() bool {
	return atomic.LoadInt32(&i.historicalSyncDone) == 1
}

type BlockEvent struct {
	Type      string             `json:"type"`
	Timestamp string             `json:"timestamp"`
	Context   event.BlockContext `json:"context"`
	Payload   event.BlockEvent   `json:"payload"`
}

// calcCurrentEpoch calculates the current epoch for a network using wall clock time.
func calcCurrentEpoch(networkMagic int) int {
	now := time.Now().UTC()

	switch networkMagic {
	case PreprodNetworkMagic:
		genesis, _ := time.Parse(time.RFC3339, "2022-06-01T00:00:00Z")
		elapsed := now.Sub(genesis).Seconds()
		byronDuration := float64(PreprodShelleyStartEpoch) * float64(ByronEpochLength) * 20 // 20s Byron slots
		if elapsed < byronDuration {
			return int(elapsed / (float64(ByronEpochLength) * 20))
		}
		shelleySeconds := elapsed - byronDuration
		return PreprodShelleyStartEpoch + int(shelleySeconds/float64(MainnetEpochLength))

	case PreviewNetworkMagic:
		genesis, _ := time.Parse(time.RFC3339, "2022-10-25T00:00:00Z")
		elapsed := now.Sub(genesis).Seconds()
		return int(elapsed / float64(PreviewEpochLength))

	default: // mainnet
		shelleyStartTime, _ := time.Parse(time.RFC3339, ShelleyEpochStart)
		elapsedSeconds := now.Sub(shelleyStartTime).Seconds()
		epochsElapsed := int(elapsedSeconds / (EpochDurationInDays * SecondsInDay))
		return StartingEpoch + epochsElapsed
	}
}

func (i *Indexer) getCurrentEpoch() int {
	return calcCurrentEpoch(i.networkMagic)
}

// initStore creates the appropriate Store based on config.
func initStore() (Store, error) {
	driver := viper.GetString("database.driver")
	if driver == "" {
		driver = "sqlite"
	}

	switch driver {
	case "sqlite":
		path := viper.GetString("database.path")
		if path == "" {
			path = "./goduckbot.db"
		}
		return NewSqliteStore(path)

	case "postgres":
		dbHost := viper.GetString("database.host")
		dbPort := viper.GetInt("database.port")
		dbName := viper.GetString("database.name")
		dbUser := viper.GetString("database.user")
		dbPassword := envOrConfig("GODUCKBOT_DB_PASSWORD", "database.password")

		connURL := &url.URL{
			Scheme:   "postgres",
			User:     url.UserPassword(dbUser, dbPassword),
			Host:     fmt.Sprintf("%s:%d", dbHost, dbPort),
			Path:     dbName,
			RawQuery: "sslmode=disable",
		}
		return NewPgStore(connURL.String())

	default:
		return nil, fmt.Errorf("unsupported database driver: %s (use 'sqlite' or 'postgres')", driver)
	}
}

// Start initializes config, connections, and begins chain sync.
func (i *Indexer) Start() error {
	// Increment the WaitGroup counter
	i.wg.Add(1)
	defer func() {
		// Decrement the WaitGroup counter when the function exits
		i.wg.Done()
		if r := recover(); r != nil {
			log.Println("Recovered in Start:", r)
		}
	}()

	viper.SetConfigName("config") // name of config file (without extension)
	viper.AddConfigPath(".")      // look for config in the working directory

	e := viper.ReadInConfig() // Find and read the config file
	if e != nil {             // Handle errors reading the config file
		log.Fatalf("Error while reading config file %s", e)
	}

	// Set the configuration values
	i.poolId = viper.GetString("poolId")
	i.poolName = viper.GetString("poolName")
	i.telegramChannel = viper.GetString("telegram.channel")
	i.telegramToken = os.Getenv("TELEGRAM_TOKEN")
	if i.telegramToken == "" {
		i.telegramToken = viper.GetString("telegram.token")
	}
	i.networkMagic = viper.GetInt("networkMagic")
	i.duckMedia = viper.GetString("duck.media")
	if i.duckMedia == "" {
		i.duckMedia = "both"
	}
	i.duckCustomUrl = viper.GetString("duck.customUrl")
	i.duckApiUrl = viper.GetString("duck.apiUrl")
	if i.duckApiUrl == "" {
		i.duckApiUrl = "https://random-d.uk/api/v2/random"
	}
	// Store the node addresses hosts into the array nodeAddresses in the Indexer
	if h1 := viper.GetString("nodeAddress.host1"); h1 != "" {
		i.nodeAddresses = append(i.nodeAddresses, h1)
	}
	if h2 := viper.GetString("nodeAddress.host2"); h2 != "" {
		i.nodeAddresses = append(i.nodeAddresses, h2)
	}

	// Mode: "lite" (default) or "full"
	i.mode = viper.GetString("mode")
	if i.mode == "" {
		i.mode = "lite"
	}
	log.Printf("Running in %s mode", i.mode)

	// Lite mode is always "synced" — no historical sync needed
	if i.mode != "full" {
		atomic.StoreInt32(&i.historicalSyncDone, 1)
	}

	// Social network toggles
	i.telegramEnabled = viper.GetBool("telegram.enabled")
	// Default to true if not explicitly set (backward compatibility)
	if !viper.IsSet("telegram.enabled") {
		i.telegramEnabled = true
	}

	// Initialize Telegram bot if enabled
	if i.telegramEnabled {
		var err error
		i.bot, err = telebot.NewBot(telebot.Settings{
			Token:  i.telegramToken,
			Poller: &telebot.LongPoller{Timeout: 10 * time.Second},
		})
		if err != nil {
			log.Fatalf("failed to start bot: %s", err)
		}
		log.Println("Telegram bot initialized")

		// Load allowed user IDs for bot commands (admin: all commands)
		i.allowedUsers = make(map[int64]bool)
		for _, id := range viper.GetIntSlice("telegram.allowedUsers") {
			i.allowedUsers[int64(id)] = true
		}
		if len(i.allowedUsers) > 0 {
			log.Printf("Bot commands enabled for %d admin user(s)", len(i.allowedUsers))
		}

		// Load allowed group IDs (group members: safe commands only)
		i.allowedGroups = make(map[int64]bool)
		for _, id := range viper.GetIntSlice("telegram.allowedGroups") {
			i.allowedGroups[int64(id)] = true
		}
		if len(i.allowedGroups) > 0 {
			log.Printf("Group commands enabled for %d group(s)", len(i.allowedGroups))
		}
	} else {
		log.Println("Telegram notifications disabled")
	}

	// Initialize node query client (NtC local state query via gouroboros).
	// Supports both TCP (socat bridge) and UNIX socket (direct) connections.
	ntcHost := viper.GetString("nodeAddress.ntcHost")
	if ntcHost == "" && len(i.nodeAddresses) > 0 {
		ntcHost = i.nodeAddresses[0] // fallback to NtN address
	}
	if ntcHost != "" {
		network, address := parseNodeAddress(ntcHost)
		ntcQueryTimeout := viper.GetDuration("leaderlog.ntcQueryTimeout")
		i.nodeQuery = NewNodeQueryClient(ntcHost, i.networkMagic, ntcQueryTimeout)
		log.Printf("Node query client initialized (NtC): %s://%s (timeout: %v)", network, address, i.nodeQuery.queryTimeout)
	}

	// Twitter toggle
	twitterConfigEnabled := viper.GetBool("twitter.enabled")
	if !viper.IsSet("twitter.enabled") {
		// Backward compatibility: enable if env vars are present
		twitterConfigEnabled = true
	}

	if twitterConfigEnabled {
		twitterAPIKey := envOrConfig("TWITTER_API_KEY", "twitter.apiKey")
		twitterAPISecret := envOrConfig("TWITTER_API_KEY_SECRET", "twitter.apiKeySecret")
		twitterAccessToken := envOrConfig("TWITTER_ACCESS_TOKEN", "twitter.accessToken")
		twitterAccessTokenSecret := envOrConfig("TWITTER_ACCESS_TOKEN_SECRET", "twitter.accessTokenSecret")

		if twitterAPIKey != "" && twitterAPISecret != "" &&
			twitterAccessToken != "" && twitterAccessTokenSecret != "" {
			// Store raw credentials for OAuth1 tweet signing (api.x.com)
			i.twitterAPIKey = twitterAPIKey
			i.twitterAPISecret = twitterAPISecret
			i.twitterAccessToken = twitterAccessToken
			i.twitterAccessSecret = twitterAccessTokenSecret

			// gotwi client used for media upload only (already uses api.x.com)
			var err error
			in := &gotwi.NewClientInput{
				AuthenticationMethod: gotwi.AuthenMethodOAuth1UserContext,
				OAuthToken:           twitterAccessToken,
				OAuthTokenSecret:     twitterAccessTokenSecret,
				APIKey:               twitterAPIKey,
				APIKeySecret:         twitterAPISecret,
			}
			i.twitterClient, err = gotwi.NewClient(in)
			if err != nil {
				log.Printf("failed to initialize Twitter client: %s", err)
			} else {
				i.twitterEnabled = true
				log.Println("Twitter client initialized successfully")
			}
		} else {
			log.Println("Twitter credentials not provided, Twitter notifications disabled")
		}
	} else {
		log.Println("Twitter notifications disabled via config")
	}

	// Initialize Koios client; host defaults to public koios.rest, overridable via koios.url
	i.koios, e = koios.New(koios.Host(koiosClientHost(i.networkMagic)), koios.APIVersion("v1"))
	if e != nil {
		log.Fatal(e)
	}

	i.epoch = i.getCurrentEpoch()
	log.Printf("Epoch: %d", i.epoch)

	// Initialize leaderlog
	i.leaderlogEnabled = viper.GetBool("leaderlog.enabled")
	i.leaderlogTZ = viper.GetString("leaderlog.timezone")
	if i.leaderlogTZ == "" {
		i.leaderlogTZ = "UTC"
	}
	i.leaderlogTimeFormat = viper.GetString("leaderlog.timeFormat")
	if i.leaderlogTimeFormat != "24h" {
		i.leaderlogTimeFormat = "12h"
	}
	i.dingoURL = viper.GetString("leaderlog.dingoURL")

	// Load VRF key: prefer vrfKeyValue (inline CBOR hex), fall back to vrfKeyPath (file)
	vrfKeyValue := viper.GetString("leaderlog.vrfKeyValue")
	if vrfKeyValue != "" {
		vrfKey, vrfErr := ParseVRFKeyCborHex(vrfKeyValue)
		if vrfErr != nil {
			log.Fatalf("failed to parse leaderlog.vrfKeyValue: %s", vrfErr)
		}
		i.vrfKey = vrfKey
		i.leaderlogEnabled = true
		log.Println("Leaderlog enabled, VRF key loaded from vrfKeyValue")
	} else if i.leaderlogEnabled {
		vrfKeyPath := viper.GetString("leaderlog.vrfKeyPath")
		vrfKey, vrfErr := ParseVRFKeyFile(vrfKeyPath)
		if vrfErr != nil {
			log.Fatalf("failed to parse VRF key from %s: %s", vrfKeyPath, vrfErr)
		}
		i.vrfKey = vrfKey
		log.Printf("Leaderlog enabled, VRF key loaded from %s", vrfKeyPath)
	}

	if i.leaderlogEnabled {
		// Initialize Store (SQLite or PostgreSQL)
		store, dbErr := initStore()
		if dbErr != nil {
			log.Fatalf("failed to initialize database: %s", dbErr)
		}
		i.store = store

		// Initialize nonce tracker
		fullMode := i.mode == "full"
		i.nonceTracker = NewNonceTracker(i.store, i.koios, i.epoch, i.networkMagic, fullMode)
		i.leaderlogCalcing = make(map[int]bool)
		i.leaderlogFailed = make(map[int]time.Time)
		i.scheduleExists = make(map[int]bool)
		i.nonceVerified = make(map[int]bool)
		i.nonceVerifyAt = make(map[int]time.Time)
		i.leaderlogArmedAt = time.Now().Add(5 * time.Minute) // don't auto-post on startup
		log.Println("Nonce tracker initialized")

		if i.dingoURL != "" {
			log.Printf("Leaderlog: schedules post only after Dingo at %s confirms them", i.dingoURL)
			go i.runDingoScheduleCheck(context.Background())
		}

		// Nonce backfill runs after historical sync (see runChainTail)
	}

	// Convert the poolId to Bech32
	bech32PoolId, err := convertToBech32(i.poolId)
	if err != nil {
		log.Printf("failed to convert pool id to Bech32: %s", err)
	}

	// Set the bech32PoolId field in the Indexer
	i.bech32PoolId = bech32PoolId
	// Get lifetime blocks
	lifetimeBlocks, err := i.koios.GetPoolInfo(context.Background(), koios.PoolID(i.bech32PoolId), nil)
	if err != nil {
		log.Printf("warning: failed to get pool lifetime blocks: %s (starting with 0)", err)
	} else if lifetimeBlocks.Data != nil {
		i.totalBlocks = lifetimeBlocks.Data.BlockCount
		// Lifetime blocks per node implementation (Dingo vs Haskell)
		fetchDingo := func(ctx context.Context) (uint64, error) {
			return fetchPoolBlockCountByProtoMinor(ctx, koiosRESTBase(i.networkMagic), i.bech32PoolId, dingoProtoMinor)
		}
		if err := i.loadDingoBlocks(context.Background(), fetchDingo); err != nil {
			log.Printf("warning: failed to get pool Dingo block count: %s (retrying in background)", err)
			go i.retryDingoBlocks(context.Background(), fetchDingo, time.Minute, 15*time.Minute)
		}
	}

	// Get epoch blocks
	epoch := koios.EpochNo(i.epoch)
	epochBlocks, err := i.koios.GetPoolBlocks(context.Background(), koios.PoolID(i.bech32PoolId), &epoch, nil)
	if err != nil {
		log.Printf("warning: failed to get pool epoch blocks: %s (starting with 0)", err)
	} else if epochBlocks.Data != nil {
		i.epochBlocks = len(epochBlocks.Data)
	}
	log.Println("quack(duckBot initialized)")
	i.nodeBlocksMu.Lock()
	startDingo := i.dingoBlocks
	i.nodeBlocksMu.Unlock()
	log.Printf("duckBot started: %s | Epoch: %d | Epoch Blocks: %d | Lifetime Blocks: %d (Dingo %d) | Mode: %s",
		i.poolName, i.epoch, i.epochBlocks, i.totalBlocks, startDingo, i.mode)

	// Register bot commands and start polling
	if i.telegramEnabled && i.bot != nil && len(i.allowedUsers) > 0 {
		i.registerCommands()
		go i.bot.Start()
	}

	// Run unified chain sync (historical + live tail) with auto-reconnect
	return i.runChainTail()
}

// flushBlockBatch bulk-inserts blocks via CopyFrom and evolves nonce in-memory.
// Small batches (live tail) use individual ProcessBlock to avoid CopyFrom failures on rollbacks.
// Large batches (historical sync) use CopyFrom for throughput, with fallback on duplicate keys.
func (i *Indexer) flushBlockBatch(batch []BlockData) {
	// Small batches (live tail after rollback) — use individual inserts with dedup
	if len(batch) < 100 {
		for _, b := range batch {
			i.nonceTracker.ProcessBlock(b.Slot, b.Epoch, b.BlockHash, b.VrfOutput)
		}
		return
	}

	// Large batches (historical sync) — bulk insert via CopyFrom
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	inserted, err := i.store.InsertBlockBatch(ctx, batch)
	cancel()

	if err != nil {
		// CopyFrom fails on duplicate keys — fall back to individual inserts
		log.Printf("Batch insert failed (resume duplicates), falling back: %v", err)
		for _, b := range batch {
			i.nonceTracker.ProcessBlock(b.Slot, b.Epoch, b.BlockHash, b.VrfOutput)
		}
		return
	}

	if inserted < len(batch) {
		// Overlap window: some blocks already existed (reconnect overlap).
		// Blocks arrive in slot order, so duplicates are at the start.
		// Slice to only the new blocks for nonce evolution.
		dupes := len(batch) - inserted
		log.Printf("Batch had %d/%d duplicates (overlap), evolving %d new blocks", dupes, len(batch), inserted)
		i.nonceTracker.ProcessBatch(batch[dupes:])
		return
	}

	// All blocks were new — evolve nonce in-memory with single DB persist
	i.nonceTracker.ProcessBatch(batch)
}

// runChainTail runs historical sync (full mode) then starts adder pipeline for live tail.
// Full mode: gouroboros historical sync → caught up → adder pipeline (live tail)
// Lite mode: adder pipeline only (intersect at tip)
func (i *Indexer) runChainTail() error {
	fullMode := i.mode == "full" && i.leaderlogEnabled
	if i.mode == "full" && !i.leaderlogEnabled {
		log.Println("WARNING: full mode requires leaderlog.enabled; falling back to lite mode")
	}

	// DB integrity check (full mode only) — validates that stored blocks exist
	// on the canonical chain and that nonce state is consistent with block data.
	// Catches data loss from CNPG async replication failover.
	if fullMode && len(i.nodeAddresses) > 0 {
		valCtx, valCancel := context.WithTimeout(context.Background(), 30*time.Second)
		result, valErr := ValidateDBIntegrity(valCtx, i.store, i.nonceTracker, i.nodeAddresses[0], i.networkMagic)
		valCancel()

		if valErr != nil {
			log.Printf("WARNING: DB integrity check failed: %v (proceeding with caution)", valErr)
		} else if result.Truncated {
			// DB was corrupt and wiped — reinitialize nonce tracker with genesis seed
			i.nonceTracker = NewNonceTracker(i.store, i.koios, i.epoch, i.networkMagic, true)
		}
	}

	// Fill blocks missing from earlier runs before anything else writes blocks,
	// then rebuild the nonce state that rolled over them.
	if fullMode && len(i.nodeAddresses) > 0 {
		repairCtx, repairCancel := context.WithTimeout(context.Background(), 15*time.Minute)
		if err := RepairBlockGaps(repairCtx, i.store, i.nonceTracker, koiosGapSource{i.networkMagic},
			ntnHeaderFetcher(i.nodeAddresses[0], i.networkMagic), i.networkMagic); err != nil {
			log.Printf("WARNING: block gap repair failed: %v", err)
		}
		repairCancel()
	}

	// Start adder pipeline immediately so block notifications work during historical sync.
	// Nonce processing in handleEvent is gated by historicalSyncDone so the tracker isn't corrupted.
	if fullMode && len(i.nodeAddresses) > 0 {
		i.liveTailRestart = make(chan struct{}, 1)
		go func() {
			log.Println("Starting adder pipeline (notifications active during historical sync)...")
			if err := i.startAdderPipeline(); err != nil {
				log.Printf("Adder pipeline error: %v", err)
			}
		}()
	}

	// Full mode: run historical sync (adder already running for notifications)
	if fullMode && len(i.nodeAddresses) > 0 {
		log.Println("Starting historical chain sync...")
		syncCtx, syncCancel := context.WithCancel(context.Background())
		defer syncCancel()

		// Buffered channel decouples fast chain sync from slower DB writes.
		// 2000 blocks × ~220 bytes ≈ 440KB — safe for 512Mi pod limit.
		blockCh := make(chan BlockData, 2000)

		onCaughtUp := func() {
			log.Println("Historical sync caught up, stopping ChainSyncer...")
			syncCancel() // stop ChainSyncer so Start() returns and adder takes over
		}

		// DB writer goroutine — drains channel in batches for throughput
		writerDone := make(chan struct{})
		go func() {
			defer close(writerDone)
			batch := make([]BlockData, 0, 2000)
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case b, ok := <-blockCh:
					if !ok {
						// Channel closed — flush remaining
						if len(batch) > 0 {
							i.flushBlockBatch(batch)
						}
						return
					}
					batch = append(batch, b)
					if len(batch) >= 2000 {
						i.flushBlockBatch(batch)
						batch = batch[:0]
					}
				case <-ticker.C:
					if len(batch) > 0 {
						i.flushBlockBatch(batch)
						batch = batch[:0]
					}
				}
			}
		}()

		// Retry loop — on keep-alive timeout, reconnect and resume from GetLastSyncedSlot.
		// No retry limit: keep going until caught up, with capped backoff.
		for attempt := 1; ; attempt++ {
			i.syncer = NewChainSyncer(
				i.store,
				i.networkMagic,
				i.nodeAddresses[0],
				func(slot uint64, epoch int, blockHash string, vrfOutput []byte) {
					blockCh <- BlockData{Slot: slot, Epoch: epoch, BlockHash: blockHash, VrfOutput: vrfOutput, NetworkMagic: i.networkMagic}
					atomic.StoreInt64(&i.syncer.chanLen, int64(len(blockCh)))
				},
				onCaughtUp,
			)
			i.syncer.chanCap = int64(cap(blockCh))

			if err := i.syncer.Start(syncCtx); err != nil {
				if syncCtx.Err() != nil {
					// Context canceled by onCaughtUp — sync is done
					break
				}
				log.Printf("Historical sync error (attempt %d): %s", attempt, err)

				// Drain channel buffer — old syncer is dead so no new sends.
				// Wait for writer goroutine to flush all buffered blocks to DB.
				for len(blockCh) > 0 {
					time.Sleep(100 * time.Millisecond)
				}
				// Give writer time to finish flushing the current in-flight batch
				time.Sleep(3 * time.Second)

				// Resync NonceTracker from DB so in-memory state matches persisted state.
				// Without this, the evolving nonce diverges when buffered blocks from
				// the dead connection overlap with blocks from the new connection.
				i.nonceTracker.ResyncFromDB()

				// Capped backoff: 5s, 10s, 15s, ... max 30s
				backoff := time.Duration(attempt) * 5 * time.Second
				if backoff > 30*time.Second {
					backoff = 30 * time.Second
				}
				time.Sleep(backoff)
				continue
			}
			break
		}

		close(blockCh)
		<-writerDone // wait for DB writer to flush
		atomic.StoreInt32(&i.historicalSyncDone, 1)
		log.Println("Historical sync complete, transitioning to live tail...")
		i.restartLiveTailFromDB()

		// Run nonce backfill after sync so blocks table has data
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
			defer cancel()

			if err := i.nonceTracker.BackfillNonces(ctx); err != nil {
				log.Printf("Nonce backfill failed: %v", err)
				return
			}
			// The backfill may have corrected the next epoch's nonce; make the
			// leaderlog trigger compare stored schedules against it again.
			i.leaderlogMu.Lock()
			clear(i.scheduleExists)
			i.leaderlogMu.Unlock()

			if viper.GetBool("leaderlog.nonceIntegrityCheck") {
				report, err := i.nonceTracker.NonceIntegrityCheck(ctx)
				if err != nil {
					log.Printf("Nonce integrity check failed: %v", err)
				} else if report.KoiosMismatched > 0 {
					log.Printf("WARNING: %d epoch nonce mismatches detected!", report.KoiosMismatched)
				}
			}

			if viper.GetBool("leaderlog.backfillSchedules") {
				if err := i.backfillSchedules(ctx); err != nil {
					log.Printf("Schedule backfill failed: %v", err)
				}
			}

			// Build leaderlog history with slot classification (slow background job).
			// Uses its own long-lived context since it can take hours to classify
			// hundreds of epochs. The job is resumable across restarts.
			if i.leaderlogEnabled {
				histCtx, histCancel := context.WithTimeout(context.Background(), 12*time.Hour)
				defer histCancel()
				if err := i.buildLeaderlogHistory(histCtx); err != nil {
					log.Printf("Leaderlog history build failed: %v", err)
				}
			}
		}()
	}

	// In full mode, adder pipeline was started before historical sync (above).
	// In lite mode, start it now.
	if !fullMode {
		return i.startAdderPipeline()
	}

	// Full mode: block forever (adder pipeline runs in its own goroutine)
	select {}
}

// restartLiveTailFromDB replays, through the nonce tracker, the blocks the live
// tail handled before historical sync finished. handleEvent skips nonce
// processing until then, and historical sync stops within 120 slots of the
// tip, so without the replay the blocks between the two are never stored.
// The restart intersects from the DB tip (see startAdderPipeline); the replay
// fence is raised to the live tail's highest slot first, because those blocks
// were already announced.
func (i *Indexer) restartLiveTailFromDB() {
	seen := atomic.LoadUint64(&i.liveTailSlot)
	for {
		fence := atomic.LoadUint64(&i.replayFenceSlot)
		if seen <= fence || atomic.CompareAndSwapUint64(&i.replayFenceSlot, fence, seen) {
			break
		}
	}
	select {
	case i.liveTailRestart <- struct{}{}:
	default:
	}
}

// adderIntersectFromDB builds an intersect point from the last block in the DB,
// backed up by 100 blocks to provide overlap for duplicate handling.
// This ensures the adder pipeline replays any blocks missed during a restart
// instead of skipping ahead to the tip and leaving permanent gaps.
func (i *Indexer) adderIntersectFromDB() (ocommon.Point, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	blocks, err := i.store.GetLastNBlocks(ctx, 100)
	if err != nil || len(blocks) == 0 {
		return ocommon.Point{}, fmt.Errorf("no blocks in DB: %w", err)
	}
	oldest := blocks[len(blocks)-1]
	hashBytes, err := hex.DecodeString(oldest.BlockHash)
	if err != nil {
		return ocommon.Point{}, fmt.Errorf("decoding hash for slot %d: %w", oldest.Slot, err)
	}
	return ocommon.NewPoint(oldest.Slot, hashBytes), nil
}

// startAdderPipeline starts the adder pipeline for live chain tail.
// It runs an infinite restart loop: on pipeline error or stall, it stops, waits, and reconnects.
// Auto-reconnect is disabled because adder orphans the event channel after reconnect.
// A stall detector goroutine monitors lastBlockTime and forces a restart if no blocks
// arrive for 2 minutes (catches zombie state where pipeline.Stop() previously hung).
func (i *Indexer) startAdderPipeline() error {
	hosts := i.nodeAddresses
	firstStart := true

	for {
		connected := false
		for _, host := range hosts {
			bo := backoff.NewExponentialBackOff()
			bo.MaxElapsedTime = maxRetryDuration

			startPipelineFunc := func() error {
				node := chainsync.WithAddress(host)
				inputOpts := []chainsync.ChainSyncOptionFunc{
					node,
					chainsync.WithNetworkMagic(uint32(i.networkMagic)),
					chainsync.WithAutoReconnect(false),
					chainsync.WithIncludeCbor(false),
				}

				// Always fence at DB tip in full mode — any block already in the DB was
				// already counted and notified; suppress re-notification regardless of
				// whether this is a first start, a pipeline crash restart, or a restart
				// during an in-progress historical sync (historicalSyncDone may be 0).
				if i.mode == "full" {
					fCtx, fCancel := context.WithTimeout(context.Background(), 5*time.Second)
					if fenceSlot, fErr := i.store.GetLastSyncedSlot(fCtx); fErr == nil && fenceSlot > 0 {
						// Monotonic: only advance the fence, never lower it. A rollback
						// can drop the DB tip below a previously-notified pool block slot,
						// causing GetLastSyncedSlot to return a value lower than the last
						// fence. If we applied that lower value, the pool block would bypass
						// the fence on replay and fire a duplicate notification.
						for {
							current := atomic.LoadUint64(&i.replayFenceSlot)
							if fenceSlot <= current {
								break
							}
							if atomic.CompareAndSwapUint64(&i.replayFenceSlot, current, fenceSlot) {
								log.Printf("Replay fence set at slot %d (replayed blocks suppressed)", fenceSlot)
								break
							}
						}
					}
					fCancel()
				}

				// First start: intersect at tip for live notifications during historical sync.
				// Restarts (full mode only): intersect from last DB block to fill gaps from
				// the dead connection. Lite mode always intersects at tip — replay would
				// double-count pool blocks in epochBlocks/totalBlocks on every reconnect
				// since those counters are not idempotent. Lite mode uses Koios backfill
				// for nonce correctness so replay is not needed.
				if !firstStart && i.mode == "full" && atomic.LoadInt32(&i.historicalSyncDone) == 1 {
					if pt, err := i.adderIntersectFromDB(); err == nil {
						log.Printf("Pipeline resuming from slot %d (last DB block)", pt.Slot)
						inputOpts = append(inputOpts, chainsync.WithIntersectPoints([]ocommon.Point{pt}))
					} else {
						log.Printf("Could not build intersect from DB (%v), falling back to tip", err)
						inputOpts = append(inputOpts, chainsync.WithIntersectTip(true))
					}
				} else {
					inputOpts = append(inputOpts, chainsync.WithIntersectTip(true))
					// In lite mode, re-sync epoch block count from Koios on reconnect
					// so the counter is correct even if blocks were missed during the gap.
					if !firstStart && i.mode != "full" {
						epoch := koios.EpochNo(i.getCurrentEpoch())
						if eb, err := i.koios.GetPoolBlocks(context.Background(), koios.PoolID(i.bech32PoolId), &epoch, nil); err == nil && eb.Data != nil {
							n := i.resyncEpochBlocks(eb.Data)
							log.Printf("Resynced epoch block count from Koios: %d", n)
						}
					}
				}

				i.pipeline = pipeline.New()
				input_chainsync := chainsync.New(inputOpts...)
				i.pipeline.AddInput(input_chainsync)

				filterEvent := filter_event.New(filter_event.WithTypes([]string{"input.block", "input.rollback"}))
				i.pipeline.AddFilter(filterEvent)

				output := output_embedded.New(output_embedded.WithCallbackFunc(i.handleEvent))
				i.pipeline.AddOutput(output)

				err := i.pipeline.Start()
				if err != nil {
					log.Printf("Failed to start pipeline on %s: %s. Retrying...", host, err)
					return err
				}

				return nil
			}

			err := backoff.Retry(startPipelineFunc, bo)
			if err != nil {
				log.Printf("Failed to connect to node at %s after retries: %s", host, err)
				continue
			}

			log.Printf("Pipeline connected to node at %s", host)
			connected = true
			firstStart = false
			atomic.StoreInt64(&i.lastBlockTime, time.Now().Unix())

			// Start stall detector — forces restart if no blocks for 2 minutes.
			// This catches the zombie state where pipeline.Stop() hangs or the
			// pipeline silently stops delivering blocks after a reconnect.
			stallCh := make(chan struct{})
			stallDone := make(chan struct{})
			go func() {
				defer close(stallDone)
				ticker := time.NewTicker(30 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-ticker.C:
						lastSeen := atomic.LoadInt64(&i.lastBlockTime)
						if lastSeen > 0 {
							stale := time.Since(time.Unix(lastSeen, 0))
							if stale > 2*time.Minute {
								log.Printf("Pipeline stall detected (no blocks for %s), forcing restart",
									stale.Round(time.Second))
								close(stallCh)
								return
							}
						}
					case <-stallCh:
						return
					}
				}
			}()

			// Block until pipeline error, stall, or a requested restart
			select {
			case pipelineErr := <-i.pipeline.ErrorChan():
				log.Printf("Pipeline error: %s", pipelineErr)
			case <-stallCh:
				// Stall detector already logged
			case <-i.liveTailRestart:
				log.Println("Restarting live tail from the DB to replay blocks handled before historical sync finished")
			}

			// Signal stall detector to stop (no-op if it already closed stallCh)
			select {
			case <-stallCh:
				// Already closed
			default:
				close(stallCh)
			}
			<-stallDone

			// Stop the dead pipeline with timeout to prevent hanging forever.
			// pipeline.Stop() can block indefinitely if the underlying connection
			// is in a broken state (the root cause of the zombie bug).
			stopDone := make(chan struct{})
			go func() {
				if stopErr := i.pipeline.Stop(); stopErr != nil {
					log.Printf("Pipeline stop error: %s", stopErr)
				}
				close(stopDone)
			}()
			select {
			case <-stopDone:
				// Clean shutdown
			case <-time.After(5 * time.Second):
				n := atomic.AddInt64(&abandonedPipelines, 1)
				log.Printf("Pipeline stop timed out, abandoning old pipeline (leaked: %d)", n)
			}

			break // break inner host loop, restart from outer loop
		}

		if !connected {
			log.Println("Failed to connect to any host, retrying all in 30s...")
			time.Sleep(30 * time.Second)
		} else {
			log.Println("Pipeline died, restarting in 5s...")
			time.Sleep(5 * time.Second)
		}
	}
}

// handleEvent processes a block event from the adder pipeline (live tail).
func (i *Indexer) handleEvent(evt event.Event) error {
	// Handle rollback: remove forked blocks from DB so they don't become stale intersection points
	if evt.Type == "input.rollback" {
		if rb, ok := evt.Payload.(event.RollbackEvent); ok {
			// Cancel our own minted blocks above the rollback point before anything
			// else, so an in-flight Koios verification can never announce them.
			i.cancelMintsAfterRollback(rb.SlotNumber)

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			n, err := i.store.DeleteBlocksAfterSlot(ctx, rb.SlotNumber)
			cancel()
			if err != nil {
				log.Printf("rollback: failed to delete blocks after slot %d: %v", rb.SlotNumber, err)
			} else if n > 0 {
				log.Printf("rollback to slot %d: removed %d forked blocks from DB", rb.SlotNumber, n)

				// The nonce tracker evolved the removed blocks; rebuild it from
				// the blocks that remain so they stop counting.
				if i.nonceTracker != nil {
					rewindCtx, rewindCancel := context.WithTimeout(context.Background(), 30*time.Second)
					if rewindErr := i.nonceTracker.RewindToSlot(rewindCtx, rb.SlotNumber); rewindErr != nil {
						log.Printf("rollback: failed to rewind nonce to slot %d: %v", rb.SlotNumber, rewindErr)
					}
					rewindCancel()
				}

				// The removed blocks may have included some of this pool's own minted
				// blocks (forked out), which would leave epochBlocks overcounting
				// relative to the post-rollback chain. The blocks table has no issuer
				// column to recompute this locally, so resync from Koios instead —
				// the same source of truth used for lite-mode reconnect resync below.
				// Only needed when blocks were actually deleted; short rollbacks with
				// nothing removed can't have changed the count.
				if rollbackEpoch := SlotToEpoch(rb.SlotNumber, i.networkMagic); rollbackEpoch != i.epoch {
					i.mintMu.Lock()
					i.epoch = rollbackEpoch
					i.mintMu.Unlock()
				}
				if i.koios != nil {
					koiosCtx, koiosCancel := context.WithTimeout(context.Background(), 30*time.Second)
					epoch := koios.EpochNo(i.epoch)
					if eb, ebErr := i.koios.GetPoolBlocks(koiosCtx, koios.PoolID(i.bech32PoolId), &epoch, nil); ebErr == nil && eb.Data != nil {
						n := i.resyncEpochBlocks(eb.Data)
						log.Printf("Resynced epoch block count from Koios after rollback: %d", n)
					}
					koiosCancel()
				}
			}
		}
		return nil
	}

	// Update liveness tracker for stall detection
	atomic.StoreInt64(&i.lastBlockTime, time.Now().Unix())

	// Extract VRF output before JSON marshal (Block field is json:"-")
	var vrfOutput []byte
	var ledgerBlock ledger.Block
	if be, ok := evt.Payload.(event.BlockEvent); ok && be.Block != nil {
		ledgerBlock = be.Block
		if i.leaderlogEnabled {
			vrfOutput = extractVrfOutput(be.Block.Header())
		}
	}

	// Marshal the event to JSON
	data, err := json.Marshal(evt)
	if err != nil {
		log.Printf("error marshalling event, skipping: %v", err)
		return nil
	}

	// Unmarshal the event to get the block event details
	var blockEvent BlockEvent
	err = json.Unmarshal(data, &blockEvent)
	if err != nil {
		log.Printf("error unmarshalling block event, skipping: %v", err)
		return nil
	}

	// Calculate interval using slot number difference (1 slot = 1 second in Shelley+)
	currentSlot := blockEvent.Context.SlotNumber
	if prevSlotNumber == 0 || currentSlot <= prevSlotNumber {
		// prevSlotNumber == 0: first block ever seen.
		// currentSlot <= prevSlotNumber: replayed block after a rollback; subtraction
		// would underflow the uint64 and produce a garbage interval string.
		timeDiffString = "first"
	} else {
		slotDiff := currentSlot - prevSlotNumber
		if slotDiff < 60 {
			timeDiffString = fmt.Sprintf("%ds", slotDiff)
		} else {
			minutes := slotDiff / 60
			seconds := slotDiff % 60
			timeDiffString = fmt.Sprintf("%dm%02ds", minutes, seconds)
		}
	}
	prevSlotNumber = currentSlot
	for {
		seen := atomic.LoadUint64(&i.liveTailSlot)
		if currentSlot <= seen || atomic.CompareAndSwapUint64(&i.liveTailSlot, seen, currentSlot) {
			break
		}
	}

	// Log clean block line: slot, hash, nonce (VRF output)
	vrfHex := ""
	if vrfOutput != nil {
		vrfHex = hex.EncodeToString(vrfOutput)
	}
	log.Printf("[block] slot %d | hash %s | nonce %s | interval %s",
		blockEvent.Context.SlotNumber,
		blockEvent.Payload.BlockHash,
		vrfHex, timeDiffString)

	// Derive epoch from block slot (not wall clock) for correct nonce tracking.
	// Wall clock can disagree at epoch boundaries if a late block arrives after
	// the boundary time, which would misattribute the block's epoch and corrupt
	// nonce evolution and TICKN η_ph (last block hash per epoch).
	blockEpoch := SlotToEpoch(blockEvent.Context.SlotNumber, i.networkMagic)
	if blockEpoch != i.epoch {
		i.mintMu.Lock()
		i.prevEpoch, i.prevEpochBlocks = i.epoch, i.epochBlocks
		i.epoch = blockEpoch
		i.epochBlocks = 0
		i.mintMu.Unlock()
	}

	// Advance pending minted blocks: orphan them on a competing block, start
	// Koios verification once they are deep enough.
	i.observeChainBlock(blockEvent.Context.SlotNumber, blockEvent.Context.BlockNumber, blockEvent.Payload.BlockHash)

	// Track VRF data for nonce evolution (only after historical sync completes,
	// otherwise historical sync and live tail would corrupt the nonce tracker)
	if i.leaderlogEnabled && vrfOutput != nil && atomic.LoadInt32(&i.historicalSyncDone) == 1 {
		i.nonceTracker.ProcessBlock(
			blockEvent.Context.SlotNumber,
			blockEpoch,
			blockEvent.Payload.BlockHash,
			vrfOutput,
		)
		i.checkLeaderlogTrigger(blockEvent.Context.SlotNumber)
	}

	// If the block event is from the pool, queue it for confirmation. Counting
	// and notification happen only once it is confirmBlocks deep and Koios
	// reports it on-chain (see blocknotify.go), so a block that loses a slot
	// battle is never announced. Slots within the replay fence were already
	// counted by an earlier run; queueMint skips them unless this process
	// queued them itself and a reconnect rollback cancelled them.
	if blockEvent.Payload.IssuerVkey == i.poolId {
		fence := atomic.LoadUint64(&i.replayFenceSlot)
		fenced := fence > 0 && blockEvent.Context.SlotNumber <= fence

		blockSizeKB := float64(blockEvent.Payload.BlockBodySize) / 1024
		sizePercentage := (blockSizeKB / fullBlockSize) * 100

		notif := mintNotification{
			PoolName:       i.poolName,
			TxCount:        blockEvent.Payload.TransactionCount,
			SizePercentage: sizePercentage,
			Interval:       timeDiffString,
		}
		if ledgerBlock != nil {
			notif.HasBlock = true
			notif.ScriptTxs, notif.Steps, notif.Mem = blockScriptUsage(ledgerBlock)
			if notif.ScriptTxs > 0 {
				notif.MaxSteps, notif.MaxMem = i.getMaxBlockExUnits(blockEpoch)
			}
			notif.ProtoMinor, notif.HasProto = headerProtoMinor(ledgerBlock.Header())
		}
		if i.queueMint(&pendingMint{
			Slot:        blockEvent.Context.SlotNumber,
			BlockNumber: blockEvent.Context.BlockNumber,
			BlockHash:   blockEvent.Payload.BlockHash,
			BlockEpoch:  blockEpoch,
			base:        notif,
		}, fenced) {
			log.Printf("[MINTED] slot %d | hash %s | txs %d | %.1fKB (%.0f%%) | pending confirmation",
				blockEvent.Context.SlotNumber,
				truncHash(blockEvent.Payload.BlockHash, 16),
				blockEvent.Payload.TransactionCount,
				blockSizeKB, sizePercentage)
		}
	}

	// Send the block event to the WebSocket clients (non-blocking)
	select {
	case broadcast <- blockEvent:
	default:
	}

	return nil
}

// sendMintNotifications posts a confirmed minted block to Telegram and X.
func (i *Indexer) sendMintNotifications(notif mintNotification, blockHash string) {
	// Customize links based on the network magic number
	var cexplorerLink string
	switch i.networkMagic {
	case PreprodNetworkMagic:
		cexplorerLink = "https://preprod.cexplorer.io/block/"
	case PreviewNetworkMagic:
		cexplorerLink = "https://preview.cexplorer.io/block/"
	default:
		cexplorerLink = "https://cexplorer.io/block/"
	}

	tgNotif := notif
	tgNotif.Links = append(tgNotif.Links, "Cexplorer: "+cexplorerLink+blockHash)
	msg := formatMintMessage(tgNotif)

	// Get duck media for notifications
	mediaURL, isGif, mediaErr := i.getDuckMedia()
	if mediaErr != nil {
		log.Printf("failed to fetch duck media: %v", mediaErr)
	}

	// Send Telegram notification if enabled
	if i.telegramEnabled && i.bot != nil {
		channelID, err := strconv.ParseInt(i.telegramChannel, 10, 64)
		if err != nil {
			log.Printf("failed to parse telegram channel ID: %s", err)
		} else {
			chat := &telebot.Chat{ID: channelID}
			sent := false
			if mediaURL != "" {
				if isGif {
					animation := &telebot.Animation{File: telebot.FromURL(mediaURL), Caption: msg}
					if _, err = i.bot.Send(chat, animation); err != nil {
						log.Printf("failed to send Telegram GIF: %s", err)
					} else {
						sent = true
					}
				} else {
					photo := &telebot.Photo{File: telebot.FromURL(mediaURL), Caption: msg}
					if _, err = i.bot.Send(chat, photo); err != nil {
						log.Printf("failed to send Telegram photo: %s", err)
					} else {
						sent = true
					}
				}
			}
			if !sent {
				i.bot.Send(chat, msg)
			}
		}
	}

	// Send tweet if Twitter is enabled (same format as Telegram, minus the
	// pool name line, with a single AdaStat link to stay under 280 chars)
	if i.twitterEnabled {
		xNotif := notif
		xNotif.PoolName = ""
		xNotif.Links = []string{adastatBlockURL(i.networkMagic, blockHash)}
		tweetMsg := formatMintMessage(xNotif)

		if err := i.sendTweet(tweetMsg, mediaURL, isGif); err != nil {
			log.Printf("failed to send tweet: %s", err)
		}
	}
}

// extractVrfOutput extracts VRF output from a ledger.BlockHeader (adder live tail).
func extractVrfOutput(header ledger.BlockHeader) []byte {
	switch h := header.(type) {
	case *conway.ConwayBlockHeader:
		return h.Body.VrfResult.Output
	case *babbage.BabbageBlockHeader:
		return h.Body.VrfResult.Output
	case *alonzo.AlonzoBlockHeader:
		return h.Body.NonceVrf.Output
	case *mary.MaryBlockHeader:
		return h.Body.NonceVrf.Output
	case *allegra.AllegraBlockHeader:
		return h.Body.NonceVrf.Output
	case *shelley.ShelleyBlockHeader:
		return h.Body.NonceVrf.Output
	default:
		log.Printf("Could not extract VRF from header type %T", header)
		return nil
	}
}

func handleConnections(w http.ResponseWriter, r *http.Request) {
	// Upgrade initial GET request to a websocket
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("WebSocket upgrade failed: %v", err)
		return
	}
	// Make sure we close the connection when the function returns
	defer ws.Close()

	// Register our new client
	clientsMutex.Lock()
	clients[ws] = true
	clientsMutex.Unlock()

	defer func() {
		clientsMutex.Lock()
		delete(clients, ws)
		clientsMutex.Unlock()
	}()

	for {
		var msg interface{}
		// Read in a new message as JSON and map it to a Message object
		err := ws.ReadJSON(&msg)
		if err != nil {
			log.Printf("WebSocket read error: %v", err)
			break
		}
		// Send the newly received message to the broadcast channel
		broadcast <- msg
	}
}

// Handle broadcasting the messages to clients
func handleMessages() {
	for {
		// Grab the next message from the broadcast channel
		msg := <-broadcast
		// Send it out to every client that is currently connected
		clientsMutex.RLock()
		for client := range clients {
			err := client.WriteJSON(msg)
			if err != nil {
				log.Printf("WebSocket write error: %v", err)
				client.Close()
				// Remove failed client (need write lock)
				clientsMutex.RUnlock()
				clientsMutex.Lock()
				delete(clients, client)
				clientsMutex.Unlock()
				clientsMutex.RLock()
			}
		}
		clientsMutex.RUnlock()
	}
}

// fetchDuckURL calls the random-d.uk API at the given endpoint and returns
// the media URL and whether it is a GIF.
func fetchDuckURL(endpoint string) (string, bool, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(endpoint)
	if err != nil {
		return "", false, fmt.Errorf("failed to fetch duck media: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("duck API returned status %d", resp.StatusCode)
	}
	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", false, fmt.Errorf("failed to decode duck response: %w", err)
	}
	mediaURL, ok := result["url"].(string)
	if !ok || mediaURL == "" {
		return "", false, fmt.Errorf("no URL in duck API response")
	}
	isGif := strings.HasSuffix(strings.ToLower(mediaURL), ".gif")
	return mediaURL, isGif, nil
}

// getDuckMedia returns a duck media URL and whether it's a GIF.
// Uses customUrl if set, otherwise fetches from random-d.uk based on media setting.
func (i *Indexer) getDuckMedia() (string, bool, error) {
	if i.duckCustomUrl != "" {
		isGif := strings.HasSuffix(strings.ToLower(i.duckCustomUrl), ".gif")
		return i.duckCustomUrl, isGif, nil
	}
	endpoint := i.duckApiUrl
	switch i.duckMedia {
	case "gif":
		endpoint += "?type=gif"
	case "image":
		endpoint += "?type=jpg"
	default: // "both" — randomly pick gif or jpg
		if rand.Intn(2) == 0 {
			endpoint += "?type=gif"
		} else {
			endpoint += "?type=jpg"
		}
	}
	return fetchDuckURL(endpoint)
}

// fetchDuckByType fetches a duck with an explicit type ("gif" or "jpg"), ignoring config.
func (i *Indexer) fetchDuckByType(mediaType string) (string, bool, error) {
	return fetchDuckURL(fmt.Sprintf("%s?type=%s", i.duckApiUrl, mediaType))
}

// Download image from URL to bytes
func downloadImage(imageURL string) ([]byte, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Get(imageURL)
	if err != nil {
		return nil, fmt.Errorf("failed to download image: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to download image: status %d", resp.StatusCode)
	}

	imageData, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read image data: %w", err)
	}

	return imageData, nil
}

// uploadMediaToTwitter uploads media to Twitter using the chunked upload API.
// Returns the media_id string on success, or an error.
func (i *Indexer) uploadMediaToTwitter(mediaBytes []byte, mediaType upload_types.MediaType, mediaCategory upload_types.MediaCategory) (string, error) {
	if !i.twitterEnabled || i.twitterClient == nil {
		return "", fmt.Errorf("twitter client not initialized")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Step 1: Initialize upload
	initInput := &upload_types.InitializeInput{
		MediaType:     mediaType,
		MediaCategory: mediaCategory,
		TotalBytes:    len(mediaBytes),
	}

	initOutput, err := upload.Initialize(ctx, i.twitterClient, initInput)
	if err != nil {
		return "", fmt.Errorf("failed to initialize media upload: %w", err)
	}

	if initOutput.Data.MediaID == "" {
		return "", fmt.Errorf("initialize returned no media ID")
	}

	mediaID := initOutput.Data.MediaID

	// Step 2: Append media data (single chunk for images/GIFs)
	appendInput := &upload_types.AppendInput{
		MediaID:      mediaID,
		Media:        bytes.NewReader(mediaBytes),
		SegmentIndex: 0,
	}

	_, err = upload.Append(ctx, i.twitterClient, appendInput)
	if err != nil {
		return "", fmt.Errorf("failed to append media data: %w", err)
	}

	// Step 3: Finalize upload
	finalizeInput := &upload_types.FinalizeInput{
		MediaID: mediaID,
	}

	finalizeOutput, err := upload.Finalize(ctx, i.twitterClient, finalizeInput)
	if err != nil {
		return "", fmt.Errorf("failed to finalize media upload: %w", err)
	}

	if finalizeOutput.Data.MediaID == "" {
		return "", fmt.Errorf("finalize returned no media ID")
	}

	return finalizeOutput.Data.MediaID, nil
}

// Send tweet with optional media (GIF or image).
// Uses raw OAuth1 HMAC-SHA256 signing against api.x.com to avoid gotwi's
// hardcoded api.twitter.com endpoint (OAuth signature mismatch → 401).
func (i *Indexer) sendTweet(text string, mediaURL string, isGif bool) error {
	if !i.twitterEnabled {
		return nil
	}

	// Build tweet JSON body
	tweetBody := map[string]interface{}{
		"text": text,
	}

	// If media URL is provided, download and upload it via gotwi (uses api.x.com)
	if mediaURL != "" {
		mediaBytes, err := downloadImage(mediaURL)
		if err != nil {
			log.Printf("failed to download media, posting text-only tweet: %v", err)
		} else {
			mediaType := upload_types.MediaTypeJPEG
			mediaCategory := upload_types.MediaCategoryTweetImage
			if isGif {
				mediaType = upload_types.MediaTypeGIF
				mediaCategory = upload_types.MediaCategoryTweetGIF
			}
			mediaID, uploadErr := i.uploadMediaToTwitter(mediaBytes, mediaType, mediaCategory)
			if uploadErr != nil {
				log.Printf("failed to upload media to Twitter, posting text-only tweet: %v", uploadErr)
			} else {
				tweetBody["media"] = map[string]interface{}{
					"media_ids": []string{mediaID},
				}
			}
		}
	}

	bodyJSON, err := json.Marshal(tweetBody)
	if err != nil {
		return fmt.Errorf("marshal tweet body: %w", err)
	}

	// Post tweet with raw OAuth1 signing
	resp, err := i.oauthPost("https://api.x.com/2/tweets", bodyJSON)
	if err != nil {
		return fmt.Errorf("failed to post tweet: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("tweet API returned %d: %s", resp.StatusCode, string(respBody))
	}

	log.Println("Tweet posted successfully")
	return nil
}

// oauthPost signs and sends an OAuth1 HMAC-SHA256 POST request.
func (i *Indexer) oauthPost(endpoint string, body []byte) (*http.Response, error) {
	// Generate nonce and timestamp
	nonceBytes := make([]byte, 16)
	if _, err := crypto_rand.Read(nonceBytes); err != nil {
		return nil, err
	}
	nonce := hex.EncodeToString(nonceBytes)
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)

	// OAuth parameters
	params := map[string]string{
		"oauth_consumer_key":     i.twitterAPIKey,
		"oauth_nonce":            nonce,
		"oauth_signature_method": "HMAC-SHA256",
		"oauth_timestamp":        timestamp,
		"oauth_token":            i.twitterAccessToken,
		"oauth_version":          "1.0",
	}

	// Build sorted parameter string
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var paramParts []string
	for _, k := range keys {
		paramParts = append(paramParts, url.QueryEscape(k)+"="+url.QueryEscape(params[k]))
	}
	paramString := strings.Join(paramParts, "&")

	// Signature base string: METHOD&url&params
	sigBase := "POST&" + url.QueryEscape(endpoint) + "&" + url.QueryEscape(paramString)

	// Signing key: consumer_secret&token_secret
	signingKey := url.QueryEscape(i.twitterAPISecret) + "&" + url.QueryEscape(i.twitterAccessSecret)

	// HMAC-SHA256
	mac := hmac.New(sha256.New, []byte(signingKey))
	mac.Write([]byte(sigBase))
	signature := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	// Build Authorization header
	authHeader := fmt.Sprintf(
		`OAuth oauth_consumer_key="%s",oauth_nonce="%s",oauth_signature="%s",oauth_signature_method="HMAC-SHA256",oauth_timestamp="%s",oauth_token="%s",oauth_version="1.0"`,
		url.QueryEscape(i.twitterAPIKey),
		url.QueryEscape(nonce),
		url.QueryEscape(signature),
		url.QueryEscape(timestamp),
		url.QueryEscape(i.twitterAccessToken),
	)

	req, err := http.NewRequest("POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Content-Type", "application/json")

	return http.DefaultClient.Do(req)
}

// convertToBech32 converts a hex pool ID to bech32 format using gouroboros.
func convertToBech32(hash string) (string, error) {
	bytes, err := hex.DecodeString(hash)
	if err != nil {
		return "", err
	}
	poolId := ledger.NewBlake2b224(bytes)
	return poolId.Bech32("pool"), nil
}

// getEpochProgress returns the percentage progress through the current epoch based on slot position.
func (i *Indexer) getEpochProgress(slot uint64) float64 {
	epochStartSlot := GetEpochStartSlot(i.epoch, i.networkMagic)
	epochLen := GetEpochLength(i.networkMagic)
	if epochLen == 0 || slot < epochStartSlot {
		return 0
	}
	return float64(slot-epochStartSlot) / float64(epochLen) * 100
}

// checkLeaderlogTrigger checks if we should calculate the leader schedule.
// Triggers when slot passes the stability window (60% of epoch = 259200 slots on mainnet).
func (i *Indexer) checkLeaderlogTrigger(slot uint64) {
	epochStartSlot := GetEpochStartSlot(i.epoch, i.networkMagic)
	stabilitySlot := epochStartSlot + StabilityWindowSlots(i.networkMagic)
	pastStability := slot >= stabilitySlot

	// Candidate nonce is now frozen inside ProcessBlock (before nonce evolution)
	// to match ComputeEpochNonce's behavior. No separate FreezeCandidate call needed.

	// Calculate leader schedule for next epoch after stability window
	// Skip during historical sync — nonces aren't available yet
	if !i.isSynced() {
		return
	}
	// Startup grace period — don't auto-trigger immediately after restart
	// to avoid computing schedules from stale/restored nonce state.
	if time.Now().Before(i.leaderlogArmedAt) {
		return
	}
	nextEpoch := i.epoch + 1
	if pastStability {
		i.leaderlogMu.Lock()
		if i.leaderlogCalcing[nextEpoch] {
			i.leaderlogMu.Unlock()
			return
		}
		// Skip if schedule already cached as existing (no DB hit per block)
		if i.scheduleExists[nextEpoch] {
			i.maybeVerifyScheduleNonceLocked(nextEpoch)
			i.leaderlogMu.Unlock()
			return
		}
		// Check DB once per epoch (with timeout), then cache the result.
		// Only set scheduleExists when the nonce is verified to match — if
		// GetFinalNonce errors or returns nil we cannot confirm freshness, so
		// skip caching and retry on the next block.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		existing, err := i.store.GetLeaderSchedule(ctx, nextEpoch)
		cancel()
		if err == nil && existing != nil {
			nonceCtx, nonceCancel := context.WithTimeout(context.Background(), 5*time.Second)
			currentNonce, nonceErr := i.store.GetFinalNonce(nonceCtx, nextEpoch)
			nonceCancel()
			if nonceErr == nil && currentNonce != nil {
				if hex.EncodeToString(currentNonce) == existing.EpochNonce {
					if i.schedulePosted(nextEpoch) {
						i.scheduleExists[nextEpoch] = true
						i.leaderlogMu.Unlock()
						return
					}
					// Dingo mode: computed but held back until Dingo
					// confirms it; fall through to retry the post.
				} else {
					log.Printf("[leaderlog] epoch %d: advance schedule stale (nonce changed) — recomputing", nextEpoch)
				}
			} else {
				// Nonce unavailable — don't cache scheduleExists, retry next block
				i.leaderlogMu.Unlock()
				return
			}
		}
		// Cooldown: don't retry for 15 minutes after a failed attempt
		if failedAt, ok := i.leaderlogFailed[nextEpoch]; ok && time.Since(failedAt) < 15*time.Minute {
			i.leaderlogMu.Unlock()
			return
		}
		i.leaderlogCalcing[nextEpoch] = true
		i.leaderlogMu.Unlock()

		go func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("leaderlog goroutine panic for epoch %d: %v", nextEpoch, r)
					i.leaderlogMu.Lock()
					delete(i.leaderlogCalcing, nextEpoch)
					i.leaderlogFailed[nextEpoch] = time.Now()
					i.leaderlogMu.Unlock()
				}
			}()
			success := i.calculateAndPostLeaderlog(nextEpoch)
			i.leaderlogMu.Lock()
			delete(i.leaderlogCalcing, nextEpoch)
			if !success {
				i.leaderlogFailed[nextEpoch] = time.Now()
			} else {
				delete(i.leaderlogFailed, nextEpoch)
				i.scheduleExists[nextEpoch] = true
			}
			i.leaderlogMu.Unlock()
		}()
	}

	// Catch-up: if the CURRENT epoch's schedule was never computed (nonce was
	// unavailable during the previous epoch's stability window), attempt it now.
	// This runs unconditionally so it also fires when we're already past the
	// stability window for nextEpoch and curEpoch was still skipped.
	// Koios publishes the nonce once an epoch starts, so this should succeed.
	curEpoch := i.epoch
	i.leaderlogMu.Lock()
	if i.leaderlogCalcing[curEpoch] || i.scheduleExists[curEpoch] {
		if i.scheduleExists[curEpoch] {
			i.maybeVerifyScheduleNonceLocked(curEpoch)
		}
		i.leaderlogMu.Unlock()
		return
	}
	if failedAt, ok := i.leaderlogFailed[curEpoch]; ok && time.Since(failedAt) < 15*time.Minute {
		i.leaderlogMu.Unlock()
		return
	}
	catchCtx, catchCancel := context.WithTimeout(context.Background(), 5*time.Second)
	existingSched, catchErr := i.store.GetLeaderSchedule(catchCtx, curEpoch)
	catchCancel()
	if catchErr == nil && existingSched != nil {
		nonceCtx, nonceCancel := context.WithTimeout(context.Background(), 5*time.Second)
		currentNonce, nonceErr := i.store.GetFinalNonce(nonceCtx, curEpoch)
		nonceCancel()
		if nonceErr == nil && currentNonce != nil {
			if hex.EncodeToString(currentNonce) == existingSched.EpochNonce {
				if i.schedulePosted(curEpoch) {
					i.scheduleExists[curEpoch] = true
					i.leaderlogMu.Unlock()
					return
				}
			} else {
				log.Printf("[leaderlog] epoch %d: catch-up schedule stale (nonce changed) — recomputing", curEpoch)
			}
		} else {
			// Nonce unavailable — don't cache scheduleExists, retry next block
			i.leaderlogMu.Unlock()
			return
		}
	}
	i.leaderlogCalcing[curEpoch] = true
	i.leaderlogMu.Unlock()

	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("leaderlog goroutine panic for epoch %d: %v", curEpoch, r)
				i.leaderlogMu.Lock()
				delete(i.leaderlogCalcing, curEpoch)
				i.leaderlogFailed[curEpoch] = time.Now()
				i.leaderlogMu.Unlock()
			}
		}()
		log.Printf("[leaderlog] catch-up: computing missed schedule for current epoch %d", curEpoch)
		success := i.calculateAndPostLeaderlog(curEpoch)
		i.leaderlogMu.Lock()
		delete(i.leaderlogCalcing, curEpoch)
		if !success {
			i.leaderlogFailed[curEpoch] = time.Now()
		} else {
			delete(i.leaderlogFailed, curEpoch)
			i.scheduleExists[curEpoch] = true
		}
		i.leaderlogMu.Unlock()
	}()
}

// scheduleNonceVerifyInterval is how often an unconfirmed schedule's nonce is
// checked against Koios.
const scheduleNonceVerifyInterval = 10 * time.Minute

// maybeVerifyScheduleNonceLocked starts a Koios check of epoch's schedule
// nonce unless it is already confirmed or was checked recently. Callers hold
// i.leaderlogMu.
func (i *Indexer) maybeVerifyScheduleNonceLocked(epoch int) {
	if i.nonceTracker == nil || i.nonceVerified[epoch] {
		return
	}
	if i.nonceVerifyAt == nil {
		i.nonceVerifyAt = make(map[int]time.Time)
	}
	if time.Since(i.nonceVerifyAt[epoch]) < scheduleNonceVerifyInterval {
		return
	}
	i.nonceVerifyAt[epoch] = time.Now()
	go i.verifyScheduleNonce(epoch)
}

// verifyScheduleNonce checks the nonce a stored schedule was computed from
// against Koios. The next epoch's schedule is computed before Koios publishes
// that epoch's nonce, from this process's own evolving-nonce state, and a gap
// in the local block history makes that nonce wrong. Once Koios publishes, its
// nonce wins: a mismatch replaces the stored nonce and marks the schedule
// stale, and checkLeaderlogTrigger then recomputes and reposts it. Until
// Koios publishes, nothing changes and the check repeats later.
func (i *Indexer) verifyScheduleNonce(epoch int) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	koiosNonce, err := i.nonceTracker.fetchNonceFromKoios(ctx, epoch)
	if err != nil {
		return
	}
	stored, err := i.store.GetFinalNonce(ctx, epoch)
	if err != nil {
		log.Printf("[leaderlog] epoch %d: reading stored nonce for Koios check: %v", epoch, err)
		return
	}

	corrected := false
	if !bytes.Equal(stored, koiosNonce) {
		log.Printf("[leaderlog] epoch %d: stored nonce %x disagrees with Koios %x — using Koios and reposting the schedule",
			epoch, stored, koiosNonce)
		if err := i.store.SetFinalNonce(ctx, epoch, koiosNonce, "koios"); err != nil {
			log.Printf("[leaderlog] epoch %d: storing Koios nonce: %v", epoch, err)
			return
		}
		corrected = true
	}

	i.leaderlogMu.Lock()
	defer i.leaderlogMu.Unlock()
	if i.nonceVerified == nil {
		i.nonceVerified = make(map[int]bool)
	}
	i.nonceVerified[epoch] = true
	if corrected {
		delete(i.scheduleExists, epoch)
	}
}

// queryStakeForLeaderlog retrieves pool and total stake for the given target epoch.
// Tries NtC first with the appropriate mark/set/go snapshot, then falls back to Koios.
// This is the single authoritative stake-fetch path for all leaderlog calculations.
// NtC timeout is intentionally short (30s) because NtC is known to time out in some
// deployments; Koios fallback covers the gap without stalling the leaderlog trigger.
func (i *Indexer) queryStakeForLeaderlog(ctx context.Context, targetEpoch int) (poolStake, totalStake uint64, err error) {
	curEpoch := i.getCurrentEpoch()

	// Try NtC if within mark/set/go snapshot range
	if i.nodeQuery != nil {
		var snap SnapshotType
		ntcAvailable := true
		switch targetEpoch {
		case curEpoch + 1:
			snap = SnapshotMark
		case curEpoch:
			snap = SnapshotSet
		case curEpoch - 1:
			snap = SnapshotGo
		default:
			ntcAvailable = false
		}
		if ntcAvailable {
			ntcCtx, ntcCancel := context.WithTimeout(ctx, 30*time.Second)
			snapshots, snapErr := i.nodeQuery.QueryPoolStakeSnapshots(ntcCtx, i.bech32PoolId)
			ntcCancel()
			if snapErr != nil {
				log.Printf("NtC stake query for epoch %d failed: %v", targetEpoch, snapErr)
			} else {
				switch snap {
				case SnapshotMark:
					poolStake, totalStake = snapshots.PoolStakeMark, snapshots.TotalStakeMark
				case SnapshotSet:
					poolStake, totalStake = snapshots.PoolStakeSet, snapshots.TotalStakeSet
				case SnapshotGo:
					poolStake, totalStake = snapshots.PoolStakeGo, snapshots.TotalStakeGo
				}
				if poolStake > 0 {
					return poolStake, totalStake, nil
				}
			}
		}
	}

	// Koios fallback: active stake is specific to targetEpoch, so no other
	// epoch's data is a valid substitute (see #131) — only an exact match is used.
	if i.koios != nil {
		epochNo := koios.EpochNo(targetEpoch)
		poolHist, histErr := i.koios.GetPoolHistory(ctx, koios.PoolID(i.bech32PoolId), &epochNo, nil)
		if histErr == nil && len(poolHist.Data) > 0 {
			candidatePoolStake := uint64(poolHist.Data[0].ActiveStake.IntPart())
			epochInfo, infoErr := i.koios.GetEpochInfo(ctx, &epochNo, nil)
			if infoErr == nil && len(epochInfo.Data) > 0 {
				return candidatePoolStake, uint64(epochInfo.Data[0].ActiveStake.IntPart()), nil
			}
		}
	}

	return 0, 0, fmt.Errorf("no stake data available for epoch %d from NtC or Koios", targetEpoch)
}

// calculateAndPostLeaderlog calculates the leader schedule and posts to Telegram.
// Returns true on success, false on failure (used for cooldown tracking).
func (i *Indexer) calculateAndPostLeaderlog(epoch int) bool {
	log.Printf("Calculating leader schedule for epoch %d...", epoch)

	// Wait a bit for data to settle
	time.Sleep(30 * time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	// Get epoch nonce (local first, Koios fallback)
	// epoch_nonces table stores final_nonce indexed to the epoch it's used for
	epochNonce, err := i.nonceTracker.GetNonceForEpoch(epoch)
	if err != nil {
		log.Printf("Failed to get nonce for epoch %d: %v", epoch, err)
		return false
	}

	// Dingo mode: a schedule already computed from this nonce is waiting for
	// Dingo to confirm it; check it again instead of recomputing.
	if i.dingoURL != "" {
		if stored, sErr := i.store.GetLeaderSchedule(ctx, epoch); sErr == nil && stored != nil &&
			stored.EpochNonce == hex.EncodeToString(epochNonce) {
			return i.confirmAndPostLeaderlog(ctx, stored)
		}
	}

	// Get pool + network stake via the shared helper (NtC mark snapshot first, Koios fallback)
	poolStake, totalStake, stakeErr := i.queryStakeForLeaderlog(ctx, epoch)
	if stakeErr != nil {
		log.Printf("No stake data available for epoch %d: %v", epoch, stakeErr)
		return false
	}

	// Calculate schedule
	epochLength := GetEpochLength(i.networkMagic)
	epochStartSlot := GetEpochStartSlot(epoch, i.networkMagic)
	slotToTimeFn := makeSlotToTime(i.networkMagic)

	schedule, err := CalculateLeaderSchedule(
		epoch, epochNonce, i.vrfKey,
		poolStake, totalStake,
		epochLength, epochStartSlot, slotToTimeFn,
	)
	if err != nil {
		log.Printf("Failed to calculate leader schedule for epoch %d: %v", epoch, err)
		return false
	}

	log.Printf("Epoch %d: %d slots assigned (expected %.2f)",
		epoch, len(schedule.AssignedSlots), schedule.IdealSlots)

	// A schedule already posted for this epoch is being replaced because its
	// nonce changed; say so, so the earlier post is not mistaken for current.
	reposting := i.store.IsSchedulePosted(ctx, epoch)

	// Store in database
	if err := i.store.InsertLeaderSchedule(ctx, schedule); err != nil {
		log.Printf("Failed to store leader schedule: %v", err)
	}

	if i.dingoURL != "" {
		return i.confirmAndPostLeaderlog(ctx, schedule)
	}

	// Post to Telegram if enabled
	if i.telegramEnabled && i.bot != nil {
		msg := FormatScheduleForTelegram(schedule, i.poolName, i.leaderlogTZ, i.leaderlogTimeFormat)
		if reposting {
			msg = fmt.Sprintf("⚠️ Corrected leader schedule for epoch %d (epoch nonce updated); it replaces the earlier post.\n\n", epoch) + msg
		}

		channelID, err := strconv.ParseInt(i.telegramChannel, 10, 64)
		if err != nil {
			log.Printf("Failed to parse telegram channel ID: %v", err)
			return false
		}

		chat := &telebot.Chat{ID: channelID}
		// Telegram messages are limited to 4096 characters
		for len(msg) > 0 {
			chunk := msg
			if len(chunk) > 4096 {
				// Split at last newline before 4096
				cut := 4096
				for cut > 0 && chunk[cut-1] != '\n' {
					cut--
				}
				if cut == 0 {
					cut = 4096
				}
				chunk = msg[:cut]
				msg = msg[cut:]
			} else {
				msg = ""
			}
			if _, sendErr := i.bot.Send(chat, chunk); sendErr != nil {
				log.Printf("Failed to send leaderlog to Telegram: %v", sendErr)
				return false
			}
		}
	}

	// Mark as posted
	if err := i.store.MarkSchedulePosted(ctx, epoch); err != nil {
		log.Printf("Failed to mark schedule as posted: %v", err)
	}

	log.Printf("Leader schedule for epoch %d posted", epoch)
	return true
}

// schedulePosted reports whether epoch's stored schedule counts as handled:
// always without Dingo, and only once posted in Dingo mode, where a computed
// schedule waits unposted until Dingo confirms it.
func (i *Indexer) schedulePosted(epoch int) bool {
	if i.dingoURL == "" {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return i.store.IsSchedulePosted(ctx, epoch)
}

// confirmAndPostLeaderlog posts a stored schedule once Dingo confirms it
// (Dingo mode). Nothing reaches Telegram before that: an unconfirmed or
// mismatched schedule returns false so the trigger retries after its
// cooldown, and the mismatch is logged with duckBot's inputs. A schedule for
// an epoch that was already posted is never posted again; a changed one is
// only logged.
func (i *Indexer) confirmAndPostLeaderlog(ctx context.Context, schedule *LeaderSchedule) bool {
	epoch := schedule.Epoch
	if err := i.confirmScheduleWithDingo(ctx, schedule); err != nil {
		log.Printf("[leaderlog] epoch %d: holding the schedule back: %v", epoch, err)
		return false
	}
	if i.store.IsSchedulePosted(ctx, epoch) {
		log.Printf("[leaderlog] epoch %d: schedule already posted; the confirmed schedule is stored, not reposted", epoch)
		return true
	}
	if i.telegramEnabled && i.bot != nil {
		channelID, err := strconv.ParseInt(i.telegramChannel, 10, 64)
		if err != nil {
			log.Printf("Failed to parse telegram channel ID: %v", err)
			return false
		}
		msg := FormatScheduleForTelegram(schedule, i.poolName, i.leaderlogTZ, i.leaderlogTimeFormat)
		if !i.sendLongMessage(&telebot.Chat{ID: channelID}, msg) {
			return false
		}
	}
	if err := i.store.MarkSchedulePosted(ctx, epoch); err != nil {
		log.Printf("Failed to mark schedule as posted: %v", err)
	}
	log.Printf("Leader schedule for epoch %d posted (confirmed by Dingo)", epoch)
	return true
}

// sendLongMessage sends msg to chat, split at newlines into Telegram's
// 4096-character limit. It reports whether every chunk was sent.
func (i *Indexer) sendLongMessage(chat *telebot.Chat, msg string) bool {
	for len(msg) > 0 {
		chunk := msg
		if len(chunk) > 4096 {
			cut := 4096
			for cut > 0 && chunk[cut-1] != '\n' {
				cut--
			}
			if cut == 0 {
				cut = 4096
			}
			chunk = msg[:cut]
			msg = msg[cut:]
		} else {
			msg = ""
		}
		if _, err := i.bot.Send(chat, chunk); err != nil {
			log.Printf("Failed to send leaderlog to Telegram: %v", err)
			return false
		}
	}
	return true
}

// backfillSchedules calculates leader schedules for all historical epochs
// that have a computed nonce but no schedule yet. Uses Koios for historical
// stake data. This is a long-running one-shot operation.
func (i *Indexer) backfillSchedules(ctx context.Context) error {
	start := time.Now()
	log.Println("╔══════════════════════════════════════════════════════════════╗")
	log.Println("║              SCHEDULE HISTORY BACKFILL                       ║")
	log.Println("╚══════════════════════════════════════════════════════════════╝")

	epochLength := GetEpochLength(i.networkMagic)
	slotToTimeFn := makeSlotToTime(i.networkMagic)

	shelleyStart := ShelleyStartEpoch
	if i.networkMagic == PreprodNetworkMagic {
		shelleyStart = PreprodShelleyStartEpoch
	}

	// Find the range of epochs with nonces
	computed := 0
	skipped := 0
	failed := 0

	for epoch := shelleyStart + 1; epoch <= i.epoch; epoch++ {
		// Check if schedule already exists
		existing, _ := i.store.GetLeaderSchedule(ctx, epoch)
		if existing != nil {
			skipped++
			continue
		}

		// Get nonce for this epoch (epoch_nonces[N].final_nonce = nonce FOR epoch N)
		nonce, err := i.store.GetFinalNonce(ctx, epoch)
		if err != nil || nonce == nil {
			continue // no nonce available for this epoch
		}

		// Get historical stake from Koios pool_history
		var poolStake, totalStake uint64
		epochNo := koios.EpochNo(epoch)
		poolHist, histErr := i.koios.GetPoolHistory(ctx, koios.PoolID(i.bech32PoolId), &epochNo, nil)
		if histErr != nil || len(poolHist.Data) == 0 {
			// Try adjacent epochs
			for _, tryEpoch := range []int{epoch - 1, epoch + 1} {
				tryNo := koios.EpochNo(tryEpoch)
				ph, e := i.koios.GetPoolHistory(ctx, koios.PoolID(i.bech32PoolId), &tryNo, nil)
				if e == nil && len(ph.Data) > 0 {
					poolStake = uint64(ph.Data[0].ActiveStake.IntPart())
					break
				}
			}
		} else {
			poolStake = uint64(poolHist.Data[0].ActiveStake.IntPart())
		}

		if poolStake == 0 {
			failed++
			continue
		}

		// Get total active stake from epoch_info
		epochInfo, infoErr := i.koios.GetEpochInfo(ctx, &epochNo, nil)
		if infoErr != nil || len(epochInfo.Data) == 0 {
			failed++
			continue
		}
		totalStake = uint64(epochInfo.Data[0].ActiveStake.IntPart())
		if totalStake == 0 {
			failed++
			continue
		}

		// Calculate schedule
		epochStartSlot := GetEpochStartSlot(epoch, i.networkMagic)
		schedule, calcErr := CalculateLeaderSchedule(
			epoch, nonce, i.vrfKey,
			poolStake, totalStake,
			epochLength, epochStartSlot, slotToTimeFn,
		)
		if calcErr != nil {
			log.Printf("Schedule backfill: epoch %d calc failed: %v", epoch, calcErr)
			failed++
			continue
		}

		// Compute performance: actual blocks forged / assigned slots
		forgedSlots, _ := i.store.GetForgedSlots(ctx, epoch)
		if len(schedule.AssignedSlots) > 0 {
			schedule.Performance = float64(len(forgedSlots)) / float64(len(schedule.AssignedSlots)) * 100
		}

		if err := i.store.InsertLeaderSchedule(ctx, schedule); err != nil {
			log.Printf("Schedule backfill: epoch %d store failed: %v", epoch, err)
			failed++
			continue
		}

		computed++
		log.Printf("Schedule backfill: epoch %d — %d assigned, %d forged (%.0f%% perf)",
			epoch, len(schedule.AssignedSlots), len(forgedSlots), schedule.Performance)

		// Rate limit Koios calls
		time.Sleep(100 * time.Millisecond)
	}

	log.Printf("Schedule backfill complete in %v: %d computed, %d skipped, %d failed",
		time.Since(start).Round(time.Second), computed, skipped, failed)
	return nil
}

// buildLeaderlogHistory classifies every assigned leader slot as forged, battle, or missed.
// Runs as a slow background job: 1 Koios call per second, sequential epoch processing.
// Fully resumable — skips epochs already classified.
func (i *Indexer) buildLeaderlogHistory(ctx context.Context) error {
	start := time.Now()
	log.Println("[history] Starting leaderlog history classification...")

	// Determine start epoch: we only implement CPraos (Babbage+), so skip TPraos eras.
	// Babbage HFC on mainnet = epoch 365, preprod = epoch 12.
	babbageStart := BabbageStartEpoch
	if i.networkMagic == PreprodNetworkMagic {
		babbageStart = PreprodBabbageStartEpoch
	}

	regEpoch, err := fetchPoolRegistrationEpoch(ctx, koiosRESTBase(i.networkMagic), i.bech32PoolId)
	if err != nil {
		return fmt.Errorf("fetching pool registration epoch: %w", err)
	}
	startEpoch := max(regEpoch+2, babbageStart) // CPraos only
	endEpoch := i.epoch - 1                     // don't classify live epoch

	log.Printf("[history] Pool registered epoch %d, CPraos from epoch %d, classifying epochs %d-%d",
		regEpoch, babbageStart, startEpoch, endEpoch)

	// Clean up any bad pre-CPraos data from previous runs
	if cleaned, err := i.store.DeleteSlotOutcomesBefore(ctx, startEpoch); err == nil && cleaned > 0 {
		log.Printf("[history] Cleaned %d invalid pre-CPraos slot outcomes", cleaned)
	}

	epochLength := GetEpochLength(i.networkMagic)
	slotToTimeFn := makeSlotToTime(i.networkMagic)

	var computed, skipped, failed int
	var totalForged, totalBattles, totalMissed int

	for epoch := startEpoch; epoch <= endEpoch; epoch++ {
		// Check for context cancellation (pod shutdown)
		select {
		case <-ctx.Done():
			log.Printf("[history] Cancelled after %d epochs", computed)
			return ctx.Err()
		default:
		}

		// Skip already classified epochs
		if i.store.IsEpochClassified(ctx, epoch) {
			skipped++
			continue
		}

		// Get or compute leader schedule
		schedule, _ := i.store.GetLeaderSchedule(ctx, epoch)
		if schedule == nil {
			// Need to compute — get nonce and stake
			nonce, nErr := i.store.GetFinalNonce(ctx, epoch)
			if nErr != nil || nonce == nil {
				// Try Koios fallback for nonce
				nonce, nErr = i.nonceTracker.fetchNonceFromKoios(ctx, epoch)
				if nErr != nil {
					log.Printf("[history] epoch %d: nonce unavailable: %v", epoch, nErr)
					failed++
					continue
				}
				time.Sleep(time.Second)
			}

			poolStake, psErr := fetchPoolStakeFromKoios(ctx, koiosRESTBase(i.networkMagic), i.bech32PoolId, epoch)
			if psErr != nil {
				log.Printf("[history] epoch %d: pool stake failed: %v", epoch, psErr)
				failed++
				continue
			}
			time.Sleep(time.Second)

			totalStake, tsErr := fetchTotalStakeFromKoios(ctx, koiosRESTBase(i.networkMagic), epoch)
			if tsErr != nil {
				log.Printf("[history] epoch %d: total stake failed: %v", epoch, tsErr)
				failed++
				continue
			}
			time.Sleep(time.Second)

			epochStartSlot := GetEpochStartSlot(epoch, i.networkMagic)
			schedule, err = CalculateLeaderSchedule(
				epoch, nonce, i.vrfKey,
				poolStake, totalStake,
				epochLength, epochStartSlot, slotToTimeFn,
			)
			if err != nil {
				log.Printf("[history] epoch %d: schedule calc failed: %v", epoch, err)
				failed++
				continue
			}

			if storeErr := i.store.InsertLeaderSchedule(ctx, schedule); storeErr != nil {
				log.Printf("[history] epoch %d: store schedule failed: %v", epoch, storeErr)
			}
		}

		// No assigned slots — mark classified and move on
		if len(schedule.AssignedSlots) == 0 {
			i.store.MarkEpochClassified(ctx, epoch)
			computed++
			continue
		}

		// Get OUR pool's forged slots from Koios (local blocks table has all
		// pools' blocks, so it can't distinguish our forges from others')
		forgedSet, fErr := fetchPoolForgedSlots(ctx, koiosRESTBase(i.networkMagic), i.bech32PoolId, epoch)
		if fErr != nil {
			log.Printf("[history] epoch %d: pool forged slots failed: %v", epoch, fErr)
			forgedSet = make(map[uint64]bool)
		}
		time.Sleep(time.Second)

		// Classify each assigned slot
		outcomes := make([]SlotOutcome, 0, len(schedule.AssignedSlots))
		epochForged, epochBattles, epochMissed := 0, 0, 0

		for _, slot := range schedule.AssignedSlots {
			if forgedSet[slot.Slot] {
				outcomes = append(outcomes, SlotOutcome{
					Epoch: epoch, Slot: slot.Slot, Outcome: "forged",
				})
				epochForged++
				continue
			}

			// Not forged — check local blocks table for slot battle vs missed
			hasBlock, _ := i.store.HasBlockAtSlot(ctx, slot.Slot)
			if hasBlock {
				// Another pool forged at this slot — slot battle
				outcomes = append(outcomes, SlotOutcome{
					Epoch: epoch, Slot: slot.Slot, Outcome: "battle",
				})
				epochBattles++
			} else {
				// No block at this slot — true miss
				outcomes = append(outcomes, SlotOutcome{
					Epoch: epoch, Slot: slot.Slot, Outcome: "missed",
				})
				epochMissed++
			}
		}

		// Persist outcomes
		if err := i.store.UpsertSlotOutcomes(ctx, epoch, outcomes); err != nil {
			log.Printf("[history] epoch %d: store outcomes failed: %v", epoch, err)
			failed++
			continue
		}
		i.store.MarkEpochClassified(ctx, epoch)

		totalForged += epochForged
		totalBattles += epochBattles
		totalMissed += epochMissed
		computed++

		log.Printf("[history] epoch %d: %d forged, %d battles, %d missed (%d/%d done)",
			epoch, epochForged, epochBattles, epochMissed, computed+skipped, endEpoch-startEpoch+1)
	}

	totalAssigned := totalForged + totalBattles + totalMissed
	log.Printf("[history] Complete in %v: %d epochs (%d computed, %d skipped, %d failed)",
		time.Since(start).Round(time.Second), endEpoch-startEpoch+1, computed, skipped, failed)
	log.Printf("[history] Slots: %d assigned, %d forged (%.1f%%), %d battles (%.1f%%), %d missed (%.1f%%)",
		totalAssigned, totalForged, pct(totalForged, totalAssigned),
		totalBattles, pct(totalBattles, totalAssigned),
		totalMissed, pct(totalMissed, totalAssigned))
	return nil
}

func pct(n, total int) float64 {
	if total == 0 {
		return 0
	}
	return float64(n) / float64(total) * 100
}

// koiosHTTPClient is a shared HTTP client with a 30-second timeout for Koios REST calls.
var koiosHTTPClient = &http.Client{Timeout: 30 * time.Second}

// koiosGetWithRetry performs a GET request to Koios with retry on 429/503.
// Retries up to 5 times with exponential backoff (5s, 10s, 20s, 40s, 60s).
func koiosGetWithRetry(ctx context.Context, url string) ([]byte, error) {
	backoff := 5 * time.Second
	for attempt := 0; attempt < 5; attempt++ {
		req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
		if err != nil {
			return nil, fmt.Errorf("creating request: %w", err)
		}
		resp, err := koiosHTTPClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("koios HTTP request: %w", err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("reading response: %w", err)
		}
		if resp.StatusCode == 200 {
			return body, nil
		}
		if resp.StatusCode == 429 || resp.StatusCode == 503 {
			log.Printf("[history] Koios %d, retrying in %v (attempt %d/5)", resp.StatusCode, backoff, attempt+1)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 60*time.Second)
			continue
		}
		return nil, fmt.Errorf("koios returned %d: %s", resp.StatusCode, string(body))
	}
	return nil, fmt.Errorf("koios request failed after 5 retries: %s", url)
}

// fetchPoolRegistrationEpoch queries Koios for the earliest pool registration epoch.
func fetchPoolRegistrationEpoch(ctx context.Context, baseURL, bech32PoolId string) (int, error) {
	url := fmt.Sprintf(baseURL+"/pool_updates?_pool_bech32=%s&order=active_epoch_no.asc&limit=1", bech32PoolId)
	body, err := koiosGetWithRetry(ctx, url)
	if err != nil {
		return 0, err
	}

	var result []struct {
		ActiveEpochNo int `json:"active_epoch_no"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return 0, fmt.Errorf("parsing response: %w", err)
	}
	if len(result) == 0 {
		return 0, fmt.Errorf("no pool registrations found")
	}

	return result[0].ActiveEpochNo, nil
}

// fetchPoolStakeFromKoios returns the pool's active stake for the given epoch via Koios REST API.
func fetchPoolStakeFromKoios(ctx context.Context, baseURL, bech32PoolId string, epoch int) (uint64, error) {
	url := fmt.Sprintf(baseURL+"/pool_history?_pool_bech32=%s&_epoch_no=%d&select=active_stake", bech32PoolId, epoch)
	body, err := koiosGetWithRetry(ctx, url)
	if err != nil {
		return 0, err
	}
	var result []struct {
		ActiveStake json.Number `json:"active_stake"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return 0, fmt.Errorf("parsing response: %w", err)
	}
	if len(result) == 0 {
		return 0, fmt.Errorf("no pool history for epoch %d", epoch)
	}
	stake, err := result[0].ActiveStake.Int64()
	if err != nil {
		return 0, fmt.Errorf("parsing stake: %w", err)
	}
	return uint64(stake), nil
}

// fetchTotalStakeFromKoios returns the total network active stake for the given epoch via Koios REST API.
func fetchTotalStakeFromKoios(ctx context.Context, baseURL string, epoch int) (uint64, error) {
	url := fmt.Sprintf(baseURL+"/epoch_info?_epoch_no=%d&select=active_stake", epoch)
	body, err := koiosGetWithRetry(ctx, url)
	if err != nil {
		return 0, err
	}
	var result []struct {
		ActiveStake json.Number `json:"active_stake"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return 0, fmt.Errorf("parsing response: %w", err)
	}
	if len(result) == 0 {
		return 0, fmt.Errorf("no epoch info for epoch %d", epoch)
	}
	stake, err := result[0].ActiveStake.Int64()
	if err != nil {
		return 0, fmt.Errorf("parsing stake: %w", err)
	}
	return uint64(stake), nil
}

// fetchPoolForgedSlots returns the set of absolute slots where the pool forged a block in the given epoch.
func fetchPoolForgedSlots(ctx context.Context, baseURL, bech32PoolId string, epoch int) (map[uint64]bool, error) {
	url := fmt.Sprintf(baseURL+"/pool_blocks?_pool_bech32=%s&_epoch_no=%d&select=abs_slot", bech32PoolId, epoch)
	body, err := koiosGetWithRetry(ctx, url)
	if err != nil {
		return nil, err
	}
	var result []struct {
		AbsSlot uint64 `json:"abs_slot"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("parsing response: %w", err)
	}
	forged := make(map[uint64]bool)
	for _, b := range result {
		forged[b.AbsSlot] = true
	}
	return forged, nil
}

// makeSlotToTime returns a function that converts a slot number to a time.Time.
func makeSlotToTime(networkMagic int) func(uint64) time.Time {
	shelleyStart, _ := time.Parse(time.RFC3339, ShelleyEpochStart)

	// Byron-Shelley boundary slot count
	byronSlots := uint64(ShelleyStartEpoch) * ByronEpochLength // mainnet: 4492800

	switch networkMagic {
	case MainnetNetworkMagic:
		return func(slot uint64) time.Time {
			if slot < byronSlots {
				return shelleyStart.Add(-time.Duration(byronSlots-slot) * 20 * time.Second)
			}
			return shelleyStart.Add(time.Duration(slot-byronSlots) * time.Second)
		}

	case PreprodNetworkMagic:
		genesis, _ := time.Parse(time.RFC3339, "2022-06-01T00:00:00Z")
		preprodByronSlots := uint64(PreprodShelleyStartEpoch) * ByronEpochLength // 86400
		return func(slot uint64) time.Time {
			if slot < preprodByronSlots {
				return genesis.Add(time.Duration(slot) * 20 * time.Second)
			}
			byronDuration := time.Duration(preprodByronSlots) * 20 * time.Second
			shelleySlots := slot - preprodByronSlots
			return genesis.Add(byronDuration + time.Duration(shelleySlots)*time.Second)
		}

	case PreviewNetworkMagic:
		genesis, _ := time.Parse(time.RFC3339, "2022-10-25T00:00:00Z")
		return func(slot uint64) time.Time {
			return genesis.Add(time.Duration(slot) * time.Second)
		}

	default:
		return func(slot uint64) time.Time {
			return shelleyStart.Add(time.Duration(slot) * time.Second)
		}
	}
}

// formatNumber formats an integer with comma separators (e.g., 1234567 -> "1,234,567").
// truncHash returns the first n characters of a hex string.
func truncHash(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func formatNumber(n int64) string {
	if n < 0 {
		return "-" + formatNumber(-n)
	}
	s := strconv.FormatInt(n, 10)
	if len(s) <= 3 {
		return s
	}

	result := make([]byte, 0, len(s)+(len(s)-1)/3)
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			result = append(result, ',')
		}
		result = append(result, byte(c))
	}
	return string(result)
}

// formatADA converts lovelace to ADA with comma-separated whole part and 2 decimal places.
func formatADA(lovelace uint64) string {
	whole := lovelace / 1_000_000
	frac := lovelace % 1_000_000
	return fmt.Sprintf("%s.%02d", formatNumber(int64(whole)), frac/10_000)
}

// envOrConfig returns the value of the environment variable if set,
// otherwise falls back to the viper config key.
func envOrConfig(envKey, viperKey string) string {
	if v := os.Getenv(envKey); v != "" {
		return v
	}
	return viper.GetString(viperKey)
}

// Main function to start goduckbot
func main() {
	// CLI subcommand dispatch — runs and exits if a subcommand is given
	if len(os.Args) > 1 {
		os.Exit(runCLI(os.Args[1:]))
	}

	// Configure websocket route and start broadcast handler BEFORE Start()
	// (Start blocks in full mode; broadcast channel must be drained)
	http.HandleFunc("/ws", handleConnections)
	go handleMessages()
	go func() {
		log.Println("http server started on :8081")
		if err := http.ListenAndServe("localhost:8081", nil); err != nil {
			log.Printf("ListenAndServe: %s", err)
		}
	}()

	// Start the indexer (blocks in full mode until sync + live tail complete)
	if err := globalIndexer.Start(); err != nil {
		log.Fatalf("failed to start: %s", err)
	}

	// Wait for all goroutines to finish before exiting
	globalIndexer.wg.Wait()
}
