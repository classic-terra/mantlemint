package p2p

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/tendermint/tendermint/crypto/ed25519"
	"github.com/tendermint/tendermint/libs/log"
	"github.com/tendermint/tendermint/p2p"
	"github.com/tendermint/tendermint/types"
	block_feed "github.com/terra-money/mantlemint/block_feed"
)

const testChainID = "verification-1"

// validatorGroup is a validator set together with the keys that can sign for
// it. Commit verification needs genuine signatures, so this keeps the keys.
type validatorGroup struct {
	set  *types.ValidatorSet
	keys []ed25519.PrivKey
}

// newValidatorGroup builds size validators of equal voting power. The keys are
// reordered to match the set, because NewValidatorSet sorts its members and the
// index of a signature in a commit must be the index of its validator.
func newValidatorGroup(t *testing.T, size int) *validatorGroup {
	t.Helper()

	byAddress := make(map[string]ed25519.PrivKey, size)
	validators := make([]*types.Validator, size)
	for i := 0; i < size; i++ {
		key := ed25519.GenPrivKey()
		validators[i] = types.NewValidator(key.PubKey(), 10)
		byAddress[validators[i].Address.String()] = key
	}

	set := types.NewValidatorSet(validators)
	keys := make([]ed25519.PrivKey, len(set.Validators))
	for i, validator := range set.Validators {
		keys[i] = byAddress[validator.Address.String()]
	}

	return &validatorGroup{set: set, keys: keys}
}

// commit is a genuine, fully signed precommit set for the block at height.
func (g *validatorGroup) commit(t *testing.T, height int64, blockID types.BlockID) *types.Commit {
	t.Helper()

	timestamp := time.Unix(1_700_000_000+height, 0).UTC()
	signatures := make([]types.CommitSig, len(g.keys))
	for i, validator := range g.set.Validators {
		signatures[i] = types.CommitSig{
			BlockIDFlag:      types.BlockIDFlagCommit,
			ValidatorAddress: validator.Address,
			Timestamp:        timestamp,
		}
	}

	// The sign bytes are read back out of the commit, so every field a
	// validator signs over is already in place before we sign.
	commit := &types.Commit{Height: height, Round: 0, BlockID: blockID, Signatures: signatures}
	for i := range signatures {
		signature, err := g.keys[i].Sign(commit.VoteSignBytes(testChainID, int32(i)))
		assert.Nil(t, err)
		commit.Signatures[i].Signature = signature
	}

	return commit
}

// testChain is a run of blocks in which every block carries a real signed
// commit for the block below it, which is the shape blocksync delivers and the
// only shape VerifyCommitLight accepts. Tendermint 0.34 has no extended commit,
// so this next-block LastCommit is the whole of the proof.
type testChain struct {
	groupFor func(height int64) *validatorGroup
	blocks   map[int64]*types.Block
	ids      map[int64]types.BlockID
	commits  map[int64]*types.Commit
}

func buildChain(t *testing.T, start int64, count int, groupFor func(height int64) *validatorGroup) *testChain {
	t.Helper()

	chain := &testChain{
		groupFor: groupFor,
		blocks:   make(map[int64]*types.Block),
		ids:      make(map[int64]types.BlockID),
		commits:  make(map[int64]*types.Commit),
	}

	// The block at start still needs a LastCommit to hash. Nothing ever
	// verifies it, because verifying height H reads the commit inside H+1.
	previous := &types.Commit{Height: start - 1, BlockID: types.BlockID{Hash: []byte("chain-start-hash-0000000000000000")}}
	for i := 0; i < count; i++ {
		height := start + int64(i)
		block := chain.makeBlock(t, height, previous)
		chain.blocks[height] = block
		chain.ids[height] = blockIDOf(t, block)
		previous = groupFor(height).commit(t, height, chain.ids[height])
		chain.commits[height] = previous
	}

	return chain
}

func (c *testChain) makeBlock(t *testing.T, height int64, lastCommit *types.Commit) *types.Block {
	t.Helper()

	block := types.MakeBlock(height, []types.Tx{types.Tx(fmt.Sprintf("tx-%d", height))}, lastCommit, nil)
	block.ChainID = testChainID
	block.Time = time.Unix(1_700_000_000+height, 0).UTC()
	block.ValidatorsHash = c.groupFor(height).set.Hash()
	block.NextValidatorsHash = c.groupFor(height + 1).set.Hash()
	block.ProposerAddress = c.groupFor(height).set.Validators[0].Address

	return block
}

