package block_feed

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Every feed the sync loop can select must satisfy BlockFeed in full. Before
// IsSynced was promoted onto the interface, sync.go reached for it on the
// concrete aggregate type, which is what forced callers to declare their own
// narrower interface locally.
var (
	_ BlockFeed = (*AggregateSubscription)(nil)
	_ BlockFeed = (*RPCSubscription)(nil)
	_ BlockFeed = (*WSSubscription)(nil)
	_ BlockFeed = (*FileSubscription)(nil)
)

func TestRPCFeedNeverClaimsToFollowTheTip(t *testing.T) {
	feed, err := NewRpcSubscription([]string{"http://localhost:26657"})
	assert.NoError(t, err)

	// The RPC feed replays a bounded range of past blocks on request, so it
	// has no tip to be at.
	assert.False(t, feed.IsSynced())
}

func TestWebsocketFeedIsNotSyncedBeforeItConnects(t *testing.T) {
	feed, err := NewWSSubscription([]string{"ws://localhost:26657/websocket"})
	assert.NoError(t, err)

	assert.False(t, feed.IsSynced())
}

func TestClosingAWebsocketFeedThatNeverConnectedSucceeds(t *testing.T) {
	feed, err := NewWSSubscription([]string{"ws://localhost:26657/websocket"})
	assert.NoError(t, err)

	// The aggregate feed's reconnect path reaches Close before Subscribe has
	// ever established a connection.
	assert.NoError(t, feed.Close())
}
