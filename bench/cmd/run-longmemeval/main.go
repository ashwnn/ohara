// Run command for LongMemEval benchmark harness.
//
// Usage:
//
//	go run ./bench/cmd/run-longmemeval/ -k 5
//	go run ./bench/cmd/run-longmemeval/ -k 5 -json
//	go run ./bench/cmd/run-longmemeval/ -k 5 -judge -mode hybrid
//	go run ./bench/cmd/run-longmemeval/ -k 5 -enforce -skip-latency
//	go run ./bench/cmd/run-longmemeval/ -k 5 -dataset bench/longmemeval/data/longmemeval_s_cleaned.json
//	go run ./bench/cmd/run-longmemeval/ -questions-limit 50      (debug: first 50 questions only)
//	go run ./bench/cmd/run-longmemeval/ -k 5 -json 2>&1          (stderr has live progress)
//
// Per-question protocol (official LongMemEval: one isolated haystack per question;
// default whenever -dataset is set):
//
//	go run ./bench/cmd/run-longmemeval/ -dataset bench/longmemeval/data/longmemeval_s_cleaned.json -json
//	go run ./bench/cmd/run-longmemeval/ -dataset ... -sample 60 -seed 7 -workers 8
//	go run ./bench/cmd/run-longmemeval/ -dataset ... -protocol global   (legacy pooled haystack)
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ashwnn/ohara/bench/longmemeval"
	longmemevaljudge "github.com/ashwnn/ohara/evals/longmemeval"
	"github.com/ashwnn/ohara/internal/dream"
)

