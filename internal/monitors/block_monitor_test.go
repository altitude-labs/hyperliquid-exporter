package monitors

import (
	"testing"
	"time"

	"github.com/validaoxyz/hyperliquid-exporter/internal/metrics"
)

func TestRecordBlockLag(t *testing.T) {
	blockTime := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)

	recordBlockLag("fast", blockTime, "2026-12-03T08:00:00.150000000", 0.02)

	got := metricValue(metrics.HLCoreBlockReceiveLagLatestSeconds.WithLabelValues("fast"))
	if got < 0.1499 || got > 0.1501 {
		t.Fatalf("receive lag = %v, want 0.15", got)
	}
}

func TestRecordBlockLagSkipsMissingWallTime(t *testing.T) {
	gauge := metrics.HLCoreBlockReceiveLagLatestSeconds.WithLabelValues("slow")
	gauge.Set(-1)

	recordBlockLag("slow", time.Now(), "", 0.02)

	if got := metricValue(gauge); got != -1 {
		t.Fatalf("gauge changed to %v on missing begin_block_wall_time", got)
	}
}
