package p2p

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/tendermint/tendermint/libs/log"
	"github.com/tendermint/tendermint/p2p"
	"github.com/tendermint/tendermint/types"
)

// These tests cover the seven deltas this file carries over
// blockchain/v0/pool.go, not the upstream pool itself -- tendermint tests that.

// newTestPool builds a pool that is not running. Peer bookkeeping, peer
// selection, peeking and popping can all be driven directly, which keeps these
// tests off the pool's requester routine and its timers.
func newTestPool(t *testing.T, start int64) *BlockPool {
	t.Helper()

	pool := NewBlockPool(start, make(chan BlockRequest, 100), make(chan PeerError, 100))
	pool.SetLogger(log.TestingLogger())

	return pool
}

// seedBlock installs a requester for the height already answered by the given
// peer, as a running pool would have after a block response.
func seedBlock(t *testing.T, pool *BlockPool, height int64, peerID p2p.ID) {
	t.Helper()

	requester := newBPRequester(pool, height)
	requester.peerID = peerID
	pool.requesters[height] = requester

	block := &types.Block{Header: types.Header{Height: height}, LastCommit: &types.Commit{}}
	pool.AddBlock(peerID, block, 123)
}

// Delta 2 and 3: the whole reason this file is vendored. If PeerError were
// still unexported, this would not compile.
func TestPoolIsConstructibleWithAnExportedErrorChannel(t *testing.T) {
	errorsCh := make(chan PeerError, 1)
	pool := NewBlockPool(10, make(chan BlockRequest, 1), errorsCh)

	assert.NotNil(t, pool)
	assert.Equal(t, int64(10), pool.Height())

	errorsCh <- PeerError{Err: errors.New("boom"), PeerID: p2p.ID("abc")}
	got := <-errorsCh
	assert.Equal(t, p2p.ID("abc"), got.PeerID)
	assert.Contains(t, got.Error(), "error with peer abc")
}

// Delta 4: sendError is called from inside the pool while it holds its own
// mutex, which is why upstream gives the channel a large buffer. An
// unbuffered channel deadlocks the pool with its lock held.
func TestSendErrorDoesNotBlockThePoolWhenTheChannelIsBuffered(t *testing.T) {
	errorsCh := make(chan PeerError, 10)
	pool := NewBlockPool(1, make(chan BlockRequest, 10), errorsCh)
	pool.SetLogger(log.TestingLogger())
	assert.NoError(t, pool.Start())
	t.Cleanup(func() { _ = pool.Stop() })

	done := make(chan struct{})
	go func() {
		pool.sendError(errors.New("bad block"), p2p.ID("peer-1"))
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("sendError blocked; the pool would be deadlocked holding its mutex")
	}

	assert.Equal(t, p2p.ID("peer-1"), (<-errorsCh).PeerID)
}

// Delta 6: 0.34 exposes the height only through GetStatus.
func TestHeightReportsTheLowestHeightStillBeingRequested(t *testing.T) {
	pool := newTestPool(t, 4724001)

	assert.Equal(t, int64(4724001), pool.Height())

	height, _, _ := pool.GetStatus()
	assert.Equal(t, pool.Height(), height, "Height must agree with GetStatus")
}

// Delta 5: without banning, a peer that served a block failing commit
// verification is dropped and immediately re-added on its next status message.
func TestABannedPeerIsNotReAddedWhenItAnnouncesItselfAgain(t *testing.T) {
	pool := newTestPool(t, 1)

	pool.SetPeerRange("peer-1", 1, 100)
	assert.NotNil(t, pool.peers["peer-1"])

	pool.mtx.Lock()
	pool.removePeer("peer-1")
	pool.banPeer("peer-1")
	pool.mtx.Unlock()

	assert.True(t, pool.IsPeerBanned("peer-1"))

	pool.SetPeerRange("peer-1", 1, 100)
	assert.Nil(t, pool.peers["peer-1"], "banned peer was re-added")
}

func TestAnUnbannedPeerIsAcceptedNormally(t *testing.T) {
	pool := newTestPool(t, 1)

	assert.False(t, pool.IsPeerBanned("peer-2"))

	pool.SetPeerRange("peer-2", 1, 100)
	assert.NotNil(t, pool.peers["peer-2"])
}

