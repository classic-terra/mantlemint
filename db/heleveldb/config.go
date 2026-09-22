package heleveldb

import "github.com/syndtr/goleveldb/leveldb/opt"

// DriverConfig describes the stores a Driver opens. Name, Dir and Options
// describe the warm store, which holds everything but history. Cold, when set,
// moves history -- the [2] prefix -- into a store of its own.
type DriverConfig struct {
	Name string
	Dir  string
	Mode int

	// Options tunes the warm goleveldb. Nil keeps tm-db's defaults, opened
	// exactly as a single-store deployment has always opened them.
	Options *opt.Options

	// Cold names the store that holds history. Nil keeps the single store:
	// history shares the warm store, and a block commits in one write.
	Cold *TierConfig

	// Binary identifies the process writing the store. The cold watermark
	// records it, so a resumed run can tell whether the same binary wrote the
	// block it is about to apply again.
	Binary BinaryIdentity
}

// TierConfig locates one store: <Dir>/<Name>.db.
type TierConfig struct {
	Name string
	Dir  string

	// Options tunes this tier's goleveldb. Nil means the values tm-db's
	// NewGoLevelDB uses.
	Options *opt.Options
}

// BinaryIdentity is the version and commit a binary was built from.
type BinaryIdentity struct {
	Version string
	Commit  string
}