func main() {
	fixturePath := flag.String("fixture", filepath.Join("bench", "longmemeval", "fixture.json"), "path to LongMemEval fixture JSON")
	datasetPath := flag.String("dataset", "", "path to LongMemEval dataset (default: bench/longmemeval/data/longmemeval_s_cleaned.json when present)")
	k := flag.Int("k", 5, "top-k for retrieval")
	enforce := flag.Bool("enforce", true, "enforce threshold gates and exit non-zero on regression")
	skipLatency := flag.Bool("skip-latency", false, "skip latency SLO gates")
	jsonOut := flag.Bool("json", false, "pretty-print full report as JSON")
	useJudge := flag.Bool("judge", false, "enable overlap-based judge scoring")
	useOllamaJudge := flag.Bool("ollama-judge", false, "enable Ollama LLM-based judge scoring (offline bench only)")
	ollamaModel := flag.String("ollama-model", longmemevaljudge.DefaultJudgeModel, "Ollama model name for judge")
	ollamaURL := flag.String("ollama-url", longmemevaljudge.DefaultOllamaURL, "Ollama API URL")
	mode := flag.String("mode", "", "retrieval mode: fts5 (default) or hybrid")
	workers := flag.Int("workers", 0, "number of concurrent query workers (default: GOMAXPROCS)")
	questionsLimit := flag.Int("questions-limit", 0, "evaluate only first N questions (0 = all, for debug/diagnostic runs)")
	sweep := flag.Bool("sweep", false, "run across all supported modes and compare")
	protocol := flag.String("protocol", "", "dataset protocol: per-question (default when -dataset is set) or global (legacy pooled haystack)")
	sample := flag.Int("sample", 0, "per-question: stratified sample of N questions by question_type (0 = all)")
	seed := flag.Int64("seed", longmemeval.DefaultSampleSeed, "per-question: sampling seed")
	dreamCapture := flag.String("dream-capture", "", "capture offline dreaming incrementally to JSONL")
	dreamReplay := flag.String("dream-replay", "", "replay a dream JSONL log without an LLM")
	dreamURL := flag.String("dream-url", "http://localhost:8091/v1", "OpenAI-compatible local model base URL")
	dreamModel := flag.String("dream-model", "E:/models/gguf/Qwen3-4B-Instruct-2507-Q4_K_M.gguf", "local model name")
	dreamOps := flag.String("dream-ops", "cues,facts,supersede", "comma-separated dream operations")
	dreamConcurrency := flag.Int("dream-concurrency", 2, "concurrent dream requests")
	dreamApply := flag.Bool("dream-apply-supersession", false, "apply supersession proposals")
	flag.Parse()

	if *dreamCapture != "" && *dreamReplay != "" {
		fmt.Fprintln(os.Stderr, "-dream-capture and -dream-replay are mutually exclusive")
		os.Exit(2)
	}
	dreamEnabled := *dreamCapture != "" || *dreamReplay != ""
	if dreamEnabled && strings.TrimSpace(*datasetPath) == "" {
		*datasetPath = longmemeval.DefaultEvalsDatasetPath
	}
	resolvedProtocol, err := resolveProtocol(*protocol, strings.TrimSpace(*datasetPath))
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(2)
	}
	if resolvedProtocol == longmemeval.ProtocolPerQuestion {
		if *sweep || *useJudge || *useOllamaJudge {
			fmt.Fprintln(os.Stderr, "-sweep, -judge and -ollama-judge are not supported with -protocol per-question (retrieval-only)")
			os.Exit(2)
		}
		opts := longmemeval.RunOptions{
			DatasetPath:    strings.TrimSpace(*datasetPath),
			K:              *k,
			Mode:           strings.TrimSpace(*mode),
			QuestionsLimit: *questionsLimit,
			Workers:        *workers,
			Protocol:       resolvedProtocol,
			Sample:         *sample,
			Seed:           *seed,
		}
		if dreamEnabled {
			var ops []string
			for _, op := range strings.Split(*dreamOps, ",") {
				if op = strings.TrimSpace(op); op != "" {
					ops = append(ops, op)
				}
			}
			path := *dreamReplay
			if *dreamCapture != "" {
				path = *dreamCapture
			}
			log, err := longmemeval.OpenDreamLog(path, *dreamCapture != "", dream.Options{
				BaseURL: *dreamURL, Model: *dreamModel, Ops: ops, Concurrency: *dreamConcurrency, ApplySupersession: *dreamApply,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "dream log: %v\n", err)
				os.Exit(1)
			}
			opts.PreRetrieval = log.Hook
			if opts.Workers == 0 {
				opts.Workers = 1
			}
		}
		os.Exit(runPerQuestion(opts, *jsonOut))
	}
	if dreamEnabled {
		fmt.Fprintln(os.Stderr, "dream capture and replay require the per-question protocol")
		os.Exit(2)
	}
	if *sample > 0 {
		fmt.Fprintln(os.Stderr, "-sample requires -protocol per-question")
		os.Exit(2)
	}

	if *sweep {
		baseOpts := longmemeval.RunOptions{
			FixturePath:     *fixturePath,
			DatasetPath:     *datasetPath,
			K:               *k,
			Enforce:         false,
			SkipLatencyGate: true,
			QuestionsLimit:  *questionsLimit,
			Workers:         *workers,
		}
		results := longmemeval.RunLmeSweep(baseOpts, nil)
		fmt.Println("Ohara LongMemEval benchmark — sweep results")
		fmt.Println()
		fmt.Printf("%-28s %-10s %-10s %-10s %-10s %-10s %-10s\n",
			"Mode", "Recall@1", "Recall@3", "MRR", "nDCG@5", "P95(ms)", "Passed/Total")
		fmt.Println(strings.Repeat("-", 100))
		for _, r := range results {
			errTag := ""
			if r.Error != "" {
				errTag = " ERROR"
			}
			fmt.Printf("%-28s %-10.3f %-10.3f %-10.3f %-10.3f %-10.1f %d/%-10d%s\n",
				r.Name,
				r.Report.OverallMetrics.RecallAt1,
				r.Report.OverallMetrics.RecallAt3,
				r.Report.OverallMetrics.MRR,
				r.Report.OverallMetrics.NDCGAt5,
				r.Report.Latency.P95Ms,
				r.Report.PassedQuestions, r.Report.TotalQuestions,
				errTag,
			)
		}
		if *jsonOut {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(results)
		}
		return
	}

	opts := longmemeval.RunOptions{
		FixturePath:     *fixturePath,
		DatasetPath:     *datasetPath,
		K:               *k,
		Enforce:         *enforce,
		SkipLatencyGate: *skipLatency,
		Mode:            strings.TrimSpace(*mode),
		QuestionsLimit:  *questionsLimit,
		Workers:         *workers,
	}
	if *useJudge {
		opts.Judge = longmemeval.OverlapJudge{}
	}
	if *useOllamaJudge {
		opts.Judge = longmemevaljudge.NewOllamaJudge(longmemevaljudge.OllamaJudgeConfig{
			URL:   *ollamaURL,
			Model: *ollamaModel,
		})
		fmt.Fprintf(os.Stderr, "Ollama judge: model=%s url=%s\n", *ollamaModel, *ollamaURL)
	}

	report, err := longmemeval.RunBenchmark(opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "benchmark error: %v\n\n", err)
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if encodeErr := enc.Encode(report); encodeErr != nil {
			fmt.Fprintf(os.Stderr, "json encode error: %v\n", encodeErr)
			os.Exit(1)
		}
		if err != nil {
			os.Exit(1)
		}
		return
	}

	fmt.Println("Ohara LongMemEval benchmark")
	fmt.Println()
	fmt.Printf("Fixture: %s\n", report.FixtureDescription)
	if report.Embedder != "" {
		fmt.Printf("Mode: %s (embedder: %s)\n", report.RetrievalMode, report.Embedder)
	} else {
		fmt.Printf("Mode: %s\n", report.RetrievalMode)
	}
	fmt.Printf("Embedded memories: %d\n", report.EmbeddedMemories)
	if report.JudgeEnabled {
		label := judgeLabel(report, *useOllamaJudge, *ollamaModel)
		fmt.Printf("Judge: %s (mean score: %.3f)\n", label, report.JudgeMeanScore)
	}
	fmt.Printf("Questions: %d\n", report.TotalQuestions)
	fmt.Printf("Passed: %d\n", report.PassedQuestions)
	fmt.Printf("Failed: %d\n", report.FailedQuestions)
	fmt.Printf("Runtime: %.0fms\n", report.RuntimeMs)

	fmt.Println("\nOverall metrics:")
	fmt.Printf("  Recall@1: %.3f\n", report.OverallMetrics.RecallAt1)
	fmt.Printf("  Recall@3: %.3f\n", report.OverallMetrics.RecallAt3)
	fmt.Printf("  Recall@5: %.3f\n", report.OverallMetrics.RecallAt5)
	fmt.Printf("  MRR: %.3f\n", report.OverallMetrics.MRR)
	fmt.Printf("  nDCG@5: %.3f\n", report.OverallMetrics.NDCGAt5)

	fmt.Println("\nDistance metrics (near→far):")
	for _, dist := range longmemeval.SortedDistanceKeys(report.DistanceMetrics) {
		m := report.DistanceMetrics[dist]
		fmt.Printf("  %-8s: recall@3=%-7.3f  recall@5=%-7.3f  mrr=%-7.3f  cases=%-2d passed=%-2d\n",
			dist, m.RecallAt3, m.RecallAt5, m.MRR, m.TotalCases, m.Passed)
	}

	fmt.Println("\nPer-category:")
	for _, cat := range longmemeval.SortedCategoryKeys(report.CategoryMetrics) {
		m := report.CategoryMetrics[cat]
		fmt.Printf("  %-22s: recall@3=%-7.3f  mrr=%-7.3f  cases=%-2d passed=%-2d\n",
			cat, m.RecallAt3, m.MRR, m.TotalCases, m.Passed)
	}

	fmt.Println("\nLatency (per-question):")
	fmt.Printf("  p50: %.1fms\n", report.Latency.P50Ms)
	fmt.Printf("  p95: %.1fms\n", report.Latency.P95Ms)
	fmt.Printf("  max: %.1fms\n", report.Latency.MaxMs)
	fmt.Printf("  mean: %.1fms\n", report.Latency.MeanMs)

	fmt.Println("\nThresholds:")
	fmt.Printf("  overall recall@3 SLO: >= %.2f\n", report.Thresholds.OverallRecallAt3)
	fmt.Printf("  near recall@3 SLO:    >= %.2f\n", report.Thresholds.NearRecallAt3)
	fmt.Printf("  medium recall@3 SLO:  >= %.2f\n", report.Thresholds.MediumRecallAt3)
	fmt.Printf("  far recall@3 SLO:     >= %.2f\n", report.Thresholds.FarRecallAt3)
	fmt.Printf("  MRR SLO:              >= %.2f\n", report.Thresholds.MRROverall)
	fmt.Printf("  latency p95 SLO:      <= %.0fms\n", report.Thresholds.LatencyP95MsMax)
	fmt.Printf("  latency max SLO:      <= %.0fms\n", report.Thresholds.LatencyMaxMsMax)

	fmt.Println("\nFailures:")
	if len(report.Failures) == 0 {
		fmt.Println("  none")
	} else {
		for _, f := range report.Failures {
			fmt.Printf("  - %s (%s | %s)\n", f.QuestionID, f.Distance, f.Category)
			fmt.Printf("    query:   %q\n", f.Query)
			fmt.Printf("    expect:  %v\n", f.ExpectedKeys)
			fmt.Printf("    actual:  %v\n", f.ActualKeys)
			fmt.Printf("    reason:  %s\n", f.Reason)
		}
	}

	fmt.Println()

	if err != nil {
		os.Exit(1)
	}
}

