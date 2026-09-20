package main

import (
	"fmt"
	"runtime"

	tmversion "github.com/tendermint/tendermint/version"
)

// Era identifies which core generation this binary executes. A genesis sync
// uses one binary per era, so "which mantlemint is this" is a question an
// operator has to be able to answer from the log of a process that has been
// running for weeks.
//
// Version and Commit are set at build time:
//
//	-ldflags "-X main.Version=... -X main.Commit=..."
//
// They are deliberately not derived at runtime: the binary is built once and
// carried to a rented machine that has no checkout.
const Era = "v0.5.x"

var (
	Version = "dev"
	Commit  = "unknown"
)

// VersionInfo is the line printed at startup and the answer to "which binary
// is this". It names the two things that decide whether this binary can talk
// to today's peers at all -- the tendermint version and its block protocol --
// because a mismatch in either produces zero peers and no other symptom.
func VersionInfo() string {
	return fmt.Sprintf(
		"mantlemint era=%s version=%s commit=%s tendermint=%s p2p_protocol=%d block_protocol=%d go=%s",
		Era, Version, Commit, tmversion.TMCoreSemVer,
		tmversion.P2PProtocol, tmversion.BlockProtocol, runtime.Version(),
	)
}
