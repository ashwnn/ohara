// Command run-dreambench runs the DreamBench retrieval benchmark.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/ashwnn/ohara/bench/dreambench"
	"github.com/ashwnn/ohara/internal/dream"
)

func main() {
	fixture := flag.String("fixture", dreambench.DefaultFixturePath, "path to the DreamBench fixture JSON")
	mode := flag.String("mode", "fts5", "retrieval mode: fts5 or hybrid")
	split := flag.String("split", dreambench.SplitDev, "query split: dev, test or all (test is held out; request it explicitly)")
	jsonOut := flag.Bool("json", false, "print the full report as JSON instead of the summary table")
	out := flag.String("out", "", "also write the full JSON report to this file")
	dreamCapture := flag.String("dream-capture", "", "capture offline dreaming to a snapshot")
	dreamReplay := flag.String("dream-replay", "", "replay a dream snapshot without an LLM")
	dreamURL := flag.String("dream-url", "http://localhost:8091/v1", "OpenAI-compatible local model base URL")
	dreamModel := flag.String("dream-model", "E:/models/gguf/Qwen3-4B-Instruct-2507-Q4_K_M.gguf", "local model name")
	dreamOps := flag.String("dream-ops", "cues,facts,supersede", "comma-separated dream operations")
	dreamConcurrency := flag.Int("dream-concurrency", 2, "concurrent dream requests")
	dreamApply := flag.Bool("dream-apply-supersession", false, "apply supersession proposals")
	flag.Parse()

	var ops []string
	for _, op := range strings.Split(*dreamOps, ",") {
		if op = strings.TrimSpace(op); op != "" {
			ops = append(ops, op)
		}
	}
	report, err := dreambench.Run(context.Background(), dreambench.RunOptions{
		FixturePath:  *fixture,
		Mode:         *mode,
		Split:        *split,
		DreamCapture: *dreamCapture,
		DreamReplay:  *dreamReplay,
		DreamOptions: dream.Options{BaseURL: *dreamURL, Model: *dreamModel, Ops: ops,
			Concurrency: *dreamConcurrency, ApplySupersession: *dreamApply},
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
