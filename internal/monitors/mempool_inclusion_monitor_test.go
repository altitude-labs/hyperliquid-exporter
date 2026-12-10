package monitors

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/validaoxyz/hyperliquid-exporter/internal/metrics"
)

const replicaLineFixture = `{"abci_block":{"time":"2026-12-03T07:47:18.938987350","round":1243740001,"parent_round":1243740000,"proposer":"0xp","signed_action_bundles":[["0xaaa",{"signed_actions":[{"signature":{"r":"0x1","s":"0x2","v":27},"action":{"type":"order","orders":[]},"nonce":1}],"broadcaster":"0xb","broadcaster_nonce":2}],["0xbbb",{"signed_actions":[]}]],"hardfork":{"version":1,"round":1}},"resps":null}`

func TestParseReplicaBundleHashes(t *testing.T) {
	blockTime, hashes, err := parseReplicaBundleHashes([]byte(replicaLineFixture))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if want := time.Date(2026, 12, 3, 7, 47, 18, 938987350, time.UTC); !blockTime.Equal(want) {
		t.Fatalf("blockTime = %v, want %v", blockTime, want)
	}
	if len(hashes) != 2 || hashes[0] != "0xaaa" || hashes[1] != "0xbbb" {
		t.Fatalf("hashes = %v", hashes)
	}
}

// fakeClock is a settable wall clock for tracker tests.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

// metricValue reads the current value of a counter or gauge.
func metricValue(m prometheus.Metric) float64 {
	var out dto.Metric
	if err := m.Write(&out); err != nil {
		return 0
	}
	if out.Counter != nil {
		return out.Counter.GetValue()
	}
	return out.Gauge.GetValue()
}

func inclusionCount(outcome string) float64 {
	return metricValue(metrics.HLMempoolInclusionTotal.WithLabelValues(outcome))
}

func newEnabledTracker(start time.Time) (*mempoolInclusionTracker, *fakeClock) {
	clock := &fakeClock{t: start}
	tracker := newMempoolInclusionTracker(clock.now)
	tracker.enable(false)
	clock.t = start.Add(mempoolInclusionWarmup + time.Second)
	return tracker, clock
}

func TestMempoolInclusionOutcomes(t *testing.T) {
	start := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	tracker, clock := newEnabledTracker(start)
	blockTime := clock.t

	before, after, notSeen := inclusionCount(inclusionSeenBefore), inclusionCount(inclusionSeenAfter), inclusionCount(inclusionNotSeen)

	tracker.observeMempoolTx("0xearly", blockTime.Add(-200*time.Millisecond))
	tracker.observeBlock(blockTime, []string{"0xearly", "0xlate", "0xmissing"})
	tracker.observeMempoolTx("0xlate", blockTime.Add(100*time.Millisecond))

	clock.t = clock.t.Add(mempoolInclusionBlockGrace + time.Second)
	tracker.observeBlock(clock.t, nil)
	tracker.sweep()

	if got := inclusionCount(inclusionSeenBefore) - before; got != 1 {
		t.Fatalf("seen_before delta = %v, want 1", got)
	}
	if got := inclusionCount(inclusionSeenAfter) - after; got != 1 {
		t.Fatalf("seen_after delta = %v, want 1", got)
	}
	if got := inclusionCount(inclusionNotSeen) - notSeen; got != 1 {
		t.Fatalf("not_seen delta = %v, want 1", got)
	}
	if len(tracker.blocks) != 0 || len(tracker.mempool) != 0 {
		t.Fatalf("tracker not drained: blocks=%d mempool=%d", len(tracker.blocks), len(tracker.mempool))
	}
}

func TestMempoolInclusionWarmupSkipsEarlyBlocks(t *testing.T) {
	start := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	tracker, _ := newEnabledTracker(start)
	notSeen := inclusionCount(inclusionNotSeen)

	tracker.observeBlock(start.Add(time.Second), []string{"0xbefore_start"})

	if len(tracker.blocks) != 0 {
		t.Fatalf("warmup block bundle kept as pending")
	}
	if got := inclusionCount(inclusionNotSeen) - notSeen; got != 0 {
		t.Fatalf("not_seen delta = %v, want 0", got)
	}
}

func TestMempoolInclusionExpiryRequiresContinuousBlocks(t *testing.T) {
	start := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	tracker, clock := newEnabledTracker(start)
	expired := metricValue(metrics.HLMempoolTxsExpiredTotal)

	tracker.observeBlock(clock.t, nil)
	clock.t = clock.t.Add(time.Second)
	tracker.observeMempoolTx("0xdropped", clock.t)

	for i := 0; i < int(mempoolInclusionRetention/(10*time.Second))+2; i++ {
		clock.t = clock.t.Add(10 * time.Second)
		tracker.observeBlock(clock.t, nil)
		tracker.sweep()
	}
	if got := metricValue(metrics.HLMempoolTxsExpiredTotal) - expired; got != 1 {
		t.Fatalf("expired delta = %v, want 1", got)
	}

	clock.t = clock.t.Add(time.Second)
	tracker.observeMempoolTx("0xduring_outage", clock.t)
	clock.t = clock.t.Add(mempoolInclusionRetention + time.Minute)
	tracker.sweep()

	if got := metricValue(metrics.HLMempoolTxsExpiredTotal) - expired; got != 1 {
		t.Fatalf("expired delta after outage = %v, want 1", got)
	}
	if got := metricValue(metrics.HLMempoolInclusionAvailable); got != 0 {
		t.Fatalf("available = %v, want 0", got)
	}
}

func TestReplicaTailFollowsDeletedFileAndRotation(t *testing.T) {
	root := t.TempDir()
	dayDir := filepath.Join(root, "2026-12-01T17:21:27Z", "20261203")
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(dayDir, "1243740000")
	writeFile(t, first, "old-line\n")

	var lines []string
	collect := func(line []byte) bool { lines = append(lines, string(line)); return true }
	tail := &replicaTail{dir: root}
	defer tail.close()

	if _, err := tail.poll(collect); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 0 {
		t.Fatalf("pre-existing content was read: %v", lines)
	}

	writer, err := os.OpenFile(first, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	mustWrite(t, writer, "a1\npart")
	if _, err := tail.poll(collect); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, writer, "ial\n")
	if _, err := tail.poll(collect); err != nil {
		t.Fatal(err)
	}

	second := filepath.Join(dayDir, "1243750000")
	writeFile(t, second, "b1\nb2\n")
	if _, err := tail.poll(collect); err != nil {
		t.Fatal(err)
	}

	want := []string{"a1\n", "partial\n", "b1\n", "b2\n"}
	if len(lines) != len(want) {
		t.Fatalf("lines = %q, want %q", lines, want)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("lines = %q, want %q", lines, want)
		}
	}
}

func TestReplicaTailJoinsPartialLines(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "s", "d", "1")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, "")

	var lines []string
	tail := &replicaTail{dir: root}
	defer tail.close()
	collect := func(line []byte) bool { lines = append(lines, string(line)); return true }

	if _, err := tail.poll(collect); err != nil {
		t.Fatal(err)
	}
	appendFile(t, path, `{"half":`)
	if _, err := tail.poll(collect); err != nil {
		t.Fatal(err)
	}
	appendFile(t, path, "1}\n")
	if _, err := tail.poll(collect); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || lines[0] != "{\"half\":1}\n" {
		t.Fatalf("lines = %q", lines)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func appendFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, f *os.File, content string) {
	t.Helper()
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
}
