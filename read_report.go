package main

import (
	"fmt"
	"log"
	"time"

	"github.com/terra-money/mantlemint/lib/compat"

	tmdb "github.com/tendermint/tm-db"
	"github.com/terra-money/mantlemint/db/heleveldb"
	"github.com/terra-money/mantlemint/db/rollbackable"
)

// reportEvery is how many applied blocks one measurement line covers.
const reportEvery = 1000

// countingDB counts the point reads made through it and delegates everything
// else. It attributes a caller's reads by the path it takes, so the count does
// not depend on inspecting stacks.
type countingDB struct {
	tmdb.DB
	reads *compat.Uint64
}

func (c countingDB) Get(key []byte) ([]byte, error) {
	c.reads.Add(1)
	return c.DB.Get(key)
}

func (c countingDB) Has(key []byte) (bool, error) {
	c.reads.Add(1)
	return c.DB.Has(key)
}

// readCounts is a cumulative snapshot of every read counter the sync loop
// reports. The backup lookups are grouped by the hld layout's key prefixes:
// [0] current values, [1] iterator keys, [2] history.
type readCounts struct {
	history     uint64
	backup      [3]uint64
	backupOther uint64
	validator   uint64
}

func sampleReadCounts(driver *heleveldb.Driver, chainData *flushedChainData) readCounts {
	backup := rollbackable.BackupReads()

	c := readCounts{
		history:   driver.HistoryReads(),
		validator: chainData.ValidatorReads(),
	}
	for prefix, n := range backup.ByPrefix {
		if prefix < len(c.backup) {
			c.backup[prefix] = n
		} else {
			c.backupOther += n
		}
	}
	c.backupOther += backup.EmptyKey

	return c
}

// formatReadReport renders one measurement window. The counters are
// cumulative; the line carries the change over the window, per block, so two
// runs over the same heights can be compared line by line.
func formatReadReport(height, blocks int64, elapsed time.Duration, prev, cur readCounts) string {
	perBlock := func(prev, cur uint64) float64 {
		return float64(cur-prev) / float64(blocks)
	}

	var rate float64
	if elapsed > 0 {
		rate = float64(blocks) / elapsed.Seconds()
	}

	return fmt.Sprintf(
		"[sync] reads height=%d blocks=%d elapsed=%.1fs blocks/s=%.2f per_block: history=%.1f backup_0=%.1f backup_1=%.1f backup_2=%.1f backup_other=%.1f validator=%.1f",
		height, blocks, elapsed.Seconds(), rate,
		perBlock(prev.history, cur.history),
		perBlock(prev.backup[0], cur.backup[0]),
		perBlock(prev.backup[1], cur.backup[1]),
		perBlock(prev.backup[2], cur.backup[2]),
		perBlock(prev.backupOther, cur.backupOther),
		perBlock(prev.validator, cur.validator),
	)
}

// syncReport logs one measurement line every `every` applied blocks. It is
// only touched by the sync loop's goroutine.
type syncReport struct {
	every  int64
	sample func() readCounts
	now    func() time.Time
	logf   func(format string, args ...interface{})

	last   readCounts
	lastAt time.Time
	blocks int64
}

// newSyncReport takes the first snapshot immediately, so the first window
// excludes the reads made while initialising from genesis.
func newSyncReport(every int64, sample func() readCounts) *syncReport {
	return newSyncReportWithClock(every, sample, time.Now, log.Printf)
}

func newSyncReportWithClock(every int64, sample func() readCounts, now func() time.Time, logf func(string, ...interface{})) *syncReport {
	return &syncReport{
		every:  every,
		sample: sample,
		now:    now,
		logf:   logf,
		last:   sample(),
		lastAt: now(),
	}
}

// blockApplied records a block that has been fully flushed. A nil report does
// nothing, so the loop can be run without one.
func (r *syncReport) blockApplied(height int64) {
	if r == nil {
		return
	}

	r.blocks++
	if r.blocks < r.every {
		return
	}

	cur, at := r.sample(), r.now()
	r.logf("%s", formatReadReport(height, r.blocks, at.Sub(r.lastAt), r.last, cur))
	r.last, r.lastAt, r.blocks = cur, at, 0
}
