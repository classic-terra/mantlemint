package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/terra-money/mantlemint/config"
	"github.com/terra-money/mantlemint/db/coldenc"
	"github.com/terra-money/mantlemint/db/heleveldb"
)

// trainDictionaryCommand is the subcommand that trains a dictionary for the
// cold encoding, registers one, or exports one to a file.
const trainDictionaryCommand = "train-dictionary"

// Exit codes of the subcommand: the node's own codes describe a sync, and
// none of them applies here.
const (
	trainOK      = 0
	trainFailed  = 1
	trainUsage   = 2
	trainCommand = "mantlemint " + trainDictionaryCommand
)

type trainOptions struct {
	home, db, coldDir string
	out, dict         string
	id                uint
	samples           int
	maxDictSize       int
	seed              int64
	idSet             bool
}

// trainDictionaryMain runs `mantlemint train-dictionary` with the arguments
// that follow the subcommand, and returns the exit code.
//
// It runs against a stopped node. goleveldb takes the LOCK even on a read-only
// open, so a store a running node holds cannot be read at all (KTD10); and the
// running node's decoder holds the dictionaries registered when it started, so
// a dictionary is used from the next start in any case.
//
// It has two modes:
//
//   - register (the default) trains a dictionary on the cold store's history,
//     or takes one trained elsewhere with -dict, and registers it under the
//     next ID, cold store first. Values already stored are never rewritten:
//     each frame names the dictionary it was compressed with, and the cold
//     store keeps every dictionary it was ever given.
//
//   - export (-out) trains on the history of any store that holds it, opened
//     read-only, and writes the dictionary to a file without registering it.
//     That is how the file MANTLEMINT_COLD_INIT_DICT names is made, from a lab
//     database, before a new database's first start.
func trainDictionaryMain(args []string, stdout, stderr io.Writer) int {
	o, code := parseTrainFlags(args, stderr)
	if code >= 0 {
		return code
	}
	var err error
	if o.out != "" {
		err = exportDictionary(o, stdout)
	} else {
		err = registerDictionary(o, stdout)
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", trainCommand, err)
		return trainFailed
	}
	return trainOK
}

// parseTrainFlags returns the options, or an exit code other than -1 when the
// command should stop without running.
func parseTrainFlags(args []string, stderr io.Writer) (trainOptions, int) {
	o := trainOptions{}
	fs := flag.NewFlagSet(trainCommand, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.home, "home", os.Getenv("MANTLEMINT_HOME"), "directory of the warm store, as MANTLEMINT_HOME (default $MANTLEMINT_HOME)")
	fs.StringVar(&o.db, "db", os.Getenv("MANTLEMINT_DB"), "database name, as MANTLEMINT_DB (default $MANTLEMINT_DB)")
	fs.StringVar(&o.coldDir, "cold-dir", os.Getenv("MANTLEMINT_COLD_DIR"), "directory of the cold store, as MANTLEMINT_COLD_DIR (default $MANTLEMINT_COLD_DIR)")
	fs.StringVar(&o.out, "out", "", "export: write the trained dictionary to this new file and register nothing")
	fs.UintVar(&o.id, "id", 1, "export only: the ID the exported dictionary carries")
	fs.StringVar(&o.dict, "dict", "", "register only: register this externally trained zstd dictionary instead of training one")
	fs.IntVar(&o.samples, "samples", coldenc.DefaultSampleSize, "number of live history values to train on, sampled across the whole history")
	fs.IntVar(&o.maxDictSize, "max-dict-size", coldenc.DefaultMaxDictSize, "largest dictionary to train, in bytes")
	fs.Int64Var(&o.seed, "seed", 1, "seed of the sample, so a training can be repeated exactly")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage:\n"+
			"  %[1]s [-home DIR] [-db NAME] [-cold-dir DIR] [-dict FILE]        register a dictionary\n"+
			"  %[1]s -out FILE [-id N] [-home DIR] [-db NAME] [-cold-dir DIR]   export one to a file\n\n"+
			"Trains a zstd dictionary for the cold store's history on a STOPPED mantlemint node.\n\n"+
			"Register (the default) needs a two-store database with cold encoding version 1. It trains on the\n"+
			"cold store's history, or takes -dict, and registers the dictionary under the next ID; the node\n"+
			"compresses new history with it from its next start. Nothing already stored is rewritten.\n\n"+
			"Export (-out) trains on the history of any database, read-only -- the single store under -home,\n"+
			"or the cold store under -cold-dir when it is set -- and writes the dictionary to a file for\n"+
			"MANTLEMINT_COLD_INIT_DICT. It registers nothing and writes nothing to the database.\n\n", trainCommand)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return o, trainOK
		}
		return o, trainUsage
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "id" {
			o.idSet = true
		}
	})
	usage := func(format string, args ...interface{}) (trainOptions, int) {
		fmt.Fprintf(stderr, "%s: %s\n\n", trainCommand, fmt.Sprintf(format, args...))
		fs.Usage()
		return o, trainUsage
	}
	switch {
	case fs.NArg() > 0:
		return usage("unexpected arguments: %v", fs.Args())
	case o.home == "":
		return usage("MANTLEMINT_HOME is not set and -home is not given")
	case o.db == "":
		return usage("MANTLEMINT_DB is not set and -db is not given")
	case o.out != "" && o.dict != "":
		return usage("-dict registers a dictionary and -out exports one; give one of them")
	case o.out == "" && o.idSet:
		return usage("-id is for export only: a registered dictionary always takes the next ID after the highest one registered")
	case o.id == 0 || o.id > 1<<32-1:
		return usage("-id must be between 1 and %d", uint32(1<<32-1))
	case o.samples < 1:
		return usage("-samples must be at least 1")
	case o.maxDictSize < 1:
		return usage("-max-dict-size must be at least 1")
	}
	return o, -1
}

