package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"text/tabwriter"

	"github.com/terra-money/mantlemint/config"
	"github.com/terra-money/mantlemint/db/heleveldb"
	"github.com/terra-money/mantlemint/db/hld"
)

// eraLedgerCommand prints the era ledger of a stopped node: which binary
// applied which heights. See era_ledger.go.
const eraLedgerCommand = "era-ledger"

const (
	ledgerCmdOK     = 0
	ledgerCmdFailed = 1
	ledgerCmdUsage  = 2
	ledgerCmdName   = "mantlemint " + eraLedgerCommand
)

type ledgerOptions struct {
	home, db, coldDir string
	json              bool
}

// ledgerReport is the ledger as printed: every segment with the height it
// runs to, where that is known.
type ledgerReport struct {
	Genesis  *ledgerGenesis        `json:"genesis,omitempty"`
	Segments []ledgerReportSegment `json:"segments"`
	// StateHeight is the height the database has applied, from the cold
	// store's watermark; 0 when the database has one store and no
	// watermark to read it from.
	StateHeight int64 `json:"state_height,omitempty"`
}

type ledgerReportSegment struct {
	ledgerSegment
	// LastHeight is the last height the segment covers: the height before
	// the next segment, or the state's height for the last one. 0 when
	// that is not known.
	LastHeight int64 `json:"last_height,omitempty"`
}

// eraLedgerMain runs `mantlemint era-ledger` and returns the exit code. Like
// train-dictionary it needs the node stopped: goleveldb takes the LOCK even
// to read.
func eraLedgerMain(args []string, stdout, stderr io.Writer) int {
	o := ledgerOptions{}
	fs := flag.NewFlagSet(ledgerCmdName, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.home, "home", os.Getenv("MANTLEMINT_HOME"), "directory of the warm store, as MANTLEMINT_HOME (default $MANTLEMINT_HOME)")
	fs.StringVar(&o.db, "db", os.Getenv("MANTLEMINT_DB"), "database name, as MANTLEMINT_DB (default $MANTLEMINT_DB)")
	fs.StringVar(&o.coldDir, "cold-dir", os.Getenv("MANTLEMINT_COLD_DIR"), "directory of the cold store, as MANTLEMINT_COLD_DIR (default $MANTLEMINT_COLD_DIR)")
	fs.BoolVar(&o.json, "json", false, "print the ledger as JSON")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage:\n  %s [-home DIR] [-db NAME] [-cold-dir DIR] [-json]\n\n"+
			"Prints which binary applied which heights of a STOPPED mantlemint node's database: one\n"+
			"segment per binary, from the first block it applied to the block before the next segment.\n\n", ledgerCmdName)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ledgerCmdOK
		}
		return ledgerCmdUsage
	}
	switch {
	case fs.NArg() > 0:
		fmt.Fprintf(stderr, "%s: unexpected arguments: %v\n\n", ledgerCmdName, fs.Args())
		fs.Usage()
		return ledgerCmdUsage
	case o.home == "" || o.db == "":
		fmt.Fprintf(stderr, "%s: MANTLEMINT_HOME and MANTLEMINT_DB, or -home and -db, are required\n\n", ledgerCmdName)
		fs.Usage()
		return ledgerCmdUsage
	}

	report, err := loadLedgerReport(o)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", ledgerCmdName, err)
		return ledgerCmdFailed
	}
	if o.json {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", ledgerCmdName, err)
			return ledgerCmdFailed
		}
		return ledgerCmdOK
	}
	printLedgerReport(stdout, report)
	return ledgerCmdOK
}

func loadLedgerReport(o ledgerOptions) (ledgerReport, error) {
	// Read-only first, so a path that holds no database is refused instead
	// of the managed open below creating one there.
	if _, _, err := heleveldb.ReadTopology(o.home, o.db); err != nil {
		return ledgerReport{}, fmt.Errorf("%s: %w", filepath.Join(o.home, o.db+".db"), err)
	}
	ldb, err := openDatabase(config.Config{Home: o.home, MantlemintDB: o.db, ColdDir: o.coldDir})
	if err != nil {
		return ledgerReport{}, err
	}
	defer ldb.Close()

	genesis, segments, err := readLedger(hld.ApplyHeightLimitedDB(ldb, &hld.HeightLimitedDBConfig{}))
	if err != nil {
		return ledgerReport{}, err
	}
	report := ledgerReport{Genesis: genesis}
	if ldb.Tiered() {
		if w, found, err := ldb.Watermark(); err != nil {
			return ledgerReport{}, err
		} else if found {
			report.StateHeight = w.Height
		}
	}
	for i, seg := range segments {
		rs := ledgerReportSegment{ledgerSegment: seg}
		if i+1 < len(segments) {
			rs.LastHeight = segments[i+1].FirstHeight - 1
		} else if report.StateHeight >= seg.FirstHeight {
			rs.LastHeight = report.StateHeight
		}
		report.Segments = append(report.Segments, rs)
	}
	return report, nil
}

func printLedgerReport(w io.Writer, r ledgerReport) {
	if r.Genesis != nil {
		fmt.Fprintf(w, "genesis: initial height %d, written by era %s (version %s, commit %s) at %s\n",
			r.Genesis.InitialHeight, r.Genesis.Binary.Era, r.Genesis.Binary.Version, r.Genesis.Binary.Commit,
			r.Genesis.WrittenAt.Format("2006-01-02T15:04:05Z"))
	} else {
		fmt.Fprintln(w, "genesis: not recorded (written before this database kept an era ledger)")
	}
	if len(r.Segments) == 0 {
		fmt.Fprintln(w, "segments: none (no block has been applied since this database kept an era ledger)")
		return
	}
	if r.Genesis != nil && r.Segments[0].FirstHeight != r.Genesis.InitialHeight {
		fmt.Fprintf(w, "note: heights %d to %d were applied before this database kept an era ledger\n",
			r.Genesis.InitialHeight, r.Segments[0].FirstHeight-1)
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "FIRST\tLAST\tERA\tVERSION\tCOMMIT\tSTARTED\tMODULES")
	for _, s := range r.Segments {
		last := "?"
		if s.LastHeight != 0 {
			last = fmt.Sprint(s.LastHeight)
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", s.FirstHeight, last, s.Binary.Era, s.Binary.Version,
			s.Binary.Commit, s.StartedAt.Format("2006-01-02T15:04:05Z"), moduleSummary(s.Binary.Modules))
	}
	tw.Flush()
}
