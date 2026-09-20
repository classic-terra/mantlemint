package p2p

import (
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/tendermint/tendermint/p2p"
	"github.com/tendermint/tendermint/types"
	block_feed "github.com/terra-money/mantlemint/block_feed"
)

var (
	_ block_feed.BlockFeed = (*Subscription)(nil)
	_ BlockSource          = (*Reactor)(nil)
)

const (
	// defaultPollInterval is how long the emit loop waits when there is nothing
	// to do: the next two blocks have not both arrived, injection has not
	// caught up, or we are stalled. It only paces an otherwise idle loop, so it
	// is short.
	defaultPollInterval = 10 * time.Millisecond

	// defaultStalenessWindow is how old the last peer observation or the last
	// status response may be before IsSynced stops believing we are at tip. It
	// is comfortably longer than the reactor's 10-second status interval, so
	// ordinary peer churn never flips /health, but short enough that a node
	// whose peers have all gone quiet admits it.
	defaultStalenessWindow = 60 * time.Second

	// stallLogInterval rate-limits the stall log. A stall is loud when it
	// starts and stays audible while it lasts, without filling the log at the
	// poll interval.
	stallLogInterval = 30 * time.Second

	// maxVerificationFailures is how many distinct peers may fail the same
	// height before we conclude the fault is ours rather than theirs. A wrong
	// local validator set fails against every honest peer, and the observed
	// peer set is only a handful of nodes, so banning our way through it would
	// leave us with no peers and no diagnosis.
	maxVerificationFailures = 3
)

// ValidatorSource supplies the validator set a block's commit is verified
// against, plus the height everything has been flushed to.
//
// It is deliberately narrow and structural: *rpc.SyncedChainData satisfies it
// with methods it already has, and this package does not import rpc. Reading
// through that flushed view -- not through mantlemint.Instance -- matters
// twice over. Instance.Inject writes its last state unguarded and its mutex is
// never locked, so reading it from the feed goroutine is a data race; and it is
// one block ahead, because the unbuffered emit channel returns when the sync
// loop receives, before Inject has run.
type ValidatorSource interface {
	// Validators returns the validator set that signed the commit for height.
	Validators(height int64) (*types.ValidatorSet, error)

	// LatestHeight is the last height whose block and state are fully written.
	LatestHeight() int64
}

// BlockSource is the narrow slice of *Reactor the subscription drives: the pool
// it fills, the peer drop it performs on the switch, and when it last heard a
// peer say where its tip is.
type BlockSource interface {
	// Pool is the block pool the subscription peeks and pops.
	Pool() *BlockPool

	// DropPeer disconnects a peer that served a block we could not verify.
	DropPeer(peerID p2p.ID, reason error)

	// LastStatusUpdate is when a peer last answered a status request. The zero
	// time means never.
	LastStatusUpdate() time.Time
}

// SubscriptionConfig configures the p2p block feed.
type SubscriptionConfig struct {
	// ChainID is the network whose commits we verify. A wrong value fails every
	// signature, because the chain ID is part of what validators sign.
	ChainID string

	// Source is the reactor whose pool the feed drains.
	Source BlockSource

	// Validators reads validator sets through the flushed view.
	Validators ValidatorSource

	// PollInterval overrides how long an idle loop waits. Tests shorten it;
	// production leaves it zero.
	PollInterval time.Duration

	// StalenessWindow overrides how stale peer observations may be before
	// IsSynced reports false.
	StalenessWindow time.Duration
}

