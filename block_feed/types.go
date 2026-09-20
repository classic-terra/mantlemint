package block_feed

import (
	tendermint "github.com/tendermint/tendermint/types"
)

// BlockFeed is a standard interface to provide subscription over blocks
// There is only one method OnBlockFound and it gives you access to the
// BlockFeed channel
type BlockFeed interface {
	// Close closes underlying subscriber
	Close() error

	// Subscribe starts subscription to the block source
	Subscribe(rpcIndex int) (chan *BlockResult, error)

	// IsSynced reports whether the feed believes it is at the chain tip.
	// The RPC layer serves this to readers, so it belongs on the interface
	// rather than on one concrete feed.
	IsSynced() bool
}

type BlockResult struct {
	BlockID *tendermint.BlockID `json:"block_id"`
	Block   *tendermint.Block   `json:"block"`

	// SeenCommit is the commit that proves Block, which is the *next* block's
	// LastCommit -- a block's own commit is not carried with it. Persisting a
	// block needs it (store.BlockStore.SaveBlock takes it), so a feed that
	// cannot look one block ahead leaves this nil and its blocks cannot be
	// archived. Only the p2p feed sets it; the RPC, websocket and file feeds
	// do not look ahead.
	SeenCommit *tendermint.Commit `json:"seen_commit,omitempty"`
}