// tamperedCommit is the chain's real commit for height with the first
// validator's signature corrupted. It is the first validator deliberately:
// light verification stops once it has seen more than two thirds of the voting
// power, so a corruption at the end of the set can go unread.
func (c *testChain) tamperedCommit(height int64) *types.Commit {
	original := c.commits[height]
	signatures := append([]types.CommitSig(nil), original.Signatures...)
	corrupted := append([]byte(nil), signatures[0].Signature...)
	corrupted[0] ^= 0xff
	signatures[0].Signature = corrupted

	return &types.Commit{Height: original.Height, Round: original.Round, BlockID: original.BlockID, Signatures: signatures}
}

func blockIDOf(t *testing.T, block *types.Block) types.BlockID {
	t.Helper()

	partSet := block.MakePartSet(types.BlockPartSizeBytes)

	return types.BlockID{Hash: block.Hash(), PartSetHeader: partSet.Header()}
}

// stubValidators is the flushed view the feed verifies against: a validator set
// per height and the height injection has reached.
type stubValidators struct {
	mtx    sync.Mutex
	sets   map[int64]*types.ValidatorSet
	err    error
	latest int64
	asked  []int64
}

func newStubValidators(latest int64) *stubValidators {
	return &stubValidators{sets: make(map[int64]*types.ValidatorSet), latest: latest}
}

func (v *stubValidators) Validators(height int64) (*types.ValidatorSet, error) {
	v.mtx.Lock()
	defer v.mtx.Unlock()

	v.asked = append(v.asked, height)
	if v.err != nil {
		return nil, v.err
	}
	set, ok := v.sets[height]
	if !ok {
		return nil, fmt.Errorf("no validator set at height %d", height)
	}

	return set, nil
}

func (v *stubValidators) LatestHeight() int64 {
	v.mtx.Lock()
	defer v.mtx.Unlock()

	return v.latest
}

func (v *stubValidators) set(height int64, group *validatorGroup) {
	v.mtx.Lock()
	defer v.mtx.Unlock()

	v.sets[height] = group.set
}

func (v *stubValidators) flush(height int64) {
	v.mtx.Lock()
	defer v.mtx.Unlock()

	v.latest = height
}

func (v *stubValidators) fail(err error) {
	v.mtx.Lock()
	defer v.mtx.Unlock()

	v.err = err
}

func (v *stubValidators) highestAsked() int64 {
	v.mtx.Lock()
	defer v.mtx.Unlock()

	var highest int64
	for _, height := range v.asked {
		if height > highest {
			highest = height
		}
	}

	return highest
}

// stubSource stands in for the reactor: it owns a pool that is not running, so
// the test decides exactly which peer served which height, and it records every
// peer the feed asked to drop.
type stubSource struct {
	pool *BlockPool

	mtx        sync.Mutex
	dropped    []p2p.ID
	lastStatus time.Time
}

func newStubSource(t *testing.T, start int64) *stubSource {
	t.Helper()

	pool := NewBlockPool(start, make(chan BlockRequest, 100), make(chan PeerError, 100))
	pool.SetLogger(log.TestingLogger())

	return &stubSource{pool: pool, lastStatus: time.Now()}
}

func (s *stubSource) Pool() *BlockPool { return s.pool }

func (s *stubSource) DropPeer(peerID p2p.ID, _ error) {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	s.dropped = append(s.dropped, peerID)
}

func (s *stubSource) LastStatusUpdate() time.Time {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	return s.lastStatus
}

func (s *stubSource) sawStatusAt(at time.Time) {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	s.lastStatus = at
}

func (s *stubSource) drops() []p2p.ID {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	return append([]p2p.ID(nil), s.dropped...)
}

// serve installs a block at its height as a peer's answer to our request.
// Calling it again after the feed dropped the previous server is the refetch
// the pool's requester routine would perform.
func serve(t *testing.T, pool *BlockPool, block *types.Block, peerID p2p.ID) {
	t.Helper()

	pool.mtx.Lock()
	requester, ok := pool.requesters[block.Height]
	if !ok {
		requester = newBPRequester(pool, block.Height)
		pool.requesters[block.Height] = requester
	}
	requester.mtx.Lock()
	requester.peerID = peerID
	requester.block = nil
	requester.mtx.Unlock()
	pool.mtx.Unlock()

	pool.AddBlock(peerID, block, block.Size())
}

