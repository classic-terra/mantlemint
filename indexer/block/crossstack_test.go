package block

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	tmproto "github.com/tendermint/tendermint/proto/tendermint/types"
	tm "github.com/tendermint/tendermint/types"
	tmdb "github.com/tendermint/tm-db"
	"github.com/terra-money/mantlemint/db/snappy"
	"github.com/terra-money/mantlemint/indexer/height"
)

// TestWriteCrossStackFixture produces the archive the modern (cometbft 0.38)
// tree reads back in indexer/block/crossstack_test.go there.
//
// It exists because a genesis sync is executed by era binaries, one per core
// generation, and the archive they leave behind is what the later IAVL tree run
// replays instead of refetching 25.7M blocks from a handful of archive peers.
// If that archive turned out to be unreadable by the tree run's own stack, the
// acquisition would have to be repeated -- which is the one cost this whole
// approach exists to pay only once.
//
// Nothing here is a mock: real columbus-5 blocks from chain start, through the
// indexer this binary actually runs, into the LevelDB and snappy wrapper it
// actually uses.
//
// Set CROSS_STACK_DIR to write the database somewhere the other tree can read
// it; the JSON fixtures committed there are extracted from it.
func TestWriteCrossStackFixture(t *testing.T) {
	outputDir := os.Getenv("CROSS_STACK_DIR")
	if outputDir == "" {
		t.Skip("set CROSS_STACK_DIR to regenerate the cross-stack archive fixture")
	}

	files, err := filepath.Glob(os.Getenv("SAMPLE_BLOCKS_DIR") + "/*.blk")
	if err != nil || len(files) == 0 {
		t.Skip("set SAMPLE_BLOCKS_DIR to a directory of <height>.blk protobuf blocks")
	}
	sort.Strings(files)

	assert.NoError(t, os.MkdirAll(outputDir, 0o700))
	raw, err := tmdb.NewGoLevelDB("indexer", outputDir)
	assert.NoError(t, err)
	db := snappy.NewSnappyDB(raw, snappy.CompatModeEnabled)

	var written []int64
	for _, file := range files {
		blob, err := os.ReadFile(file)
		assert.NoError(t, err)

		var pb tmproto.Block
		assert.NoError(t, pb.Unmarshal(blob))
		block, err := tm.BlockFromProto(&pb)
		assert.NoError(t, err)

		// Derived exactly as the sync loop derives it, because the BlockID is
		// not carried with the block and the indexer is its only source.
		blockID := tm.BlockID{Hash: block.Hash(), PartSetHeader: block.MakePartSet(tm.BlockPartSizeBytes).Header()}

		batch := db.NewBatch()
		assert.NoError(t, IndexBlock(batch, block, &blockID, nil))
		assert.NoError(t, height.IndexHeight(batch, block, &blockID, nil))
		assert.NoError(t, batch.WriteSync())
		assert.NoError(t, batch.Close())

		written = append(written, block.Height)
	}
	assert.NoError(t, raw.Close())

	assert.NotEmpty(t, written)
	fmt.Printf("\nwrote %d blocks (%d..%d) with tendermint 0.34 into %s\n",
		len(written), written[0], written[len(written)-1], outputDir)
}
