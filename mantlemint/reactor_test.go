package mantlemint

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	tendermint "github.com/tendermint/tendermint/types"
)

// The before/after callbacks are the hook an era binary uses to act on each
// applied block. safeRunAfter guarded on runBefore rather than runAfter, which
// made the after hook silently unreachable unless a before hook happened to be
// set too, and made setting only runBefore a nil dereference.

func TestSafeRunAfterCallsTheAfterCallbackWhenOnlyItIsSet(t *testing.T) {
	called := false
	mm := &Instance{
		runAfter: func(*tendermint.Block, *EventCollector) error {
			called = true
			return nil
		},
	}

	assert.NoError(t, mm.safeRunAfter(&tendermint.Block{}, nil))
	assert.True(t, called, "after callback was set but never ran")
}

func TestSafeRunAfterDoesNotPanicWhenOnlyBeforeIsSet(t *testing.T) {
	mm := &Instance{
		runBefore: func(*tendermint.Block) error { return nil },
	}

	assert.NotPanics(t, func() {
		assert.NoError(t, mm.safeRunAfter(&tendermint.Block{}, nil))
	})
}

func TestSafeRunAfterPropagatesTheCallbackError(t *testing.T) {
	sentinel := errors.New("persisting the block failed")
	mm := &Instance{
		runAfter: func(*tendermint.Block, *EventCollector) error { return sentinel },
	}

	assert.ErrorIs(t, mm.safeRunAfter(&tendermint.Block{}, nil), sentinel)
}

func TestSafeRunCallbacksAreNoOpsWhenNeitherIsSet(t *testing.T) {
	mm := &Instance{}

	assert.NoError(t, mm.safeRunBefore(&tendermint.Block{}))
	assert.NoError(t, mm.safeRunAfter(&tendermint.Block{}, nil))
}

func TestSafeRunBeforePropagatesTheCallbackError(t *testing.T) {
	sentinel := errors.New("rejecting the block")
	mm := &Instance{
		runBefore: func(*tendermint.Block) error { return sentinel },
	}

	assert.ErrorIs(t, mm.safeRunBefore(&tendermint.Block{}), sentinel)
}