// Delta 5d: a peer walking its advertised range backwards is either lying or
// has been reset; either way it cannot serve what it previously claimed.
func TestAPeerReportingALowerHeightThanBeforeIsRemovedAndBanned(t *testing.T) {
	pool := newTestPool(t, 1)

	pool.SetPeerRange("peer-3", 1, 100)
	pool.SetPeerRange("peer-3", 1, 50)

	assert.Nil(t, pool.peers["peer-3"])
	assert.True(t, pool.IsPeerBanned("peer-3"))
}

func TestAPeerReportingAHigherBaseThanBeforeIsBanned(t *testing.T) {
	pool := newTestPool(t, 1)

	// Advertising a base that has moved backwards -- claiming to retain less
	// than before is fine; claiming to retain more is not.
	pool.SetPeerRange("peer-4", 100, 1000)
	pool.SetPeerRange("peer-4", 50, 1000)

	assert.Nil(t, pool.peers["peer-4"])
	assert.True(t, pool.IsPeerBanned("peer-4"))
}

// Delta 5c: bans expire, so a peer that was dropped for a transient reason is
// not excluded for the rest of a multi-week run.
func TestExpiredBansArePrunedByRemoveTimedoutPeers(t *testing.T) {
	pool := newTestPool(t, 1)

	pool.mtx.Lock()
	pool.bannedPeers["stale"] = time.Now().Add(-61 * time.Second)
	pool.bannedPeers["fresh"] = time.Now()
	pool.mtx.Unlock()

	assert.False(t, pool.IsPeerBanned("stale"))
	assert.True(t, pool.IsPeerBanned("fresh"))

	// removeTimedoutPeers takes pool.mtx itself in tendermint 0.34, unlike
	// cometbft 0.38 where the caller holds it.
	pool.removeTimedoutPeers()

	pool.mtx.Lock()
	_, staleStillTracked := pool.bannedPeers["stale"]
	_, freshStillTracked := pool.bannedPeers["fresh"]
	pool.mtx.Unlock()

	assert.False(t, staleStillTracked, "expired ban was never pruned")
	assert.True(t, freshStillTracked)
}

// Delta 7: the feed retries one peer's request without removing anybody.
// RedoRequest, which 0.34 does have, removes whichever peer holds it.
func TestRedoRequestFromOnlyRetriesThatPeersRequest(t *testing.T) {
	pool := newTestPool(t, 10)

	seedBlock(t, pool, 10, "peer-a")
	assert.NotNil(t, pool.requesters[10].getBlock())

	// A peer that never held this request must not clear it.
	pool.RedoRequestFrom(10, "peer-b")
	assert.NotNil(t, pool.requesters[10].getBlock(), "another peer's redo cleared the block")

	assert.True(t, pool.requesters[10].didRequestFrom("peer-a"))
	assert.False(t, pool.requesters[10].didRequestFrom("peer-b"))
}

func TestRedoRequestFromIsANoOpForAHeightNeverRequested(t *testing.T) {
	pool := newTestPool(t, 10)

	assert.NotPanics(t, func() { pool.RedoRequestFrom(999, "peer-a") })
}

// Upstream behaviour the feed depends on, asserted here because the feed's
// two-block lookahead is what supplies the seen-commit for block persistence.
func TestPeekTwoBlocksYieldsNothingUntilTwoContiguousBlocksArrive(t *testing.T) {
	pool := newTestPool(t, 10)

	first, second := pool.PeekTwoBlocks()
	assert.Nil(t, first)
	assert.Nil(t, second)

	seedBlock(t, pool, 10, "peer-a")
	first, second = pool.PeekTwoBlocks()
	assert.NotNil(t, first)
	assert.Nil(t, second, "a single block must not be peekable as a pair")

	seedBlock(t, pool, 11, "peer-a")
	first, second = pool.PeekTwoBlocks()
	assert.Equal(t, int64(10), first.Height)
	assert.Equal(t, int64(11), second.Height)
}