// Subscription is the p2p implementation of block_feed.BlockFeed. It drains the
// pool the reactor fills, verifies each block's commit against the validator
// set for that block's own height, and emits it.
//
// The verification is not garnish. Mantlemint runs fauxMerkle and patches
// AppHash rather than computing it, and mantlemint.Inject never checks a
// block's own commit -- ApplyBlock's validateBlock only catches a forged block
// N once N+1 arrives. This is where trust in the block source is established.
//
// It never emits nil: the sync loop dereferences the block with no nil check,
// and unlike the websocket feed this one has no reconnect sentinel to signal.
// For the same reason the emit channel is never closed -- a closed channel
// hands the sync loop a nil block immediately.
type Subscription struct {
	chainID         string
	source          BlockSource
	validators      ValidatorSource
	pollInterval    time.Duration
	stalenessWindow time.Duration

	// emit is UNBUFFERED, and must stay that way. The send returns only once
	// the sync loop has taken the block, which is what keeps verification
	// lockstep with injection: we never verify more than one height beyond the
	// flushed height. Tendermint's state store can only serve validator sets up
	// to two heights past what has been flushed, so a buffer of even one would
	// let verification run ahead until every validator read fails.
	emit chan *block_feed.BlockResult

	quit chan struct{}
	done chan struct{}

	startOnce sync.Once
	closeOnce sync.Once

	// now is the clock, swapped in tests.
	now func() time.Time

	// dead is closed once the feed will never emit another block. The sync
	// loop selects on it, so a terminally dead feed stops the process with a
	// distinct exit code instead of leaving it idling and reporting nothing
	// worse than "catching up".
	dead     chan struct{}
	deadOnce sync.Once

	mtx sync.Mutex
	// stall is why the feed is currently making no progress, nil when healthy.
	stall error
	// fatal marks a stall the feed cannot recover from on its own.
	fatal bool
	// deathReason is why the feed died, read after dead is closed.
	deathReason error
	// lastStallLog rate-limits the stall log.
	lastStallLog time.Time
	// failureHeight and failedPeers track the verification budget for a single
	// height: every peer implicated in a failed verification at that height,
	// which is both the server of H and the server of H+1, because
	// VerifyCommitLight cannot say which of the two is at fault. Both reset on
	// any progress.
	failureHeight int64
	failedPeers   map[p2p.ID]struct{}
	// lastDiscardedHeight is the last lone peer claim IsSynced ignored, so the
	// discard is logged when it changes rather than on every poll.
	lastDiscardedHeight int64
	// peerSeenAt and peerHeight remember the last moment at least one peer was
	// connected, and how high it said the chain was. IsSynced reads these
	// rather than the live pool so that a momentary churn to zero peers does
	// not flip a node that is at tip to unsynced.
	peerSeenAt time.Time
	peerHeight int64
}

// NewSubscription builds an inert feed. Nothing is fetched, verified or emitted
// until Subscribe; IsSynced is safe to call from here onward, which it must be
// because the RPC health and status handlers poll it before Subscribe runs.
func NewSubscription(config SubscriptionConfig) (*Subscription, error) {
	if config.ChainID == "" {
		return nil, errors.New("chain id is required")
	}
	if config.Source == nil {
		return nil, errors.New("block source is required")
	}
	if config.Validators == nil {
		return nil, errors.New("validator source is required")
	}

	pollInterval := config.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	stalenessWindow := config.StalenessWindow
	if stalenessWindow <= 0 {
		stalenessWindow = defaultStalenessWindow
	}

	return &Subscription{
		chainID:         config.ChainID,
		source:          config.Source,
		validators:      config.Validators,
		pollInterval:    pollInterval,
		stalenessWindow: stalenessWindow,
		emit:            make(chan *block_feed.BlockResult),
		quit:            make(chan struct{}),
		done:            make(chan struct{}),
		dead:            make(chan struct{}),
		now:             time.Now,
		failedPeers:     make(map[p2p.ID]struct{}),
	}, nil
}

// Subscribe starts the emit loop and hands out the channel blocks arrive on.
//
// The rpcIndex argument is part of the era-1 BlockFeed interface, where it
// selects among configured RPC endpoints. A p2p feed has no endpoint list, so
// it is ignored.
func (s *Subscription) Subscribe(_ int) (chan *block_feed.BlockResult, error) {
	subscribed := false
	s.startOnce.Do(func() {
		subscribed = true
		go s.run()
	})
	if !subscribed {
		return nil, errors.New("p2p subscription is already subscribed")
	}

	return s.emit, nil
}