func newTestSubscription(t *testing.T, source *stubSource, validators *stubValidators) *Subscription {
	t.Helper()

	subscription, err := NewSubscription(SubscriptionConfig{
		ChainID:      testChainID,
		Source:       source,
		Validators:   validators,
		PollInterval: time.Millisecond,
	})
	assert.Nil(t, err)
	t.Cleanup(func() { assert.Nil(t, subscription.Close()) })

	return subscription
}

func subscribe(t *testing.T, subscription *Subscription) chan *block_feed.BlockResult {
	t.Helper()

	blocks, err := subscription.Subscribe(0)
	assert.Nil(t, err)

	return blocks
}

func awaitBlock(t *testing.T, blocks chan *block_feed.BlockResult) *block_feed.BlockResult {
	t.Helper()

	select {
	case result := <-blocks:
		assert.NotNil(t, result)
		assert.NotNil(t, result.Block)
		assert.NotNil(t, result.BlockID)
		return result
	case <-time.After(10 * time.Second):
		t.Fatal("the feed emitted no block")
		return nil
	}
}

func assertNoBlock(t *testing.T, blocks chan *block_feed.BlockResult, within time.Duration) {
	t.Helper()

	select {
	case result := <-blocks:
		t.Fatalf("the feed emitted block %d when it should have emitted nothing", result.Block.Height)
	case <-time.After(within):
	}
}

func awaitDrops(t *testing.T, source *stubSource, count int) []p2p.ID {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if drops := source.drops(); len(drops) >= count {
			return drops
		}
		time.Sleep(5 * time.Millisecond)
	}

	t.Fatalf("expected %d peer drop(s), saw %d", count, len(source.drops()))
	return nil
}

func awaitStall(t *testing.T, subscription *Subscription) error {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if reason := subscription.StallReason(); reason != nil {
			return reason
		}
		time.Sleep(5 * time.Millisecond)
	}

	t.Fatal("the feed never reported a stall")
	return nil
}

// --- construction -----------------------------------------------------------

func TestNewSubscriptionRejectsAnIncompleteConfig(t *testing.T) {
	source := newStubSource(t, 1)
	validators := newStubValidators(0)

	_, err := NewSubscription(SubscriptionConfig{Source: source, Validators: validators})
	assert.Error(t, err, "a missing chain id must be rejected: it is part of what validators sign")

	_, err = NewSubscription(SubscriptionConfig{ChainID: testChainID, Validators: validators})
	assert.Error(t, err)

	_, err = NewSubscription(SubscriptionConfig{ChainID: testChainID, Source: source})
	assert.Error(t, err)
}

func TestSubscribingTwiceIsRefused(t *testing.T) {
	source := newStubSource(t, 1)
	subscription := newTestSubscription(t, source, newStubValidators(0))

	_ = subscribe(t, subscription)

	_, err := subscription.Subscribe(0)
	assert.Error(t, err)
}

func TestClosingWithoutSubscribingIsHarmless(t *testing.T) {
	source := newStubSource(t, 1)
	subscription, err := NewSubscription(SubscriptionConfig{
		ChainID: testChainID, Source: source, Validators: newStubValidators(0),
	})
	assert.Nil(t, err)

	assert.Nil(t, subscription.Close())
	assert.Nil(t, subscription.Close(), "Close must be idempotent")

	_, err = subscription.Subscribe(0)
	assert.Error(t, err, "a closed feed must not start a loop")
}

// --- the happy path ---------------------------------------------------------

