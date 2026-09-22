package main

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/terra-money/mantlemint/db/heleveldb"
	"github.com/terra-money/mantlemint/db/hld"
)

func TestTheReadReportCarriesPerBlockDeltasAndTheRate(t *testing.T) {
	prev := readCounts{history: 1000, backup: [3]uint64{10, 20, 30}, backupOther: 1, validator: 500}
	cur := readCounts{history: 3000, backup: [3]uint64{110, 220, 330}, backupOther: 5, validator: 700}

	line := formatReadReport(4725000, 100, 20*time.Second, prev, cur)

	assert.Equal(t,
		"[sync] reads height=4725000 blocks=100 elapsed=20.0s blocks/s=5.00 per_block: history=20.0 backup_0=1.0 backup_1=2.0 backup_2=3.0 backup_other=0.0 validator=2.0",
		line)
}

func TestTheReadReportSurvivesAZeroLengthWindow(t *testing.T) {
	assert.Contains(t, formatReadReport(1, 1, 0, readCounts{}, readCounts{}), "blocks/s=0.00")
}

func TestTheReadReportFiresOnceEveryNBlocks(t *testing.T) {
	var counts readCounts
	clock := time.Unix(0, 0)
	var lines []string

	r := newSyncReportWithClock(3,
		func() readCounts { return counts },
		func() time.Time { return clock },
		func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) },
	)

	for h := int64(1); h <= 7; h++ {
		counts.history += 4
		clock = clock.Add(time.Second)
		r.blockApplied(h)
	}

	require.Len(t, lines, 2, "seven blocks at three per window make two full windows")
	assert.Contains(t, lines[0], "height=3 blocks=3 elapsed=3.0s blocks/s=1.00 per_block: history=4.0")
	// The second window is measured from the first report, not from the start.
	assert.Contains(t, lines[1], "height=6 blocks=3 elapsed=3.0s blocks/s=1.00 per_block: history=4.0")
}

func TestANilReportIsIgnored(t *testing.T) {
	var r *syncReport
	assert.NotPanics(t, func() { r.blockApplied(1) })
}

// Verification's reads reach the driver as history reads, and they are also
// counted on their own, so the report can split them out. A history read made
// elsewhere must not be attributed to verification.
func TestValidatorReadsAreCountedApartFromOtherHistoryReads(t *testing.T) {
	driver, err := heleveldb.NewLevelDBDriver(&heleveldb.DriverConfig{
		Name: "test",
		Dir:  t.TempDir(),
		Mode: heleveldb.DriverModeKeySuffixDesc,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = driver.Close() })

	hldb := hld.ApplyHeightLimitedDB(driver, &hld.HeightLimitedDBConfig{})
	chainData := &flushedChainData{hldb: hldb}
	chainData.setLatest(4724001)

	// Nothing is stored, so this fails, but only after reading.
	_, _ = chainData.Validators(4724001)

	validatorReads := chainData.ValidatorReads()
	require.NotZero(t, validatorReads)
	assert.Equal(t, validatorReads, driver.HistoryReads(),
		"every verification read is branched at a non-zero height, so each is a history read")

	_, err = hldb.BranchHeightLimitedDB(4724001).Get([]byte("elsewhere"))
	require.NoError(t, err)

	assert.Equal(t, validatorReads, chainData.ValidatorReads())
	assert.Equal(t, validatorReads+1, driver.HistoryReads())

	counts := sampleReadCounts(driver, chainData)
	assert.Equal(t, validatorReads, counts.validator)
	assert.Equal(t, validatorReads+1, counts.history)
}
