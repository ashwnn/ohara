package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"

	"github.com/ashwnn/ohara/internal/dream"
	"github.com/ashwnn/ohara/internal/store"
)

func parseDreamOptions(args []string) (dream.Options, bool, error) {
	opts := dream.Options{BaseURL: os.Getenv("OHARA_DREAM_URL"), Model: os.Getenv("OHARA_DREAM_MODEL")}
	if opts.BaseURL == "" {
		opts.BaseURL = "http://localhost:8080/v1"
	}
	jsonOutput := false
	for i := 0; i < len(args); i++ {
		name, value, hasValue := strings.Cut(args[i], "=")
		switch name {
		case "--apply-supersession", "--json":
			if hasValue {
				return opts, false, fmt.Errorf("%s does not take a value", name)
			}
			if name == "--json" {
				jsonOutput = true
			} else {
				opts.ApplySupersession = true
			}
			continue
		case "--project", "--ops", "--limit", "--concurrency", "--url", "--model":
			if !hasValue {
				if i+1 >= len(args) || strings.HasPrefix(args[i+1], "--") {
					return opts, false, fmt.Errorf("%s requires a value", name)
				}
				i++
				value = args[i]
			}
		default:
			return opts, false, fmt.Errorf("unknown dream argument %q", args[i])
		}
		switch name {
		case "--project":
			opts.Project = value
		case "--url":
			opts.BaseURL = value
		case "--model":
			opts.Model = value
		case "--ops":
			for _, part := range strings.Split(value, ",") {
				op := strings.TrimSpace(part)
				if op != "cues" && op != "facts" && op != "supersede" {
					return opts, false, fmt.Errorf("unknown dream operation %q", op)
				}
				opts.Ops = append(opts.Ops, op)
			}
		case "--limit", "--concurrency":
			n, err := strconv.Atoi(value)
			if err != nil || n < 0 || (name == "--concurrency" && n == 0) {
				return opts, false, fmt.Errorf("invalid %s value %q", name, value)
			}
			if name == "--limit" {
				opts.Limit = n
			} else {
				opts.Concurrency = n
			}
		}
	}
	return opts, jsonOutput, nil
}

func executeDream(ctx context.Context, cfg store.Config, args []string, out io.Writer) (retErr error) {
	opts, jsonOutput, err := parseDreamOptions(args)
	if err != nil {
		return err
	}
	s, err := storeNew(cfg)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, s.Close()) }()
	report, runErr := dream.Run(ctx, s, opts)
	if report != nil {
		if jsonOutput {
			if err := json.NewEncoder(out).Encode(report); err != nil {
				return errors.Join(runErr, fmt.Errorf("write dream report: %w", err))
			}
		} else if _, err := fmt.Fprintf(out,
			"Processed: %d\nCues written: %d\nFacts created: %d\nFacts rejected: %d\nSupersessions proposed: %d\nSupersessions applied: %d\nErrors: %d\nPrompt tokens: %d\nCompletion tokens: %d\nWall time: %s\n",
			report.Processed, report.CuesWritten, report.FactsCreated, report.FactsRejected,
			report.SupersessionsProposed, report.SupersessionsApplied, report.Errors,
			report.PromptTokens, report.CompletionTokens, report.Wall); err != nil {
			return errors.Join(runErr, fmt.Errorf("write dream report: %w", err))
		} else {
			for _, detail := range report.ErrorDetails {
				if _, err := fmt.Fprintf(out, "  memory #%d %s: %s\n", detail.MemoryID, detail.Op, detail.Message); err != nil {
					return errors.Join(runErr, fmt.Errorf("write dream report: %w", err))
				}
			}
		}
	}
	if runErr == nil && report != nil && report.Errors > 0 {
		return fmt.Errorf("%d dream error(s); see memory_jobs.last_error for details", report.Errors)
	}
	return runErr
}

func realCmdDream(cfg store.Config) {
	args := os.Args[2:]
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Println("Usage: ohara dream [--project X] [--ops cues,facts,supersede] [--limit N] [--concurrency N] [--apply-supersession] [--url URL] [--model M] [--json]")
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := executeDream(ctx, cfg, args, os.Stdout); err != nil {
		fatal("dream: " + err.Error())
	}
}