// Close stops the emit loop and waits for it. The emit channel is deliberately
// left open: closing it would deliver a nil block to the sync loop.
func (s *Subscription) Close() error {
	s.closeOnce.Do(func() {
		close(s.quit)
	})

	s.startOnce.Do(func() {
		// Never subscribed, so there is no loop to wait for. Claiming the once
		// here stops a later Subscribe from starting one.
		close(s.done)
	})
	<-s.done

	return nil
}

// StallReason is why the feed is currently making no progress, or nil when it
// is healthy. It is not part of the BlockFeed interface; operators read the
// log, and tests read this.
func (s *Subscription) StallReason() error {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	return s.stall
}

// Dead is closed once the feed has stopped for good. It is the seam the sync
// loop watches so that a terminally dead feed ends the process with a distinct
// exit code, rather than leaving it idling while it reports nothing worse than
// an ordinary catch-up. It is never closed for a recoverable stall.
func (s *Subscription) Dead() <-chan struct{} {
	return s.dead
}

// DeathReason is why the feed died. It is only meaningful once Dead is closed.
func (s *Subscription) DeathReason() error {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	return s.deathReason
}

// die records the terminal reason and closes Dead, once.
func (s *Subscription) die(reason error) {
	s.deadOnce.Do(func() {
		s.mtx.Lock()
		s.deathReason = reason
		s.mtx.Unlock()
		close(s.dead)
	})
}

// IsSynced reports whether the feed is following the tip. It is true when the
// flushed height is within one of the highest height any peer claimed, we have
// seen a peer recently, and a peer has answered a status request recently. The
// peer observation is remembered rather than read live, because pool.IsCaughtUp
// is false whenever the peer count is momentarily zero and that would flap
// health on a node that is at tip and serving fine.
//
// For a genesis sync this is false for weeks, which is correct: the node is
// millions of blocks behind and should say so.
func (s *Subscription) IsSynced() bool {
	peerHeight, seenAt := s.observePeers()
	if peerHeight == 0 || seenAt.IsZero() {
		return false
	}

	now := s.now()
	if now.Sub(seenAt) > s.stalenessWindow {
		return false
	}
	// A peer that stopped answering status requests cannot vouch for the tip,
	// however recently it was connected.
	lastStatus := s.source.LastStatusUpdate()
	if lastStatus.IsZero() || now.Sub(lastStatus) > s.stalenessWindow {
		return false
	}

	// Within one: verifying H needs H+1, so the highest height we can ever have
	// injected is one below the highest height a peer holds.
	return s.validators.LatestHeight() >= peerHeight-1
}

// observePeers refreshes and returns the remembered peer observation. Both the
// emit loop and the RPC handlers call it, so the memory keeps advancing even on
// a node nobody is polling.
//
// The height it remembers is the surveyed consensus height, not the pool's
// maxPeerHeight. maxPeerHeight is the highest number any peer has ever claimed
// in a StatusResponse, and nothing validates those claims: a single peer
// advertising an implausible height would otherwise hold health at failing
// forever on a node that is sitting exactly at tip.
func (s *Subscription) observePeers() (peerHeight int64, seenAt time.Time) {
	pool := s.source.Pool()
	survey := surveyPeers(pool, pool.Height())

	s.mtx.Lock()
	defer s.mtx.Unlock()

	if survey.peers > 0 {
		s.peerSeenAt = s.now()
		if survey.consensusHeight > 0 {
			s.peerHeight = survey.consensusHeight
		}
		if survey.highest > survey.consensusHeight && survey.highest != s.lastDiscardedHeight {
			s.lastDiscardedHeight = survey.highest
			log.Printf("[block_feed/p2p] ignoring the lone peer claim of height %d: no second peer of %d claims more than %d, and peer status responses are not validated",
				survey.highest, survey.peers, survey.consensusHeight)
		}
	}

	return s.peerHeight, s.peerSeenAt
}

