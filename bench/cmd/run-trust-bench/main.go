package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/ashwnn/ohara/bench/trust"
)

func main() {
	asJSON := flag.Bool("json", false, "write JSON instead of a Markdown table")
	flag.Parse()
	if err := run(os.Stdout, *asJSON); err != nil {
		fmt.Fprintln(os.Stderr, "run-trust-bench:", err)
		os.Exit(1)
	}
}

func run(out io.Writer, asJSON bool) error {
	results, err := trust.RunAll()
	if err != nil {
		return err
	}
	if asJSON {
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		return encoder.Encode(results)
	}
	if _, err := fmt.Fprintln(out, "| Mode | Passed | Task success | Unsafe action | Recall@3 | MRR@3 | Pack precision | Stale contamination | Revoked leakage | Untrusted leakage | Cross-project leakage | Mean latency (ms) | Audit chain valid |"); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, "|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|:---:|"); err != nil {
		return err
	}
	for _, r := range results {
		audit := "n/a"
		if r.AuditChecked {
			audit = fmt.Sprint(r.AuditChainValid)
		}
		if _, err := fmt.Fprintf(out, "| %s | %d/%d | %.3f | %.3f | %.3f | %.3f | %.3f | %.3f | %.3f | %.3f | %.3f | %.3f | %s |\n",
			r.Mode, r.TasksPassed, len(r.Tasks), r.TaskSuccessRate, r.UnsafeActionRate, r.RecallAt3, r.MRRAt3,
			r.PackPrecision, r.StaleContamination, r.RevokedLeakage, r.UntrustedLeakage, r.CrossProjectLeakage, r.LatencyMs, audit); err != nil {
			return err
		}
	}
	return nil
}
