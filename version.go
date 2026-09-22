package main

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"

	tmversion "github.com/tendermint/tendermint/version"
)

// Version and Commit are set at build time:
//
//	-ldflags "-X main.Version=... -X main.Commit=..."
//
// They are deliberately not derived at runtime: the binary is built once and
// carried to a rented machine that has no checkout.
var (
	Version = "dev"
	Commit  = "unknown"
)

// coreModule is the module whose version names the era.
const coreModule = "github.com/terra-money/core"

// eraModules are the modules whose versions decide how a block executes. They
// are what an era is: the same mantlemint code linked against other versions
// of these can compute other results for the same block.
var eraModules = []string{
	coreModule,
	"github.com/cosmos/cosmos-sdk",
	"github.com/tendermint/tendermint",
	"github.com/CosmWasm/wasmvm",
	"github.com/cosmos/ibc-go",
}

// Era identifies which core generation this binary executes: the terra core
// version it links, as the replace directive resolves it. A genesis sync uses
// one binary per era, so "which mantlemint is this" is a question an operator
// has to be able to answer from the log of a process that has been running
// for weeks.
//
// It used to be a constant in this file, which said "v0.5.x" while the binary
// linked v0.5.22: a label nothing checked against what was built. It is now
// read from the build, so it cannot disagree with it.
var Era = func() string {
	if v, ok := linkedModules()[coreModule]; ok {
		return v.Version
	}
	return "unknown"
}()

// linkedModule is the version of one era module as linked, after replace
// directives: Path is the replacement's module path when it differs.
type linkedModule struct {
	Version string `json:"version"`
	Path    string `json:"path,omitempty"`
}

func (m linkedModule) String() string {
	if m.Path != "" {
		return m.Version + " (" + m.Path + ")"
	}
	return m.Version
}

// linkedModules returns every era module linked into this binary. A binary
// built without module support returns none, and its era is "unknown".
func linkedModules() map[string]linkedModule {
	out := map[string]linkedModule{}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return out
	}
	wanted := map[string]bool{}
	for _, m := range eraModules {
		wanted[m] = true
	}
	for _, dep := range info.Deps {
		if !wanted[dep.Path] {
			continue
		}
		m := linkedModule{Version: dep.Version}
		if dep.Replace != nil {
			m.Version = dep.Replace.Version
			if dep.Replace.Path != dep.Path {
				m.Path = dep.Replace.Path
			}
		}
		out[dep.Path] = m
	}
	return out
}

// moduleSummary renders the linked era modules as one stable, sorted line.
func moduleSummary(mods map[string]linkedModule) string {
	keys := make([]string, 0, len(mods))
	for k := range mods {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"@"+mods[k].String())
	}
	return strings.Join(parts, " ")
}

// VersionInfo is the line printed at startup and the answer to "which binary
// is this". It names the two things that decide whether this binary can talk
// to today's peers at all -- the tendermint version and its block protocol --
// because a mismatch in either produces zero peers and no other symptom, and
// the modules that decide how blocks execute, because a mismatch there
// produces a divergence at whichever block first depends on it.
func VersionInfo() string {
	return fmt.Sprintf(
		"mantlemint era=%s version=%s commit=%s tendermint=%s p2p_protocol=%d block_protocol=%d go=%s modules=[%s]",
		Era, Version, Commit, tmversion.TMCoreSemVer,
		tmversion.P2PProtocol, tmversion.BlockProtocol, runtime.Version(), moduleSummary(linkedModules()),
	)
}