// run is the emit loop. It owns no locks across the emit send and does not
// touch the reactor's pumps, so a stalled consumer can never deadlock the pool.
func (s *Subscription) run() {
	defer close(s.done)

	for {
		select {
		case <-s.quit:
			return
		default:
		}

		if s.step() {
			continue
		}

		select {
		case <-s.quit:
			return
		case <-time.After(s.pollInterval):
		}
	}
}

// step does at most one block of work. It returns true when it made progress
// and the loop should come straight back, false when the loop should wait.
func (s *Subscription) step() bool {
	if s.isFatal() {
		return false
	}

	pool := s.source.Pool()
	s.observePeers()

	first, second, firstServer, secondServer := peekTwoBlocks(pool)
	if first == nil || second == nil {
		// Both are needed: H's commit lives in H+1's LastCommit. Re-evaluate
		// which peers can still serve the next height on every pass, not only
		// at startup -- peer bases rise as peers prune underneath us.
		s.checkServableRange(pool.Height())
		return false
	}

	height := first.Height

	// A pair we have already rejected, still sitting in the pool because the
	// requester's own goroutine has not yet acted on the redo the drop queued.
	// Verifying it again would fail again and spend the whole budget in
	// milliseconds against peers that are already gone, so it is skipped until
	// the pool hands us a block from a peer we have not implicated. This is
	// what lets the drop leave the pool's own bookkeeping strictly alone: the
	// requester restarts the height exactly as upstream intends, and nothing
	// reaches in from outside its goroutine to half-reset it.
	if s.alreadyRejected(height, firstServer, secondServer) {
		return false
	}

	// The lockstep invariant. The state store only holds validator sets a
	// little beyond the flushed height, so verification must never pipeline
	// ahead of injection. This is ordinary back-pressure, not a fault.
	if flushed := s.validators.LatestHeight(); height > flushed+1 {
		return false
	}

	validators, err := s.validators.Validators(height)
	if err != nil {
		// A local read failure is never a peer's fault. Charging it to peers
		// would burn the verification budget and end in a false "your local
		// state is wrong" verdict against an honest peer set.
		s.reportStall(fmt.Errorf("cannot read the validator set for height %d from local state, dropping no peers: %w", height, err), false)
		return false
	}

	// MakePartSet does not return an error in tendermint 0.34; it panics on a
	// zero part size, which is a compile-time constant here.
	partSet := first.MakePartSet(types.BlockPartSizeBytes)

	// Blocksync carries the block alone, but the indexer needs the BlockID, so
	// we derive it the same way mantlemint.Inject does (mantlemint/reactor.go).
	// Inject recomputes it, so every block pays for this twice; that is
	// accepted.
	blockID := types.BlockID{Hash: first.Hash(), PartSetHeader: partSet.Header()}

	// Tendermint 0.34 has no vote extensions and no extended commit: what
	// proves block H is H+1's LastCommit, which is what upstream's own v0
	// reactor checks (blockchain/v0/reactor.go).
	if err := validators.VerifyCommitLight(s.chainID, blockID, height, second.LastCommit); err != nil {
		s.verificationFailed(pool, height, firstServer, secondServer, err)
		return false
	}

	select {
	case s.emit <- &block_feed.BlockResult{
		BlockID: &blockID,
		Block:   first,
		// The same commit that just proved this block is what persisting it
		// requires, so it travels with the block rather than being refetched.
		SeenCommit: second.LastCommit,
	}:
	case <-s.quit:
		return false
	}

	pool.PopRequest()
	s.progressed()

	return true
}

