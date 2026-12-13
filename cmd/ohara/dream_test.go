package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/ashwnn/ohara/internal/dream"
	"github.com/ashwnn/ohara/internal/store"
)

func TestParseDreamOptions(t *testing.T) {
	t.Setenv("OHARA_DREAM_URL", "http://localhost:9999/v1")
	t.Setenv("OHARA_DREAM_MODEL", "env-model")
	opts, jsonOutput, err := parseDreamOptions([]string{
		"--project", "ledger", "--ops=cues, facts,supersede", "--limit", "7",
		"--concurrency=3", "--apply-supersession", "--url", "http://localhost:8091/v1",
		"--model=qwen", "--json",
	})
	if err != nil || !jsonOutput || opts.Project != "ledger" || !reflect.DeepEqual(opts.Ops, []string{"cues", "facts", "supersede"}) ||
		opts.Limit != 7 || opts.Concurrency != 3 || !opts.ApplySupersession ||
		opts.BaseURL != "http://localhost:8091/v1" || opts.Model != "qwen" {
		t.Fatalf("opts=%+v json=%t err=%v", opts, jsonOutput, err)
	}
	opts, jsonOutput, err = parseDreamOptions(nil)
	if err != nil || jsonOutput || opts.BaseURL != "http://localhost:9999/v1" || opts.Model != "env-model" {
		t.Fatalf("env opts=%+v json=%t err=%v", opts, jsonOutput, err)
	}
	t.Setenv("OHARA_DREAM_URL", "")
	opts, _, err = parseDreamOptions(nil)
	if err != nil || opts.BaseURL != "http://localhost:8080/v1" {
		t.Fatalf("default opts=%+v err=%v", opts, err)
	}
	for _, args := range [][]string{
		{"--limit"}, {"--limit", "-1"}, {"--limit=x"}, {"--concurrency", "0"},
		{"--ops", "cues,unknown"}, {"--unknown"}, {"positional"}, {"--json=true"},
	} {
		if _, _, err := parseDreamOptions(args); err == nil {
			t.Errorf("expected error for %q", args)
		}
	}
}

func TestDreamCLIJSON(t *testing.T) {
	cfg := testConfig(t)
	cfg.NoJobWorker = true
	cfg.RetrievalMode = "fts5"
	s, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddMemory(store.AddMemoryParams{ProjectID: "ledger", Kind: store.MemoryKindPattern,
		Title: "Storage", Body: "Keep SQL inside the repository package."}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]string{"content": `{"questions":["where is SQL","which package owns persistence","where are queries","who manages storage"],"keywords":["persistence"]}`}}},
		}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	var output bytes.Buffer
	err = executeDream(context.Background(), cfg, []string{"--project", "ledger", "--ops", "cues",
		"--limit=1", "--concurrency", "2", "--url", server.URL, "--model", "fake", "--json"}, &output)
	var report dream.Report
	if err != nil || json.Unmarshal(output.Bytes(), &report) != nil || report.Processed != 1 || report.CuesWritten != 1 || report.Errors != 0 {
		t.Fatalf("json=%s report=%+v err=%v", output.String(), report, err)
	}
}

func TestDreamCLIDispatch(t *testing.T) {
	old := cmdDream
	called := false
	cmdDream = func(cfg store.Config) { called = strings.HasSuffix(cfg.DataDir, "dream-cli") }
	t.Cleanup(func() { cmdDream = old })
	t.Setenv("OHARA_DATA_DIR", t.TempDir()+"/dream-cli")
	withArgs(t, "ohara", "dream")
	main()
	if !called {
		t.Fatal("dream command was not dispatched")
	}
}

func TestDreamCLIPartialFailureReturnsReport(t *testing.T) {
	cfg := testConfig(t)
	cfg.NoJobWorker = true
	s, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddMemory(store.AddMemoryParams{ProjectID: "ledger", Kind: store.MemoryKindPattern,
		Title: "Storage", Body: "Keep SQL inside the repository package."}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	var output bytes.Buffer
	err = executeDream(context.Background(), cfg, []string{"--ops", "cues", "--url", server.URL, "--json"}, &output)
	var report dream.Report
	if err == nil || !strings.Contains(err.Error(), "memory_jobs.last_error") ||
		json.Unmarshal(output.Bytes(), &report) != nil || report.Errors != 1 || len(report.ErrorDetails) != 1 ||
		report.ErrorDetails[0].Op != "cues" {
		t.Fatalf("json=%s report=%+v err=%v", output.String(), report, err)
	}
	output.Reset()
	err = executeDream(context.Background(), cfg, []string{"--ops", "cues", "--url", server.URL}, &output)
	if err == nil || !strings.Contains(output.String(), "memory #") || !strings.Contains(output.String(), "cues:") {
		t.Fatalf("text report=%s err=%v", output.String(), err)
	}
}