// resolveProtocol picks the dataset protocol. Per-question is the default when a
// dataset is supplied; the curated fixture (no -dataset) always uses the
// original global harness.
func resolveProtocol(flagValue, datasetPath string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(flagValue)) {
	case "":
		if datasetPath != "" {
			return longmemeval.ProtocolPerQuestion, nil
		}
		return longmemeval.ProtocolGlobal, nil
	case longmemeval.ProtocolGlobal:
		return longmemeval.ProtocolGlobal, nil
	case longmemeval.ProtocolPerQuestion:
		if datasetPath == "" {
			return "", fmt.Errorf("-protocol per-question requires -dataset")
		}
		return longmemeval.ProtocolPerQuestion, nil
	default:
		return "", fmt.Errorf("unknown -protocol %q (want per-question or global)", flagValue)
	}
}

func runPerQuestion(opts longmemeval.RunOptions, jsonOut bool) int {
	report, err := longmemeval.RunPerQuestion(context.Background(), opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "benchmark error: %v\n", err)
		if report.SelectedQuestions == 0 {
			return 1
		}
	}
	if jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if encodeErr := enc.Encode(report); encodeErr != nil {
			fmt.Fprintf(os.Stderr, "json encode error: %v\n", encodeErr)
			return 1
		}
	} else {
		printPerQuestion(report)
	}
	if err != nil {
		return 1
	}
	return 0
}

