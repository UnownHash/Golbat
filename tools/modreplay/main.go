// Command modreplay runs the derivation modifier learner over a derivation
// events log: trace rows go to stdout as JSON lines, a summary and any
// reasons the replay may differ from the live run go to stderr.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"golbat/decoder"
)

func main() {
	var opt decoder.ModifierReplayOptions
	var from, to string
	compare := false
	flag.IntVar(&opt.Start, "start", 0, "candidate threshold (0 = the log's, else default)")
	flag.IntVar(&opt.Confirm, "confirm", 0, "confirmation threshold (0 = the log's, else default)")
	flag.DurationVar(&opt.Window, "window", 0, "evidence window (0 = the log's, else default)")
	flag.DurationVar(&opt.Unseen, "unseen", 0, "unseen time before a modifier ends (0 = the log's, else default)")
	flag.DurationVar(&opt.SweepPhase, "sweep-phase", 0, "sweep at this offset past each minute (logs from before the live worker swept at whole minutes; e.g. 47s)")
	flag.StringVar(&from, "from", "", "first event time to replay (RFC 3339)")
	flag.StringVar(&to, "to", "", "event time to stop before (RFC 3339)")
	flag.BoolVar(&compare, "compare", false, "compare replayed transitions with the logged ones")
	var masterFiles stringList
	flag.Var(&masterFiles, "masterfile", "masterfile JSON resolving move pools for rows logged without them "+
		"(repeatable: give every version the log spans, in load order, oldest first; a row takes the current file if it "+
		"reproduces its derived moves, else the first later one that does, never an earlier one)")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: modreplay [-start N -confirm N -window D -unseen D -from T -to T -compare -masterfile F...] FILES...")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() == 0 {
		flag.Usage()
		os.Exit(2)
	}
	var err error
	if opt.From, err = parseTime(from); err != nil {
		fatal(err)
	}
	if opt.To, err = parseTime(to); err != nil {
		fatal(err)
	}
	for _, p := range masterFiles {
		mf, err := decoder.ParseMasterFile(p)
		if err != nil {
			fatal(err)
		}
		opt.MasterFiles = append(opt.MasterFiles, mf)
	}

	out := bufio.NewWriter(os.Stdout)
	res, err := decoder.StreamModifierLog(flag.Args(), opt, compare, func(row []byte) error {
		if _, err := out.Write(row); err != nil {
			return err
		}
		return out.WriteByte('\n')
	})
	if err != nil {
		fatal(err)
	}
	if err := out.Flush(); err != nil {
		fatal(err)
	}
	fmt.Fprintf(os.Stderr, "replayed %d trace rows\n", res.RowCount)
	if compare {
		fmt.Fprintf(os.Stderr, "compared %d transitions, %d mismatched\n", res.Compared, res.Mismatched)
		for i, u := range res.Unmatched {
			if i == maxUnmatched {
				fmt.Fprintf(os.Stderr, "  ... %d more\n", len(res.Unmatched)-i)
				break
			}
			side := "replayed only"
			if u.Logged {
				side = "logged only  "
			}
			fmt.Fprintf(os.Stderr, "  %s %s %-13s %s\n", side, time.Unix(u.Unix, 0).UTC().Format(time.RFC3339), u.Event, u.ID)
		}
	}
	for _, reason := range res.Incomplete {
		fmt.Fprintf(os.Stderr, "incomplete: %s\n", reason)
	}
}

// stringList is a repeatable string flag.
type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

// maxUnmatched is how many unmatched transitions --compare lists.
const maxUnmatched = 200

func parseTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return t, fmt.Errorf("bad time %q: %w", s, err)
	}
	return t, nil
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "modreplay:", err)
	os.Exit(1)
}