// verificationFailed applies the failure taxonomy for a commit that did not
// verify.
//
// VerifyCommitLight(H, H+1.LastCommit) fails if *either* block is bad, and the
// pool may well have fetched them from different peers, so both servers go.
// Dropping only H's server leaves the bad H+1 in the pool, and every refetch of
// H then fails against the same commit until the budget below is spent on
// honest peers.
//
// Both servers are also charged to the budget, for the same reason they are
// both dropped: the failure implicates both of them equally. Recording only the
// H server let a peer that poisons nothing but H+1 spend the whole budget on
// distinct *honest* H servers and end in a permanent local-fault verdict -- one
// malicious peer as a permanent denial of service, misdiagnosed as local
// corruption.
func (s *Subscription) verificationFailed(pool *BlockPool, height int64, firstServer, secondServer p2p.ID, reason error) {
	failures := s.noteFailure(height, firstServer, secondServer)

	// The local-fault verdict is only honest once there is nobody left to
	// blame. While the pool still holds peers this height has never been
	// verified against, "our validator set is wrong" is a guess and dropping
	// the implicated peers is the cheaper experiment -- which is also what stops
	// a hostile minority from manufacturing the verdict on a healthy node.
	if failures >= maxVerificationFailures && s.unimplicatedPeers(pool) == 0 {
		s.reportStall(fmt.Errorf(
			"height %d failed commit verification against %d distinct peers and no connected peer is left to try, so the fault is most likely "+
				"local state (a wrong validator set at that height); the alternative is that this small peer set is hostile or "+
				"partitioned, so verify against an independent source before discarding the database: %w",
			height, failures, reason), true)
		return
	}

	log.Printf("[block_feed/p2p] block %d failed commit verification (%v); dropping the peers that served %d and %d, %d peer(s) implicated at this height so far",
		height, reason, height, height+1, failures)

	dropped := dropServer(pool, height)
	if dropped != "" {
		s.source.DropPeer(dropped, reason)
	}
	if secondDropped := dropServer(pool, height+1); secondDropped != "" && secondDropped != dropped {
		s.source.DropPeer(secondDropped, reason)
	}
}

// noteFailure records the peers implicated by a failed verification at a height
// and returns how many distinct peers have now been implicated there. The
// budget is per height: any progress resets it.
func (s *Subscription) noteFailure(height int64, peerIDs ...p2p.ID) int {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	if s.failureHeight != height {
		s.failureHeight = height
		s.failedPeers = make(map[p2p.ID]struct{})
	}
	for _, peerID := range peerIDs {
		if peerID != "" {
			s.failedPeers[peerID] = struct{}{}
		}
	}

	return len(s.failedPeers)
}

// alreadyRejected reports whether this pair of blocks is one we have already
// failed at this height, which is what it means for either of its servers to be
// a peer we implicated here.
func (s *Subscription) alreadyRejected(height int64, peerIDs ...p2p.ID) bool {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	if s.failureHeight != height {
		return false
	}
	for _, peerID := range peerIDs {
		if peerID == "" {
			continue
		}
		if _, implicated := s.failedPeers[peerID]; implicated {
			return true
		}
	}

	return false
}

// unimplicatedPeers is how many connected peers have not yet been implicated in
// a failure at the current failure height.
func (s *Subscription) unimplicatedPeers(pool *BlockPool) int {
	s.mtx.Lock()
	implicated := make(map[p2p.ID]struct{}, len(s.failedPeers))
	for peerID := range s.failedPeers {
		implicated[peerID] = struct{}{}
	}
	s.mtx.Unlock()

	pool.mtx.Lock()
	defer pool.mtx.Unlock()

	var remaining int
	for peerID := range pool.peers {
		if _, seen := implicated[peerID]; !seen {
			remaining++
		}
	}

	return remaining
}

