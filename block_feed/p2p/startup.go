package p2p

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"
)

const (
	// defaultDiscoveryWindow is how long we wait for the network to answer
	// before giving up. It is bounded on purpose: every way this can fail is a
	// misconfiguration an operator has to fix, and a node that hangs forever
	// looking healthy is the failure mode this check exists to prevent. Two
	// minutes is several PEX rounds and several block times.
	defaultDiscoveryWindow = 2 * time.Minute

	// defaultDiscoveryPoll is how often the peer set is re-examined while the
	// window is open.
	defaultDiscoveryPoll = 500 * time.Millisecond
)

// StartHeight is the first height a p2p feed should fetch: one past the last
// block this node has.
//
// On a database initialised from genesis and nothing else, mantlemint reports
// its current height as InitialHeight-1, so for columbus-5 this returns
// 4724001 -- the chain's own first block -- with no special casing. That
// off-by-one is load-bearing: genesis establishes the state *before* the
// initial height, and an archive starting one height later is silently
// unusable in a way that only surfaces at the end of a multi-week run.
func StartHeight(lastBlockHeight int64) int64 {
	return lastBlockHeight + 1
}

// StartupConfig describes the discovery window and the range check run once,
// immediately after the switch starts and before any block is expected.
type StartupConfig struct {
	// Pool is the block pool the reactor fills with peer ranges.
	Pool *BlockPool

	// NextHeight is the first height we need, from StartHeight.
	NextHeight int64

	// ChainID and BlockProtocolVersion are named in the zero-peer diagnosis,
	// because they are the two values that silently prevent every handshake.
	ChainID              string
	BlockProtocolVersion uint64

	// Seeds is what was configured for discovery; empty means the node is
	// relying on its address book and its persistent peers alone.
	Seeds []string

	// PersistentPeers are the peers dialled unconditionally. For a genesis sync
	// these are the archive nodes, and they are named in the diagnosis because
	// configuring them as seeds instead is the mistake that looks exactly like
	// an unreachable archive.
	PersistentPeers []string

	// AddrBookPath is named when the address book is the only way in.
	AddrBookPath string

	// DiscoveryWindow and PollInterval bound and pace the wait. Zero means the
	// defaults; tests shorten them.
	DiscoveryWindow time.Duration
	PollInterval    time.Duration
}

// AwaitPeersThatCanServe waits for at least one connected peer that can serve
// the next height, and returns a diagnosis rather than a stall when none
// appears within the discovery window.
//
// This is the whole of the chain-start check for an era binary. The modern
// feed additionally refuses outright, before dialling anyone, whenever the next
// height is at or below the genesis initial height -- on the reasoning that
// peers do not retain chain-start history and the node would wait forever. For
// a genesis sync that premise is inverted: the only peers that matter are
// exactly the ones that retain from the chain's first block, and starting
// there is the entire point. Asking the peers is a real check; refusing in
// advance is not.
func AwaitPeersThatCanServe(ctx context.Context, config StartupConfig) error {
	if config.Pool == nil {
		return fmt.Errorf("block pool is required")
	}
	if config.NextHeight < 1 {
		return fmt.Errorf("next height must be positive, got %d", config.NextHeight)
	}

	window := config.DiscoveryWindow
	if window <= 0 {
		window = defaultDiscoveryWindow
	}
	poll := config.PollInterval
	if poll <= 0 {
		poll = defaultDiscoveryPoll
	}

	log.Printf("[block_feed/p2p] waiting up to %s for a peer that can serve height %d on %s, advertising block protocol version %d",
		window, config.NextHeight, config.ChainID, config.BlockProtocolVersion)

	deadline := time.Now().Add(window)
	for {
		survey := surveyPeers(config.Pool, config.NextHeight)
		if survey.verifying > 0 {
			log.Printf("[block_feed/p2p] %d of %d connected peer(s) can serve height %d; the highest peer height is %d, the lowest retained base is %d",
				survey.verifying, survey.peers, config.NextHeight, survey.highest, survey.lowestBase)
			return nil
		}

		if remaining := time.Until(deadline); remaining <= 0 {
			return config.diagnose(survey, window)
		} else if remaining < poll {
			poll = remaining
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("peer discovery was interrupted before any peer could serve height %d: %w", config.NextHeight, ctx.Err())
		case <-time.After(poll):
		}
	}
}