func TestAVerifiedBlockIsEmittedWithItsIDAndSeenCommit(t *testing.T) {
	group := newValidatorGroup(t, 4)
	groupFor := func(int64) *validatorGroup { return group }
	chain := buildChain(t, 4724001, 3, groupFor)

	source := newStubSource(t, 4724001)
	validators := newStubValidators(4724000)
	validators.set(4724001, group)

	subscription := newTestSubscription(t, source, validators)
	blocks := subscribe(t, subscription)

	serve(t, source.pool, chain.blocks[4724001], "peer-a")
	serve(t, source.pool, chain.blocks[4724002], "peer-a")

	result := awaitBlock(t, blocks)
	assert.Equal(t, int64(4724001), result.Block.Height)
	assert.Equal(t, chain.ids[4724001], *result.BlockID)

	// The commit that proved the block travels with it, because that is what
	// persisting it requires and it cannot be recovered from the block alone.
	assert.NotNil(t, result.SeenCommit, "a persisting sync loop has no commit without this")
	assert.Equal(t, chain.blocks[4724002].LastCommit, result.SeenCommit)
	assert.Equal(t, int64(4724001), result.SeenCommit.Height)

	assert.Empty(t, source.drops())
	assert.Nil(t, subscription.StallReason())
}

// The chain's very first block is a regular block; genesis establishes the
// state before it. An archive that starts one height later is silently
// unusable, which is why this height in particular is exercised.
func TestTheChainsFirstBlockIsEmittedLikeAnyOther(t *testing.T) {
	group := newValidatorGroup(t, 4)
	groupFor := func(int64) *validatorGroup { return group }
	chain := buildChain(t, 4724001, 2, groupFor)

	source := newStubSource(t, 4724001)
	validators := newStubValidators(4724000)
	validators.set(4724001, group)

	subscription := newTestSubscription(t, source, validators)
	blocks := subscribe(t, subscription)

	serve(t, source.pool, chain.blocks[4724001], "archive-1")
	serve(t, source.pool, chain.blocks[4724002], "archive-1")

	assert.Equal(t, int64(4724001), awaitBlock(t, blocks).Block.Height)
}

func TestBlocksAreEmittedInHeightOrder(t *testing.T) {
	group := newValidatorGroup(t, 4)
	groupFor := func(int64) *validatorGroup { return group }
	chain := buildChain(t, 100, 4, groupFor)

	source := newStubSource(t, 100)
	validators := newStubValidators(99)
	for height := int64(100); height <= 103; height++ {
		validators.set(height, group)
	}

	subscription := newTestSubscription(t, source, validators)
	blocks := subscribe(t, subscription)

	// Two peers, alternating, which is what the pool actually does.
	serve(t, source.pool, chain.blocks[100], "peer-a")
	serve(t, source.pool, chain.blocks[101], "peer-b")
	serve(t, source.pool, chain.blocks[102], "peer-a")

	first := awaitBlock(t, blocks)
	assert.Equal(t, int64(100), first.Block.Height)

	// Injection has to catch up before the next height may be verified.
	validators.flush(100)

	second := awaitBlock(t, blocks)
	assert.Equal(t, int64(101), second.Block.Height)
}

func TestAValidatorSetChangeBetweenHeightsIsHonoured(t *testing.T) {
	first := newValidatorGroup(t, 4)
	second := newValidatorGroup(t, 4)
	groupFor := func(height int64) *validatorGroup {
		if height >= 101 {
			return second
		}
		return first
	}
	chain := buildChain(t, 100, 3, groupFor)

	source := newStubSource(t, 100)
	validators := newStubValidators(99)
	validators.set(100, first)
	validators.set(101, second)

	subscription := newTestSubscription(t, source, validators)
	blocks := subscribe(t, subscription)

	serve(t, source.pool, chain.blocks[100], "peer-a")
	serve(t, source.pool, chain.blocks[101], "peer-a")

	assert.Equal(t, int64(100), awaitBlock(t, blocks).Block.Height)

	validators.flush(100)
	serve(t, source.pool, chain.blocks[102], "peer-a")

	// 101 is signed by the *new* set. Verifying it against the old one would
	// fail, which is exactly the boundary verification exists to catch.
	assert.Equal(t, int64(101), awaitBlock(t, blocks).Block.Height)
	assert.Empty(t, source.drops())
}

// --- back-pressure ----------------------------------------------------------

func TestNothingIsEmittedUntilBothBlocksArrive(t *testing.T) {
	group := newValidatorGroup(t, 4)
	groupFor := func(int64) *validatorGroup { return group }
	chain := buildChain(t, 100, 2, groupFor)

	source := newStubSource(t, 100)
	validators := newStubValidators(99)
	validators.set(100, group)

	subscription := newTestSubscription(t, source, validators)
	blocks := subscribe(t, subscription)

	// H alone proves nothing: its commit lives in H+1.
	serve(t, source.pool, chain.blocks[100], "peer-a")
	assertNoBlock(t, blocks, 150*time.Millisecond)

	serve(t, source.pool, chain.blocks[101], "peer-a")
	assert.Equal(t, int64(100), awaitBlock(t, blocks).Block.Height)
}

