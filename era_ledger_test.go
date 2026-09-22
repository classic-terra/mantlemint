package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tendermint "github.com/tendermint/tendermint/types"
)

func testLedgerBinary(version string) ledgerBinary {
	return ledgerBinary{
		Era:     "v0.5.5-oracle",
		Version: version,
		Commit:  "commit-" + version,
		Go:      "go-test",
		Modules: map[string]linkedModule{coreModule: {Version: "v0.5.5-oracle"}},
	}
}

// withLedger gives the harness's loop an era ledger that records binary.
func (h *loopHarness) withLedger(b ledgerBinary) *eraLedger {
	l := newEraLedger(h.batched)
	l.binary = b
	h.loop.ledger = l
	return l
}

func (h *loopHarness) ledger() (*ledgerGenesis, []ledgerSegment) {
	h.t.Helper()
	genesis, segments, err := readLedger(h.batched)
	require.NoError(h.t, err)
	return genesis, segments
}

func segmentStarts(segments []ledgerSegment) []string {
	out := make([]string, 0, len(segments))
	for _, s := range segments {
		out = append(out, fmt.Sprintf("%d:%s", s.FirstHeight, s.Binary.Version))
	}
	return out
}

func TestEraLedgerOpensOneSegmentPerBinary(t *testing.T) {
	for _, tiered := range []bool{false, true} {
		t.Run(fmt.Sprintf("tiered=%v", tiered), func(t *testing.T) {
			h := newLoopHarness(t, tiered)
			h.genesis()

			h.withLedger(testLedgerBinary("a"))
			h.applyAll(testInitialHeight, testInitialHeight+4)

			// A restart of the same binary continues its segment.
			h.withLedger(testLedgerBinary("a"))
			h.applyAll(testInitialHeight+5, testInitialHeight+6)

			// Another binary opens the next one.
			h.withLedger(testLedgerBinary("b"))
			h.applyAll(testInitialHeight+7, testInitialHeight+9)

			_, segments := h.ledger()
			assert.Equal(t, []string{
				fmt.Sprintf("%d:a", testInitialHeight),
				fmt.Sprintf("%d:b", testInitialHeight+7),
			}, segmentStarts(segments))
			assert.Equal(t, int64(0), segments[0].Previous)
			assert.Equal(t, int64(testInitialHeight), segments[1].Previous)
		})
	}
}

func TestEraLedgerDistinguishesBuildsByLinkedModules(t *testing.T) {
	h := newLoopHarness(t, true)
	h.genesis()

	h.withLedger(testLedgerBinary("a"))
	h.applyAll(testInitialHeight, testInitialHeight+1)

	// Same mantlemint version and commit, linked against another core: that
	// is another era, and has to be recorded as one.
	relinked := testLedgerBinary("a")
	relinked.Modules = map[string]linkedModule{coreModule: {Version: "v0.5.22"}}
	h.withLedger(relinked)
	h.applyAll(testInitialHeight+2, testInitialHeight+2)

	// And the same again, built with another Go: the toolchain decides how
	// blocks execute too.
	rebuilt := relinked
	rebuilt.Go = "go1.21.13"
	h.withLedger(rebuilt)
	h.applyAll(testInitialHeight+3, testInitialHeight+3)

	_, segments := h.ledger()
	require.Len(t, segments, 3)
	assert.Equal(t, "v0.5.22", segments[1].Binary.Modules[coreModule].Version)
	assert.Equal(t, "go1.21.13", segments[2].Binary.Go)
}

// The record that opens a segment is written in its block's batch, so a
// rollback of that block has to take it away again. Otherwise the ledger
// would claim heights for a binary that never committed any.
func TestEraLedgerSegmentRollsBackWithItsBlock(t *testing.T) {
	for _, tiered := range []bool{false, true} {
		t.Run(fmt.Sprintf("tiered=%v", tiered), func(t *testing.T) {
			h := newLoopHarness(t, tiered)
			h.genesis()

			h.withLedger(testLedgerBinary("a"))
			h.applyAll(testInitialHeight, testInitialHeight+2)

			// b applies one block, opening its segment, and the next block
			// will not apply: the one b applied is rolled back.
			h.withLedger(testLedgerBinary("b"))
			h.applyAll(testInitialHeight+3, testInitialHeight+3)
			_, segments := h.ledger()
			require.Len(t, segments, 2, "b's segment is there while its block stands")

			h.mm.inject = func(*tendermint.Block) error { return errors.New("will not apply") }
			err := h.apply(testInitialHeight + 4)
			require.Error(t, err)

			_, segments = h.ledger()
			assert.Equal(t, []string{fmt.Sprintf("%d:a", testInitialHeight)}, segmentStarts(segments),
				"the rolled-back block's segment has to go with it")

			// b resuming reopens its segment at the rolled-back height.
			h.mm.inject = nil
			h.withLedger(testLedgerBinary("b"))
			h.applyAll(testInitialHeight+3, testInitialHeight+4)
			_, segments = h.ledger()
			assert.Equal(t, []string{
				fmt.Sprintf("%d:a", testInitialHeight),
				fmt.Sprintf("%d:b", testInitialHeight+3),
			}, segmentStarts(segments))
		})
	}
}