// diagnose turns "no peer can serve the next height" into the specific reason,
// which is what makes the difference between a five-second fix and an hour of
// tcpdump.
func (config StartupConfig) diagnose(survey peerSurvey, window time.Duration) error {
	if survey.peers == 0 {
		return config.noPeersError(window)
	}

	if survey.lowestBase > config.NextHeight {
		return fmt.Errorf(
			"none of the %d connected peer(s) still hold height %d: the lowest peer base is %d, a gap of %d blocks. "+
				"Syncing from the chain's first block needs an archive peer that has pruned nothing; ordinary peers prune, "+
				"and a peer that reports a base above the height you need cannot serve it however long you wait. "+
				"Configure a known archive node as a persistent peer (not as a seed -- seeds are dialled only while the address book is empty)",
			survey.peers, config.NextHeight, survey.lowestBase, survey.lowestBase-config.NextHeight)
	}

	// Retention is fine; the peers simply are not high enough. Verifying H
	// requires H+1, because H's commit travels inside H+1, so a peer whose tip
	// is exactly the height we need cannot help us yet.
	return fmt.Errorf(
		"none of the %d connected peer(s) can serve height %d: the highest peer height is %d, and verifying %d requires height %d as well. "+
			"If this node is simply at the tip of the chain, this resolves as soon as the next block is produced; if it persists, the peers are behind this node's state",
		survey.peers, config.NextHeight, survey.highest, config.NextHeight, config.NextHeight+1)
}

// noPeersError names the things that produce zero peers, in the order they are
// worth checking.
func (config StartupConfig) noPeersError(window time.Duration) error {
	shared := fmt.Sprintf(
		"no peer connected within %s. Candidate causes: (1) the advertised block protocol version %d does not match the network's -- "+
			"it is a compile-time constant of the linked tendermint and an upstream upgrade changes it; "+
			"(2) the chain id %q does not match the network the peers belong to",
		window, config.BlockProtocolVersion, config.ChainID)

	if len(config.PersistentPeers) > 0 {
		return fmt.Errorf("%s; (3) none of the %d configured persistent peer(s) are reachable: %s",
			shared, len(config.PersistentPeers), strings.Join(config.PersistentPeers, ", "))
	}

	if len(config.Seeds) == 0 {
		return fmt.Errorf("%s; (3) neither seeds nor persistent peers are configured, so the address book at %s was the only way in and every address in it is stale",
			shared, config.AddrBookPath)
	}

	return fmt.Errorf("%s; (3) none of the %d configured seed(s) are reachable: %s. "+
		"Note that seeds are dialled only while the address book is empty, so a specific node that must be reached belongs in persistent peers instead",
		shared, len(config.Seeds), strings.Join(config.Seeds, ", "))
}

// peerSurvey is what the pool knows about its peers at one moment, measured
// against one height. It is the single traversal of the pool's own peer
// bookkeeping: the startup check and the running feed would otherwise walk that
// map twice with two slightly different tests, which is two places to forget
// when the pool changes underneath us.
//
// The two servable counts are deliberately different, and both are kept:
//
//   - verifying counts peers that hold the height *and* the one above it,
//     because commit verification reads H's commit out of H+1, so a peer whose
//     tip is exactly H is one block short of useful. Startup wants this.
//   - retaining counts peers that merely still hold the height. The running
//     feed wants this one: at the tip of the chain peers legitimately sit
//     exactly at the height we need next, and the stricter test would raise a
//     retention stall every few seconds against a perfectly healthy peer set.
type peerSurvey struct {
	// peers is how many peers the pool currently has.
	peers int

	// lowestBase is the lowest height any of them still retains.
	lowestBase int64

	// highest is the highest height any of them claims.
	highest int64

	// consensusHeight is the highest height that is not the claim of a single
	// peer alone: the second-highest claim when at least two peers are
	// connected, and the only claim when one is. Peer status responses are
	// unvalidated, so one peer advertising an implausible height must not be
	// able to decide on its own that this node is behind.
	consensusHeight int64

	// retaining is how many peers still hold the surveyed height.
	retaining int

	// verifying is how many peers hold the surveyed height and the one above
	// it, which is what verifying that height actually needs.
	verifying int
}

// surveyPeers reports the peer set against the height we need next.
//
// It reads the vendored pool's own bookkeeping rather than adding an accessor
// to pool.go, which is kept as close to a verbatim copy of upstream as the
// documented deltas allow.
func surveyPeers(pool *BlockPool, next int64) peerSurvey {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()

	var survey peerSurvey
	// The two highest claims seen so far, highest first.
	var runnerUp int64
	for _, peer := range pool.peers {
		survey.peers++
		if survey.peers == 1 || peer.base < survey.lowestBase {
			survey.lowestBase = peer.base
		}
		if peer.height > survey.highest {
			runnerUp = survey.highest
			survey.highest = peer.height
		} else if peer.height > runnerUp {
			runnerUp = peer.height
		}
		if peer.base <= next {
			survey.retaining++
			if peer.height >= next+1 {
				survey.verifying++
			}
		}
	}

	survey.consensusHeight = runnerUp
	if survey.peers < 2 {
		survey.consensusHeight = survey.highest
	}

	return survey
}
