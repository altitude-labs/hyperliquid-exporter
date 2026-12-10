package monitors

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/validaoxyz/hyperliquid-exporter/internal/config"
	"github.com/validaoxyz/hyperliquid-exporter/internal/logger"
	"github.com/validaoxyz/hyperliquid-exporter/internal/metrics"
	"github.com/validaoxyz/hyperliquid-exporter/internal/utils"
)

const (
	// mempoolInclusionPollInterval is how often replica_cmds is tailed and
	// the tracker swept.
	mempoolInclusionPollInterval = time.Second
	// mempoolInclusionBlockGrace is how long an included bundle waits for
	// its mempool record before counting as not_seen. Must exceed
	// mempoolTxsPollInterval so polling order never fakes a miss.
	mempoolInclusionBlockGrace = 30 * time.Second
	// mempoolInclusionRetention is how long a mempool tx may stay
	// unincluded before counting as expired.
	mempoolInclusionRetention = 2 * time.Minute
	// mempoolInclusionStaleAfter marks block data unavailable when no
	// block was read for this long.
	mempoolInclusionStaleAfter = 30 * time.Second
	// mempoolInclusionWarmup skips blocks whose bundles may have reached
	// the mempool before the exporter started tailing it.
	mempoolInclusionWarmup = 30 * time.Second
	// mempoolInclusionMaxEntries caps each tracker map to bound memory if
	// one side stops flowing.
	mempoolInclusionMaxEntries = 1_000_000
)

// Inclusion outcomes, used as the outcome label of hl_mempool_inclusion_total.
const (
	inclusionSeenBefore = "seen_before"
	inclusionSeenAfter  = "seen_after"
	inclusionNotSeen    = "not_seen"
)

// mempoolInclusion is shared by the mempool_txs monitor (producer of
// mempool sightings) and the mempool_inclusion monitor (producer of
// committed bundles). It stays disabled, and records nothing, unless the
// inclusion monitor is running.
var mempoolInclusion = newMempoolInclusionTracker(time.Now)

// mempoolInclusionTracker matches mempool sightings with committed block
// bundles by tx hash, whichever side is observed first.
type mempoolInclusionTracker struct {
	mu sync.Mutex
	// now is the wall clock, injectable for tests.
	now func() time.Time
	// enabled gates all recording; set once block data can be read.
	enabled   bool
	logEvents bool
	// startedAt is when tracking began, used for the warmup window.
	startedAt time.Time
	// mempool holds unincluded txs: hash -> mempool record timestamp.
	mempool map[string]time.Time
	// blocks holds included bundles not yet seen in the mempool.
	blocks map[string]pendingBlockBundle
	// lastBlockReadAt is the wall time the last block was read.
	lastBlockReadAt time.Time
	// blocksAvailableSince is the start of the current uninterrupted
	// stretch of block data; zero while block data is stale.
	blocksAvailableSince time.Time
}

// pendingBlockBundle is a committed bundle awaiting its mempool record.
type pendingBlockBundle struct {
	// blockTime is the consensus timestamp of the including block.
	blockTime time.Time
	// readAt is the wall time the block was read, for grace expiry.
	readAt time.Time
}

// newMempoolInclusionTracker returns a disabled tracker using the given clock.
func newMempoolInclusionTracker(now func() time.Time) *mempoolInclusionTracker {
	return &mempoolInclusionTracker{
		now:     now,
		mempool: make(map[string]time.Time),
		blocks:  make(map[string]pendingBlockBundle),
	}
}

// enable starts recording; observations before this call are ignored.
func (t *mempoolInclusionTracker) enable(logEvents bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.enabled = true
	t.logEvents = logEvents
	t.startedAt = t.now()
}

// observeMempoolTx records a tx seen in the local mempool at seenAt.
// Only the first sighting of a hash counts.
func (t *mempoolInclusionTracker) observeMempoolTx(hash string, seenAt time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.enabled {
		return
	}
	if pending, ok := t.blocks[hash]; ok {
		delete(t.blocks, hash)
		t.recordInclusion(hash, seenAt, pending.blockTime)
		return
	}
	if _, ok := t.mempool[hash]; ok || len(t.mempool) >= mempoolInclusionMaxEntries {
		return
	}
	t.mempool[hash] = seenAt
}

// observeBlock records the bundle hashes committed in a block with the
// given consensus timestamp.
func (t *mempoolInclusionTracker) observeBlock(blockTime time.Time, hashes []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.enabled {
		return
	}
	now := t.now()
	t.lastBlockReadAt = now
	if t.blocksAvailableSince.IsZero() {
		t.blocksAvailableSince = now
	}

	inWarmup := blockTime.Before(t.startedAt.Add(mempoolInclusionWarmup))
	for _, hash := range hashes {
		seenAt, seen := t.mempool[hash]
		delete(t.mempool, hash)
		if inWarmup {
			continue
		}
		if seen {
			t.recordInclusion(hash, seenAt, blockTime)
			continue
		}
		if len(t.blocks) < mempoolInclusionMaxEntries {
			t.blocks[hash] = pendingBlockBundle{blockTime: blockTime, readAt: now}
		}
	}
}