// The state store can only serve validator sets a little past the flushed
// height, so verification must never pipeline ahead of injection.
func TestVerificationNeverRunsMoreThanOneHeightAheadOfTheFlushedView(t *testing.T) {
	group := newValidatorGroup(t, 4)
	groupFor := func(int64) *validatorGroup { return group }
	chain := buildChain(t, 100, 5, groupFor)

	source := newStubSource(t, 100)
	// Nothing has been flushed beyond 99, so only height 100 may be verified.
	validators := newStubValidators(99)
	for height := int64(100); height <= 104; height++ {
		validators.set(height, group)
	}

	subscription := newTestSubscription(t, source, validators)
	blocks := subscribe(t, subscription)

	for height := int64(100); height <= 103; height++ {
		serve(t, source.pool, chain.blocks[height], "peer-a")
	}

	assert.Equal(t, int64(100), awaitBlock(t, blocks).Block.Height)

	// The sync loop has not acknowledged 100 yet, so 101 must not be verified.
	assertNoBlock(t, blocks, 200*time.Millisecond)
	assert.LessOrEqual(t, validators.highestAsked(), int64(100),
		"the feed read a validator set beyond what the flushed view can serve")
}

// --- verification failure ---------------------------------------------------

func TestABlockWhoseCommitDoesNotVerifyIsNotEmitted(t *testing.T) {
	group := newValidatorGroup(t, 4)
	groupFor := func(int64) *validatorGroup { return group }
	chain := buildChain(t, 100, 3, groupFor)

	source := newStubSource(t, 100)
	validators := newStubValidators(99)
	validators.set(100, group)

	subscription := newTestSubscription(t, source, validators)
	blocks := subscribe(t, subscription)

	// 101 carries a corrupted commit for 100, so 100 cannot be proved.
	tampered := chain.makeBlock(t, 101, chain.tamperedCommit(100))
	serve(t, source.pool, chain.blocks[100], "honest-peer")
	serve(t, source.pool, tampered, "lying-peer")

	assertNoBlock(t, blocks, 300*time.Millisecond)
	assert.NotEmpty(t, awaitDrops(t, source, 1))
}

// VerifyCommitLight cannot say which of the two blocks is at fault, so both
// servers go. Dropping only H's server leaves the bad H+1 in the pool and every
// refetch of H fails against the same commit.
func TestBothServersOfAFailedPairAreDropped(t *testing.T) {
	group := newValidatorGroup(t, 4)
	groupFor := func(int64) *validatorGroup { return group }
	chain := buildChain(t, 100, 3, groupFor)

	source := newStubSource(t, 100)
	validators := newStubValidators(99)
	validators.set(100, group)

	subscription := newTestSubscription(t, source, validators)
	_ = subscribe(t, subscription)

	tampered := chain.makeBlock(t, 101, chain.tamperedCommit(100))
	serve(t, source.pool, chain.blocks[100], "server-of-100")
	serve(t, source.pool, tampered, "server-of-101")

	dropped := awaitDrops(t, source, 2)
	assert.Contains(t, dropped, p2p.ID("server-of-100"))
	assert.Contains(t, dropped, p2p.ID("server-of-101"))
}

// After a rejection the feed must be able to accept the same height from a
// different peer, rather than freezing there.
func TestAHeightRecoversWhenAnotherPeerServesItCorrectly(t *testing.T) {
	group := newValidatorGroup(t, 4)
	groupFor := func(int64) *validatorGroup { return group }
	chain := buildChain(t, 100, 3, groupFor)

	source := newStubSource(t, 100)
	validators := newStubValidators(99)
	validators.set(100, group)

	subscription := newTestSubscription(t, source, validators)
	blocks := subscribe(t, subscription)

	tampered := chain.makeBlock(t, 101, chain.tamperedCommit(100))
	serve(t, source.pool, chain.blocks[100], "liar-a")
	serve(t, source.pool, tampered, "liar-b")

	awaitDrops(t, source, 2)

	// An honest peer refetches both heights, as the pool's requester would.
	serve(t, source.pool, chain.blocks[100], "honest-peer")
	serve(t, source.pool, chain.blocks[101], "honest-peer")

	assert.Equal(t, int64(100), awaitBlock(t, blocks).Block.Height)
}