func printPerQuestion(r longmemeval.PerQuestionReport) {
	fmt.Println("Ohara LongMemEval benchmark (per-question protocol)")
	fmt.Println()
	fmt.Printf("Dataset: %s\n", r.DatasetPath)
	fmt.Printf("Mode: %s (embedder: %s)\n", r.RetrievalMode, r.Embedder)
	fmt.Printf("Questions: %d selected of %d (sample=%d seed=%d limit=%d)\n",
		r.SelectedQuestions, r.DatasetQuestions, r.Sample, r.Seed, r.QuestionsLimit)
	fmt.Printf("Scored: %d  Abstention (excluded): %d  Errored: %d\n",
		r.ScoredQuestions, r.AbstentionQuestions, r.ErroredQuestions)
	fmt.Printf("Workers: %d  Runtime: %.0fms\n", r.Workers, r.RuntimeMs)
	fmt.Println()
	header := fmt.Sprintf("%-26s %5s %5s %6s %6s %6s %6s %6s %6s %6s %7s",
		"Type", "N", "Abs", "R@1", "R@3", "R@5", "R@10", "RA@5", "RA@10", "MRR", "nDCG10")
	fmt.Println(header)
	fmt.Println(strings.Repeat("-", len(header)))
	row := func(name string, m longmemeval.SessionMetrics) {
		fmt.Printf("%-26s %5d %5d %6.3f %6.3f %6.3f %6.3f %6.3f %6.3f %6.3f %7.3f\n",
			name, m.Questions, m.Abstention, m.RecallAt1, m.RecallAt3, m.RecallAt5, m.RecallAt10,
			m.RecallAllAt5, m.RecallAllAt10, m.MRR, m.NDCGAt10)
	}
	for _, t := range longmemeval.SortedSessionMetricKeys(r.ByQuestionType) {
		row(t, r.ByQuestionType[t])
	}
	row("overall", r.Overall)
	fmt.Println()
	fmt.Printf("Per-question timing (ms): seed p50=%.1f p95=%.1f total=%.0f | hook p50=%.1f total=%.0f | query p50=%.1f p95=%.1f\n",
		r.Timing.Seed.P50Ms, r.Timing.Seed.P95Ms, r.Timing.SeedTotalMs,
		r.Timing.Hook.P50Ms, r.Timing.HookTotalMs,
		r.Timing.Query.P50Ms, r.Timing.Query.P95Ms)
}

func judgeLabel(report longmemeval.Report, useOllama bool, ollamaModel string) string {
	if useOllama {
		return fmt.Sprintf("ollama/%s", ollamaModel)
	}
	if strings.Contains(strings.ToLower(report.FixtureDescription), "json array dataset") {
		return "containment"
	}
	return "overlap"
}