// sweep settles entries whose window elapsed and refreshes the tracker
// gauges. Mempool txs only count as expired when block data covered
// their whole lifetime, so a pruned replica_cmds never inflates expiries.
func (t *mempoolInclusionTracker) sweep() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.enabled {
		return
	}
	now := t.now()
	available := !t.lastBlockReadAt.IsZero() && now.Sub(t.lastBlockReadAt) <= mempoolInclusionStaleAfter
	if !available {
		t.blocksAvailableSince = time.Time{}
	}

	for hash, pending := range t.blocks {
		if now.Sub(pending.readAt) > mempoolInclusionBlockGrace {
			delete(t.blocks, hash)
			metrics.HLMempoolInclusionTotal.WithLabelValues(inclusionNotSeen).Inc()
			t.logInclusion(hash, time.Time{}, pending.blockTime)
		}
	}
	for hash, seenAt := range t.mempool {
		if now.Sub(seenAt) <= mempoolInclusionRetention {
			continue
		}
		delete(t.mempool, hash)
		if available && t.blocksAvailableSince.Before(seenAt) {
			metrics.HLMempoolTxsExpiredTotal.Inc()
		}
	}

	metrics.HLMempoolInclusionAvailable.Set(boolToFloat(available))
	metrics.HLMempoolInclusionTracked.WithLabelValues("mempool").Set(float64(len(t.mempool)))
	metrics.HLMempoolInclusionTracked.WithLabelValues("block").Set(float64(len(t.blocks)))
}

// recordInclusion classifies a matched bundle and observes its delay.
func (t *mempoolInclusionTracker) recordInclusion(hash string, seenAt, blockTime time.Time) {
	t.logInclusion(hash, seenAt, blockTime)
	delay := blockTime.Sub(seenAt).Seconds()
	if delay >= 0 {
		metrics.HLMempoolInclusionTotal.WithLabelValues(inclusionSeenBefore).Inc()
		metrics.HLMempoolInclusionDelaySeconds.Observe(delay)
		return
	}
	metrics.HLMempoolInclusionTotal.WithLabelValues(inclusionSeenAfter).Inc()
	metrics.HLMempoolInclusionLateSeconds.Observe(-delay)
}

func (t *mempoolInclusionTracker) logInclusion(hash string, seenAt, blockTime time.Time) {
	if !t.logEvents {
		return
	}
	var seenAtNS int64
	if !seenAt.IsZero() {
		seenAtNS = seenAt.UnixNano()
	}
	event := struct {
		Hash    string `json:"hash"`
		BlockNS int64  `json:"block_ns"`
		SeenNS  int64  `json:"seen_ns"`
	}{Hash: hash, BlockNS: blockTime.UnixNano(), SeenNS: seenAtNS}
	payload, err := json.Marshal(event)
	if err != nil {
		logger.WarningComponent("mempool_inclusion", "encode bundle inclusion: %v", err)
		return
	}
	logger.InfoComponent("mempool_inclusion", "bundle_inclusion %s", payload)
}