// registerDictionary trains or reads a dictionary and registers it in the
// database. The database is inspected read-only first, so a database this mode
// does not apply to is refused before the driver opens it: a managed open of an
// empty store would create a database, and one of a store that records no
// topology would record one.
func registerDictionary(o trainOptions, stdout io.Writer) error {
	warmPath := filepath.Join(o.home, o.db+".db")
	t, found, err := heleveldb.ReadTopology(o.home, o.db)
	if err != nil {
		return err
	}
	switch {
	case !found:
		return fmt.Errorf("%s records no topology: it was written by a binary that did not record which stores it is made of, "+
			"so it is a single store, which has no cold store to register a dictionary in. "+
			"Dictionaries compress the cold store of a two-store database; use -out to export one instead", warmPath)
	case t.Layout != heleveldb.LayoutTiered:
		return fmt.Errorf("%s is a single store (run %s): its history is inside it and is never compressed, "+
			"so there is no cold store to register a dictionary in. Use -out to export one instead", warmPath, t.Identity)
	case t.Encoding != heleveldb.EncodingEnvelopedZstd:
		return fmt.Errorf("%s is a two-store database whose cold store records encoding version %s, which stores "+
			"history raw and never uses a dictionary. Its encoding is fixed when the database is created", warmPath, t.Encoding)
	case o.coldDir == "":
		return fmt.Errorf("%s is a two-store database (run %s), but MANTLEMINT_COLD_DIR is not set and -cold-dir is not given. "+
			"Name the directory that holds its cold store", warmPath, t.Identity)
	}

	// The same open the node makes, so the engine options match its own.
	ldb, err := openDatabase(config.Config{Home: o.home, MantlemintDB: o.db, ColdDir: o.coldDir})
	if err != nil {
		return err
	}
	registered, err := registerInto(ldb, o, stdout)
	closeErr := ldb.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return fmt.Errorf("dictionary %d was registered, but closing the database failed: %w", registered, closeErr)
	}
	return nil
}