// A local read failure is never a peer's fault: charging it to peers would burn
// the verification budget and end in a false "your state is wrong" verdict
// against an honest peer set.
func TestALocalValidatorReadFailureDropsNobody(t *testing.T) {
	group := newValidatorGroup(t, 4)
	groupFor := func(int64) *validatorGroup { return group }
	chain := buildChain(t, 100, 3, groupFor)

	source := newStubSource(t, 100)
	validators := newStubValidators(99)
	validators.fail(errors.New("the state store is unavailable"))

	subscription := newTestSubscription(t, source, validators)
	blocks := subscribe(t, subscription)

	serve(t, source.pool, chain.blocks[100], "peer-a")
	serve(t, source.pool, chain.blocks[101], "peer-a")

	reason := awaitStall(t, subscription)
	assert.Contains(t, reason.Error(), "dropping no peers")
	assert.Empty(t, source.drops())
	assertNoBlock(t, blocks, 100*time.Millisecond)
	assert.False(t, subscription.isFatal(), "a local read failure is recoverable")
}

// Once every connected peer has failed the same height and there is nobody left
// to try, the feed stops rather than banning its way to zero peers in silence.
func TestTheFeedDiesWhenEveryRemainingPeerFailsTheSameHeight(t *testing.T) {
	group := newValidatorGroup(t, 4)
	groupFor := func(int64) *validatorGroup { return group }
	chain := buildChain(t, 100, 3, groupFor)

	source := newStubSource(t, 100)
	validators := newStubValidators(99)
	validators.set(100, group)

	subscription := newTestSubscription(t, source, validators)
	_ = subscribe(t, subscription)

	tampered := chain.makeBlock(t, 101, chain.tamperedCommit(100))
	peers := []p2p.ID{"peer-a", "peer-b", "peer-c"}
	for _, peer := range peers {
		serve(t, source.pool, chain.blocks[100], peer)
		serve(t, source.pool, tampered, peer)
		time.Sleep(20 * time.Millisecond)
	}

	select {
	case <-subscription.Dead():
		assert.Error(t, subscription.DeathReason())
		assert.Contains(t, subscription.DeathReason().Error(), "local state")
	case <-time.After(10 * time.Second):
		t.Fatal("the feed neither recovered nor died")
	}
}

// --- retention --------------------------------------------------------------

// Nothing in the pool reports this: the requesters simply never find a peer and
// wait forever. For a genesis sync it is the most likely misconfiguration,
// because ordinary peers prune and only archive nodes do not.
func TestPeersThatHavePrunedPastTheNextHeightStallLoudly(t *testing.T) {
	source := newStubSource(t, 4724001)
	validators := newStubValidators(4724000)

	subscription := newTestSubscription(t, source, validators)
	_ = subscribe(t, subscription)

	// A peer at the tip that retains nothing near chain start.
	source.pool.SetPeerRange("pruned-peer", 30000000, 30483133)

	reason := awaitStall(t, subscription)
	assert.Contains(t, reason.Error(), "4724001")
	assert.Contains(t, reason.Error(), "archive peer")
	assert.False(t, subscription.isFatal(), "a peer that prunes may be replaced by one that has not")
}

func TestHavingNoPeersAtAllIsChurnRatherThanARetentionStall(t *testing.T) {
	source := newStubSource(t, 4724001)
	subscription := newTestSubscription(t, source, newStubValidators(4724000))
	_ = subscribe(t, subscription)

	time.Sleep(100 * time.Millisecond)
	assert.Nil(t, subscription.StallReason(), "zero peers is churn; the status ticker reports the change")
}

func TestARetentionStallClearsWhenAnArchivePeerAppears(t *testing.T) {
	source := newStubSource(t, 4724001)
	subscription := newTestSubscription(t, source, newStubValidators(4724000))
	_ = subscribe(t, subscription)

	source.pool.SetPeerRange("pruned-peer", 30000000, 30483133)
	awaitStall(t, subscription)

	source.pool.SetPeerRange("archive-peer", 4724001, 30483133)

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if subscription.StallReason() == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the stall never cleared: %v", subscription.StallReason())
}

// --- IsSynced ---------------------------------------------------------------

