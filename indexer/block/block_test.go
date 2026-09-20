package block

import (
	"encoding/json"
	"fmt"
	"io/ioutil"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	tmjson "github.com/tendermint/tendermint/libs/json"
	tm "github.com/tendermint/tendermint/types"
	tmdb "github.com/tendermint/tm-db"
)

func TestIndexBlock(t *testing.T) {
	db := tmdb.NewMemDB()
	blockFile, _ := os.Open("../fixtures/block_4724005_raw.json")
	blockJSON, _ := ioutil.ReadAll(blockFile)

	record := BlockRecord{}
	_ = tmjson.Unmarshal(blockJSON, &record)

	batch := db.NewBatch()
	if err := IndexBlock(batch, record.Block, record.BlockID, nil); err != nil {
		panic(err)
	}
	_ = batch.WriteSync()
	_ = batch.Close()

	block, err := blockByHeightHandler(db, "4724005")
	assert.Nil(t, err)
	assert.NotNil(t, block)

	fmt.Println(string(block))
}

// The JSON keys of an archived block record are the archive's format. A later
// run -- in particular the IAVL tree run, which may be built against a
// different consensus stack -- reads these exact names, so they are pinned
// here rather than left to a struct tag nobody checks.
//
// The tag was `json:"block_id""` with a stray quote for years. It happened to
// work, because StructTag.Get stops at the first key, but it would have broken
// silently the moment a second tag key was added.
func TestTheArchivedRecordKeysArePinned(t *testing.T) {
	record := BlockRecord{
		BlockID: &tm.BlockID{Hash: []byte("block-hash")},
		Block:   &tm.Block{Header: tm.Header{Height: 4724001}},
	}

	encoded, err := tmjson.Marshal(record)
	assert.NoError(t, err)

	var decoded map[string]json.RawMessage
	assert.NoError(t, json.Unmarshal(encoded, &decoded))

	assert.Contains(t, decoded, "block_id")
	assert.Contains(t, decoded, "block")
	assert.NotContains(t, decoded, "BlockID", "the struct tag is not being applied")
}

// The archive is self-sufficient for replay: the commit that proves height H is
// the LastCommit of block H+1, and H+1 is in the same archive. Nothing extra
// has to be stored alongside a block.
func TestAnArchivedBlockCarriesTheCommitForTheHeightBelowIt(t *testing.T) {
	record := BlockRecord{
		BlockID: &tm.BlockID{Hash: []byte("block-hash")},
		Block: &tm.Block{
			Header:     tm.Header{Height: 4724002},
			LastCommit: &tm.Commit{Height: 4724001, Round: 0},
		},
	}

	encoded, err := tmjson.Marshal(record)
	assert.NoError(t, err)

	var restored BlockRecord
	assert.NoError(t, tmjson.Unmarshal(encoded, &restored))

	assert.NotNil(t, restored.Block.LastCommit)
	assert.Equal(t, int64(4724001), restored.Block.LastCommit.Height)
}