func registerInto(ldb *heleveldb.Driver, o trainOptions, stdout io.Writer) (uint32, error) {
	dicts, err := ldb.Dictionaries()
	if err != nil {
		return 0, err
	}
	var highest uint32
	for _, d := range dicts {
		if d.ID > highest {
			highest = d.ID
		}
	}

	var id uint32
	var dict []byte
	var source string
	if o.dict != "" {
		id, dict, err = readExternalDictionary(o.dict, dicts, highest)
		if err != nil {
			return 0, err
		}
		source = fmt.Sprintf("read from %s", o.dict)
	} else {
		if highest == 1<<32-1 {
			return 0, fmt.Errorf("dictionary %d is registered, and there is no higher ID left", highest)
		}
		id = highest + 1
		sample, err := coldenc.SampleHistory(ldb.HistoryStore(), o.samples, o.seed)
		if err != nil {
			return 0, err
		}
		dict, err = coldenc.Train(sample.Values, id, o.maxDictSize)
		if err != nil {
			return 0, err
		}
		source = fmt.Sprintf("trained on %d of %d live history values (%d history records)",
			len(sample.Values), sample.Live, sample.Records)
	}

	// AddDictionary writes the cold store first and the warm registry
	// second, both with SetSync, and checks the dictionary again.
	if err := ldb.AddDictionary(id, dict); err != nil {
		return 0, err
	}
	fmt.Fprintf(stdout, "registered dictionary %d, %d bytes, %s\n", id, len(dict), source)
	fmt.Fprintf(stdout, "%d dictionaries are registered. The node compresses new history with dictionary %d from its next start; "+
		"history already stored keeps the dictionary it was written with\n", len(dicts)+1, id)
	return id, nil
}

// readExternalDictionary reads a dictionary trained elsewhere. It is
// registered under the ID it carries, since that is the ID its frames name,
// and that ID must be above every registered one: the encoder uses the
// dictionary with the highest ID, so a lower one would be registered and never
// used, and one equal to a registered ID would make two dictionaries answer to
// one name.
func readExternalDictionary(path string, dicts []heleveldb.Dictionary, highest uint32) (uint32, []byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, nil, fmt.Errorf("cannot read the dictionary: %w", err)
	}
	id, err := coldenc.DictionaryID(b)
	if err != nil {
		return 0, nil, fmt.Errorf("%s is not a zstd dictionary: %v", path, err)
	}
	if id == 0 {
		return 0, nil, fmt.Errorf("%s is a zstd dictionary without an ID. Frames compressed with it would not say which "+
			"dictionary they need; train it with an ID above %d", path, highest)
	}
	for _, d := range dicts {
		if d.ID == id {
			return 0, nil, fmt.Errorf("%s carries ID %d, and dictionary %d is already registered. "+
				"Train it with an ID above %d", path, id, id, highest)
		}
	}
	if id <= highest {
		return 0, nil, fmt.Errorf("%s carries ID %d, which is not above dictionary %d, the highest registered. "+
			"The node compresses with the dictionary of the highest ID, so this one would never be used; "+
			"train it with an ID above %d", path, id, highest, highest)
	}
	if err := coldenc.CheckLoads(id, b); err != nil {
		return 0, nil, fmt.Errorf("%s %v", path, err)
	}
	return id, b, nil
}

// exportDictionary trains a dictionary on the history of a store opened
// read-only, and writes it to a new file.
func exportDictionary(o trainOptions, stdout io.Writer) error {
	dir := o.home
	if o.coldDir != "" {
		dir = o.coldDir
	}
	store, err := heleveldb.OpenHistoryReadOnly(dir, o.db)
	if err != nil {
		return err
	}
	sample, err := coldenc.SampleHistory(store, o.samples, o.seed)
	closeErr := store.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return fmt.Errorf("cannot close %s: %w", filepath.Join(dir, o.db+".db"), closeErr)
	}

	id := uint32(o.id)
	dict, err := coldenc.Train(sample.Values, id, o.maxDictSize)
	if err != nil {
		return err
	}
	if err := writeNewFile(o.out, dict); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "wrote dictionary %d, %d bytes, to %s, trained on %d of %d live history values (%d history records) in %s\n",
		id, len(dict), o.out, len(sample.Values), sample.Live, sample.Records, filepath.Join(dir, o.db+".db"))
	return nil
}

// writeNewFile writes b to a file that must not exist yet, and syncs it. An
// existing file is refused rather than replaced: it may be the dictionary a
// database was created with.
func writeNewFile(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("cannot create %s: %w", path, err)
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	return nil
}
