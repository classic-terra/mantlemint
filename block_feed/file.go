package block_feed

import (
	"fmt"
	"log"
	"os"
	"path/filepath"

	tmproto "github.com/tendermint/tendermint/proto/tendermint/types"
	tendermint "github.com/tendermint/tendermint/types"
)

var _ BlockFeed = (*FileSubscription)(nil)

// FileSubscription replays blocks that were downloaded ahead of time, one
// <height>.blk file per height holding a protobuf-encoded block. It exists so
// block acquisition and block execution can be separated: a modern binary
// speaks p2p and fills the directory, and this era's binary executes out of it
// without ever joining a network it cannot talk to.
type FileSubscription struct {
	dir  string
	from int64
	to   int64
	c    chan *BlockResult
	done chan struct{}
}

func NewFileSubscription(dir string, from, to int64) (*FileSubscription, error) {
	if from <= 0 || to < from {
		return nil, fmt.Errorf("file feed needs a height range, got %d..%d", from, to)
	}
	if _, err := os.Stat(dir); err != nil {
		return nil, fmt.Errorf("block directory %s: %w", dir, err)
	}

	return &FileSubscription{
		dir:  dir,
		from: from,
		to:   to,
		c:    make(chan *BlockResult),
		done: make(chan struct{}),
	}, nil
}

func (f *FileSubscription) Subscribe(_ int) (chan *BlockResult, error) {
	// Fail before returning the channel if the range is not fully on disk.
	// A feed that stops halfway looks exactly like a stalled network.
	for height := f.from; height <= f.to; height++ {
		if _, err := os.Stat(f.path(height)); err != nil {
			return nil, fmt.Errorf("block %d missing from %s: %w", height, f.dir, err)
		}
	}

	go f.replay()

	return f.c, nil
}

func (f *FileSubscription) replay() {
	for height := f.from; height <= f.to; height++ {
		result, err := f.load(height)
		if err != nil {
			log.Printf("[block_feed/file] %v", err)
			return
		}

		select {
		case f.c <- result:
		case <-f.done:
			return
		}
	}

	log.Printf("[block_feed/file] replayed %d..%d; no more blocks", f.from, f.to)
}

func (f *FileSubscription) load(height int64) (*BlockResult, error) {
	raw, err := os.ReadFile(f.path(height))
	if err != nil {
		return nil, fmt.Errorf("reading block %d: %w", height, err)
	}

	var pb tmproto.Block
	if err := pb.Unmarshal(raw); err != nil {
		return nil, fmt.Errorf("decoding block %d: %w", height, err)
	}

	block, err := tendermint.BlockFromProto(&pb)
	if err != nil {
		return nil, fmt.Errorf("converting block %d: %w", height, err)
	}
	if block.Height != height {
		return nil, fmt.Errorf("block file %d holds height %d", height, block.Height)
	}

	// blocksync carries only the block, so the id is derived here the same way
	// the injector derives it.
	blockID := tendermint.BlockID{
		Hash:          block.Hash(),
		PartSetHeader: block.MakePartSet(tendermint.BlockPartSizeBytes).Header(),
	}

	return &BlockResult{BlockID: &blockID, Block: block}, nil
}

func (f *FileSubscription) path(height int64) string {
	return filepath.Join(f.dir, fmt.Sprintf("%d.blk", height))
}

// IsSynced reports false: a finite replay is never following the chain tip.
func (f *FileSubscription) IsSynced() bool { return false }

func (f *FileSubscription) Close() error {
	select {
	case <-f.done:
	default:
		close(f.done)
	}

	return nil
}