func boolToFloat(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// StartMempoolInclusionMonitor correlates split-client mempool txs with
// committed blocks from replica_cmds (--replica-cmds-style). It idles when
// data/mempool_txs/hourly (split_client_blocks) is missing. A missing or
// empty replica_cmds is not fatal: the monitor keeps polling and reports
// hl_mempool_inclusion_available=0 until blocks can be read. replica_cmds
// is tailed through a held file handle so an external prune that deletes
// the active file does not interrupt reading.
func StartMempoolInclusionMonitor(ctx context.Context, cfg config.Config, errCh chan<- error) {
	mempoolRoot := filepath.Join(cfg.NodeHome, "data", "mempool_txs", "hourly")
	if _, err := os.Stat(mempoolRoot); err != nil {
		logger.InfoComponent("mempool_inclusion", "%s not present; monitor idle", mempoolRoot)
		<-ctx.Done()
		return
	}
	if _, err := os.Stat(cfg.ReplicaDataDir); err != nil {
		logger.WarningComponent("mempool_inclusion",
			"%s not present yet; waiting for hl-node to write replica_cmds (--replica-cmds-style)", cfg.ReplicaDataDir)
	}

	logger.InfoComponent("mempool_inclusion", "correlating %s with %s", mempoolRoot, cfg.ReplicaDataDir)
	mempoolInclusion.enable(os.Getenv("MEMPOOL_INCLUSION_EVENTS") == "1")
	tail := &replicaTail{dir: cfg.ReplicaDataDir}
	defer tail.close()

	ticker := time.NewTicker(mempoolInclusionPollInterval)
	defer ticker.Stop()
	for {
		blocks, err := tail.poll(handleInclusionBlockLine)
		if err != nil {
			logger.DebugComponent("mempool_inclusion", "tail replica_cmds: %v", err)
		}
		if blocks > 0 {
			metrics.MarkMonitorTick("mempool_inclusion")
		}
		mempoolInclusion.sweep()

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// handleInclusionBlockLine feeds one replica_cmds block line to the tracker.
func handleInclusionBlockLine(line []byte) bool {
	blockTime, hashes, err := parseReplicaBundleHashes(line)
	if err != nil {
		logger.DebugComponent("mempool_inclusion", "parse block: %v", err)
		return false
	}
	mempoolInclusion.observeBlock(blockTime, hashes)
	return true
}

// replicaInclusionLine is the subset of a replica_cmds line needed to
// match bundles: the consensus time and each bundle's hash.
type replicaInclusionLine struct {
	// ABCIBlock is the committed block.
	ABCIBlock struct {
		// Time is the block's consensus timestamp (UTC, no zone suffix).
		Time string `json:"time"`
		// SignedActionBundles are [hash, bundle] pairs; only hashes are kept.
		SignedActionBundles []bundleHash `json:"signed_action_bundles"`
	} `json:"abci_block"`
}

// bundleHash decodes only the hash of a [hash, bundle] pair, skipping
// the bundle body.
type bundleHash string

// UnmarshalJSON reads the first element of a [hash, bundle] pair.
func (h *bundleHash) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return fmt.Errorf("bundle is not an array")
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	hash, ok := tok.(string)
	if !ok {
		return fmt.Errorf("bundle hash is not a string")
	}
	*h = bundleHash(hash)
	return nil
}

// parseReplicaBundleHashes extracts the consensus time and bundle hashes
// from one replica_cmds block line.
func parseReplicaBundleHashes(line []byte) (time.Time, []string, error) {
	var block replicaInclusionLine
	if err := json.Unmarshal(line, &block); err != nil {
		return time.Time{}, nil, err
	}
	blockTime, ok := parseVisorTime(block.ABCIBlock.Time)
	if !ok {
		return time.Time{}, nil, fmt.Errorf("invalid block time %q", block.ABCIBlock.Time)
	}
	hashes := make([]string, 0, len(block.ABCIBlock.SignedActionBundles))
	for _, h := range block.ABCIBlock.SignedActionBundles {
		hashes = append(hashes, string(h))
	}
	return blockTime, hashes, nil
}

// replicaTail follows the newest file under replica_cmds/<session>/<date>/,
// holding the handle open so reading survives deletion of the file.
type replicaTail struct {
	// dir is the replica_cmds root.
	dir string
	// path is the file currently followed.
	path string
	// file is the open handle on path.
	file *os.File
	// reader buffers reads from file.
	reader *bufio.Reader
	// partial holds a trailing line not yet terminated by '\n'.
	partial []byte
	// started is false until the first file is opened (at EOF).
	started bool
}

// poll drains the current file, switches to a newer one if present, and
// calls handle for every complete line. It returns the number of lines
// handle accepted.
func (r *replicaTail) poll(handle func([]byte) bool) (int, error) {
	handled, err := r.drain(handle)
	if err != nil {
		return handled, err
	}

	latest, err := utils.GetLatestFile(r.dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return handled, err
	}
	if latest == "" || latest == r.path {
		return handled, nil
	}

	file, err := os.Open(latest)
	if err != nil {
		return handled, err
	}
	if !r.started {
		if _, err := file.Seek(0, io.SeekEnd); err != nil {
			file.Close()
			return handled, err
		}
		r.started = true
	}
	r.close()
	logger.InfoComponent("mempool_inclusion", "following %s", latest)
	r.path, r.file, r.reader, r.partial = latest, file, bufio.NewReaderSize(file, 1<<20), nil

	n, err := r.drain(handle)
	return handled + n, err
}

// drain reads every complete line currently available in the file.
func (r *replicaTail) drain(handle func([]byte) bool) (int, error) {
	if r.reader == nil {
		return 0, nil
	}
	handled := 0
	for {
		chunk, err := r.reader.ReadBytes('\n')
		if err == io.EOF {
			r.partial = append(r.partial, chunk...)
			return handled, nil
		}
		if err != nil {
			return handled, err
		}
		line := chunk
		if len(r.partial) > 0 {
			line = append(r.partial, chunk...)
			r.partial = nil
		}
		if len(bytes.TrimSpace(line)) > 0 && handle(line) {
			handled++
		}
	}
}

// close releases the current file handle.
func (r *replicaTail) close() {
	if r.file != nil {
		r.file.Close()
	}
	r.file, r.reader = nil, nil
}