func TestAFeedThatHasSeenNoPeerIsNotSynced(t *testing.T) {
	source := newStubSource(t, 100)
	subscription := newTestSubscription(t, source, newStubValidators(100))

	assert.False(t, subscription.IsSynced(), "IsSynced must be safe and false before Subscribe")
}

// A genesis sync is millions of blocks behind for weeks, and must say so.
func TestAFeedFarBehindTheTipIsNotSynced(t *testing.T) {
	source := newStubSource(t, 4724001)
	validators := newStubValidators(4724001)
	subscription := newTestSubscription(t, source, validators)

	source.pool.SetPeerRange("archive-a", 4724001, 30483133)
	source.pool.SetPeerRange("archive-b", 4724001, 30483133)

	assert.False(t, subscription.IsSynced())
}

func TestAFeedAtTheTipIsSynced(t *testing.T) {
	source := newStubSource(t, 30483133)
	validators := newStubValidators(30483132)
	subscription := newTestSubscription(t, source, validators)

	source.pool.SetPeerRange("peer-a", 1, 30483133)
	source.pool.SetPeerRange("peer-b", 1, 30483133)

	assert.True(t, subscription.IsSynced())
}

// A peer that stopped answering status requests cannot vouch for the tip,
// however recently it connected.
func TestAFeedWhosePeersStoppedAnsweringIsNotSynced(t *testing.T) {
	source := newStubSource(t, 30483133)
	validators := newStubValidators(30483132)
	subscription := newTestSubscription(t, source, validators)

	source.pool.SetPeerRange("peer-a", 1, 30483133)
	source.pool.SetPeerRange("peer-b", 1, 30483133)
	assert.True(t, subscription.IsSynced())

	source.sawStatusAt(time.Now().Add(-2 * defaultStalenessWindow))
	assert.False(t, subscription.IsSynced())
}

// Peer status responses are unvalidated, so one peer advertising an
// implausible height must not be able to decide on its own that we are behind.
func TestALonePeerClaimOfAnImplausibleHeightIsIgnored(t *testing.T) {
	source := newStubSource(t, 30483133)
	validators := newStubValidators(30483132)
	subscription := newTestSubscription(t, source, validators)

	source.pool.SetPeerRange("honest-a", 1, 30483133)
	source.pool.SetPeerRange("honest-b", 1, 30483133)
	source.pool.SetPeerRange("liar", 1, 99999999)

	assert.True(t, subscription.IsSynced(), "one unverifiable claim must not hold a healthy node at unsynced")
}

// --- shutdown ---------------------------------------------------------------

func TestClosingReleasesALoopBlockedOnTheEmitSend(t *testing.T) {
	group := newValidatorGroup(t, 4)
	groupFor := func(int64) *validatorGroup { return group }
	chain := buildChain(t, 100, 3, groupFor)

	source := newStubSource(t, 100)
	validators := newStubValidators(99)
	validators.set(100, group)

	subscription, err := NewSubscription(SubscriptionConfig{
		ChainID: testChainID, Source: source, Validators: validators, PollInterval: time.Millisecond,
	})
	assert.Nil(t, err)
	_, err = subscription.Subscribe(0)
	assert.Nil(t, err)

	// Nobody ever reads the emit channel, so the loop blocks in the send.
	serve(t, source.pool, chain.blocks[100], "peer-a")
	serve(t, source.pool, chain.blocks[101], "peer-a")
	time.Sleep(100 * time.Millisecond)

	done := make(chan error, 1)
	go func() { done <- subscription.Close() }()

	select {
	case err := <-done:
		assert.Nil(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Close hung on a loop blocked in the emit send")
	}
}

func TestStallReasonsNameTheHeightAndThePeerCount(t *testing.T) {
	source := newStubSource(t, 4724001)
	subscription := newTestSubscription(t, source, newStubValidators(4724000))
	_ = subscribe(t, subscription)

	source.pool.SetPeerRange("pruned-a", 30000000, 30483133)
	source.pool.SetPeerRange("pruned-b", 30000000, 30483133)

	reason := awaitStall(t, subscription)
	// An operator reads this at 3am; it has to carry the numbers.
	assert.True(t, strings.Contains(reason.Error(), "2 connected peers"), reason.Error())
	assert.Contains(t, reason.Error(), "30000000")
}
