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

	// ManageTopology makes the driver read, check and record which stores the
	// database is made of (topology.go) before it returns, and refuse to open
	// any pairing of stores that does not match what the database records.
	// Production sets it. Without it the driver neither reads nor writes a
	// topology record and opens the configured stores as they are, which is
	// how the characterization tests keep seeing the store byte for byte as
	// the single-store binary wrote it.
	ManageTopology bool

	// ColdInitDictionary is the path of a zstd dictionary to register when,
	// and only when, the driver creates a new two-store database, so that
	// history is compressed from the first write. It must be empty for any
	// other open, which refuses it; see refuseInitDictionary.
	ColdInitDictionary string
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