// checkServableRange stalls loudly when peers are connected but every one of
// them has pruned past the height we need next. Nothing in the pool reports
// this: the requesters simply never find a peer and wait forever.
//
// It asks only about retention, not about whether a peer also holds the height
// above: at the tip of the chain peers legitimately sit exactly at the height
// we need, and the stricter startup test would raise a false retention stall
// every few seconds.
func (s *Subscription) checkServableRange(next int64) {
	survey := surveyPeers(s.source.Pool(), next)
	if survey.peers == 0 || survey.retaining > 0 {
		// No peers at all is churn, not a retention gap, and the reactor's
		// status ticker will tell us when that changes.
		s.clearStall()
		return
	}

	s.reportStall(fmt.Errorf(
		"none of the %d connected peers can serve height %d: the lowest peer base is %d, a gap of %d blocks; "+
			"syncing this deep needs an archive peer configured as a persistent peer",
		survey.peers, next, survey.lowestBase, survey.lowestBase-next), false)
}

// progressed clears the failure budget and any stall.
func (s *Subscription) progressed() {
	s.mtx.Lock()
	s.failureHeight = 0
	s.failedPeers = make(map[p2p.ID]struct{})
	s.mtx.Unlock()

	s.clearStall()
}

// reportStall records why the feed is stuck and logs it, loudly on the first
// pass and at a bounded rate afterwards. A fatal stall is never retried.
func (s *Subscription) reportStall(reason error, fatal bool) {
	s.mtx.Lock()
	changed := s.stall == nil || s.stall.Error() != reason.Error()
	now := s.now()
	shouldLog := changed || now.Sub(s.lastStallLog) >= stallLogInterval
	s.stall = reason
	if fatal {
		s.fatal = true
	}
	if shouldLog {
		s.lastStallLog = now
	}
	s.mtx.Unlock()

	if fatal {
		// A fatal stall is the end of this feed: it emits nothing further, so
		// the sync loop is told rather than left waiting on a channel nothing
		// will ever write to.
		s.die(reason)
	}

	if !shouldLog {
		return
	}
	if fatal {
		log.Printf("[block_feed/p2p] the block feed has stopped for good: %v", reason)
		return
	}
	log.Printf("[block_feed/p2p] the block feed is stalled: %v", reason)
}

// clearStall forgets a recoverable stall. A fatal one is kept.
func (s *Subscription) clearStall() {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	if s.stall == nil || s.fatal {
		return
	}
	log.Printf("[block_feed/p2p] the block feed recovered from: %v", s.stall)
	s.stall = nil
}

func (s *Subscription) isFatal() bool {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	return s.fatal
}

// peekTwoBlocks returns the pool's next two blocks together with the peers that
// served them, under a single lock.
//
// Reading the blocks and their servers atomically matters: the emit loop keys
// its rejection memory on who served a block, and a server read a moment after
// the block could belong to a different fetch.
func peekTwoBlocks(pool *BlockPool) (first, second *types.Block, firstServer, secondServer p2p.ID) {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()

	if r := pool.requesters[pool.height]; r != nil {
		first = r.getBlock()
		firstServer = r.getPeerID()
	}
	if r := pool.requesters[pool.height+1]; r != nil {
		second = r.getBlock()
		secondServer = r.getPeerID()
	}

	return first, second, firstServer, secondServer
}

// dropServer removes the peer that served this height from the pool, bans it
// and reissues everything it owed us, returning the peer it dropped.
//
// It deliberately does nothing else. An earlier version of the modern feed also
// called requester.reset from here, to stop the emit loop being handed the
// block it had just rejected; that reset ran outside the requester's own
// goroutine and cleared the very peer ID the queued redo then tested, so the
// requester concluded it had nothing to redo, kept believing it already had the
// block, and never issued another request for that height -- one verification
// failure froze the pool there forever. The emit loop solves the same problem
// from its own side instead, by remembering which peers it has implicated at a
// height and skipping their blocks until the pool supplies a different one.
func dropServer(pool *BlockPool, height int64) p2p.ID {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()

	requester := pool.requesters[height]
	if requester == nil {
		return ""
	}
	peerID := requester.getPeerID()
	if peerID == "" {
		return ""
	}

	// removePeer reissues every request this peer owed us, including this one.
	pool.removePeer(peerID)
	pool.banPeer(peerID)

	return peerID
}
