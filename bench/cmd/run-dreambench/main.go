// Command run-dreambench runs the DreamBench retrieval benchmark.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/ashwnn/ohara/bench/dreambench"
)

func main() {
	fixture := flag.String("fixture", dreambench.DefaultFixturePath, "path to the DreamBench fixture JSON")
	mode := flag.String("mode", "fts5", "retrieval mode: fts5 or hybrid")
	split := flag.String("split", dreambench.SplitDev, "query split: dev, test or all (test is held out; request it explicitly)")
	jsonOut := flag.Bool("json", false, "print the full report as JSON instead of the summary table")
	out := flag.String("out", "", "also write the full JSON report to this file")
	flag.Parse()

	report, err := dreambench.Run(context.Background(), dreambench.RunOptions{
		FixturePath: *fixture,
		Mode:        *mode,
		Split:       *split,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "dreambench: %v\n", err)
		os.Exit(1)
	}
	if *out != "" {
		if err := writeJSONFile(*out, report); err != nil {
			fmt.Fprintf(os.Stderr, "dreambench: write %s: %v\n", *out, err)
			os.Exit(1)
		}
	}
	if *jsonOut {
		err = writeJSON(os.Stdout, report)
	} else {
		err = dreambench.WriteTable(os.Stdout, report)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "dreambench: %v\n", err)
		os.Exit(1)
	}
}

func writeJSON(w io.Writer, report dreambench.Report) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(report)
}

func writeJSONFile(path string, report dreambench.Report) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := writeJSON(f, report); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