func TestEraLedgerRecordsGenesisOnce(t *testing.T) {
	h := newLoopHarness(t, true)

	genesisFlush := func(b ledgerBinary) {
		h.hldb.SetWriteHeight(testInitialHeight)
		h.driver.SetFlushIdentity(testInitialHeight, nil, true)
		h.batched.Open()
		l := newEraLedger(h.batched)
		l.binary = b
		require.NoError(t, l.recordGenesis(testInitialHeight))
		rollback, err := h.batched.Flush()
		require.NoError(t, err)
		if rollback != nil {
			require.NoError(t, rollback.Close())
		}
		h.hldb.ClearWriteHeight()
	}

	genesisFlush(testLedgerBinary("a"))
	// Genesis is flushed again on every start; the record keeps the first.
	genesisFlush(testLedgerBinary("b"))

	genesis, segments := h.ledger()
	require.NotNil(t, genesis)
	assert.Equal(t, "a", genesis.Binary.Version)
	assert.Equal(t, int64(testInitialHeight), genesis.InitialHeight)
	assert.Empty(t, segments)
}

func TestEraLedgerEmptyDatabase(t *testing.T) {
	h := newLoopHarness(t, false)
	genesis, segments := h.ledger()
	assert.Nil(t, genesis)
	assert.Empty(t, segments)
}

func TestEraIsReadFromTheBuild(t *testing.T) {
	mods := linkedModules()
	core, ok := mods[coreModule]
	require.True(t, ok, "the test binary links %s", coreModule)
	assert.Equal(t, core.Version, Era)
	assert.NotEmpty(t, Era)
	assert.Contains(t, VersionInfo(), "era="+Era)
	assert.Contains(t, VersionInfo(), coreModule+"@"+core.Version)
}

func TestSyncExitCodeSeparatesDivergence(t *testing.T) {
	divergence := &blockError{step: stepInject, height: 10, err: errors.New(
		"wrong Block.Header.LastResultsHash.  Expected E1B85D, got 12C2A6")}
	other := &blockError{step: stepInject, height: 10, err: errors.New("unknown message type")}

	assert.Equal(t, exitDivergence, syncExitCode(divergence))
	assert.Equal(t, exitInjectFailed, syncExitCode(other))
	assert.Equal(t, exitStorageFault, syncExitCode(&blockError{step: stepFlush, err: divergence.err}),
		"only a failed Inject can be a divergence")

	for _, check := range divergenceChecks {
		assert.True(t, isDivergence(fmt.Errorf("x: %s.  Expected A, got B", check)), check)
	}
	assert.False(t, isDivergence(errors.New("wrong Block.Header.AppHash.  Expected A, got B")),
		"the app hash is taken from the header, so it is not something this binary computed")
	assert.False(t, isDivergence(nil))
}

func TestEraLedgerCommandPrintsSegments(t *testing.T) {
	h := newLoopHarness(t, true)
	h.genesis()
	h.withLedger(testLedgerBinary("a"))
	h.applyAll(testInitialHeight, testInitialHeight+2)
	h.withLedger(testLedgerBinary("b"))
	h.applyAll(testInitialHeight+3, testInitialHeight+5)
	require.NoError(t, h.driver.Close())

	var out, errOut bytes.Buffer
	code := eraLedgerMain([]string{"-home", h.home, "-db", "mantlemint", "-cold-dir", h.cold, "-json"}, &out, &errOut)
	require.Equal(t, ledgerCmdOK, code, errOut.String())

	var report ledgerReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	require.Len(t, report.Segments, 2)
	assert.Equal(t, int64(testInitialHeight), report.Segments[0].FirstHeight)
	assert.Equal(t, int64(testInitialHeight+2), report.Segments[0].LastHeight)
	assert.Equal(t, int64(testInitialHeight+3), report.Segments[1].FirstHeight)
	assert.Equal(t, int64(testInitialHeight+5), report.Segments[1].LastHeight, "the head segment runs to the state's height")
	assert.Equal(t, int64(testInitialHeight+5), report.StateHeight)

	out.Reset()
	require.Equal(t, ledgerCmdOK, eraLedgerMain([]string{"-home", h.home, "-db", "mantlemint", "-cold-dir", h.cold}, &out, &errOut))
	assert.Contains(t, out.String(), "FIRST")
	assert.Contains(t, out.String(), "commit-b")
}

func TestEraLedgerCommandRefusesAMissingDatabase(t *testing.T) {
	var out, errOut bytes.Buffer
	home := t.TempDir()
	code := eraLedgerMain([]string{"-home", home, "-db", "mantlemint"}, &out, &errOut)
	assert.Equal(t, ledgerCmdFailed, code)
	_, err := os.Stat(filepath.Join(home, "mantlemint.db", "CURRENT"))
	assert.True(t, os.IsNotExist(err), "a missing database must not be created by reading its ledger")
}
