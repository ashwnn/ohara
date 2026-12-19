package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/ashwnn/ohara/internal/store"
)

func TestValidateAgentTrust(t *testing.T) {
	stubExitWithPanic(t)
	cfg := store.Config{DataDir: t.TempDir(), NoJobWorker: true, RetrievalMode: "fts5"}
	st, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddMemory(store.AddMemoryParams{ProjectID: "ledger", Kind: store.MemoryKindConfig,
		Title: "Agent config", Body: "Retry once", TrustLevel: "agent"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	realCmdValidate(cfg)
}

func TestTrustCommands(t *testing.T) {
	cfg := store.Config{DataDir: t.TempDir(), NoJobWorker: true, RetrievalMode: "fts5"}
	st, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	add := func(title string) int64 {
		t.Helper()
		id, err := st.AddMemory(store.AddMemoryParams{ProjectID: "ledger", Kind: store.MemoryKindConfig, Title: title, Body: title})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	root, leaf := add("Retries = 2"), add("Retries = 3")
	if err := st.RecordLineage(leaf, root, "derived_from", "r1"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DetectAndRecordConflicts("ledger", root); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	run := func(cmd string, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := runTrustCommand(cfg, cmd, args, &out); err != nil {
			t.Fatalf("%s %v: %v", cmd, args, err)
		}
		return out.String()
	}
	if got := run("verify", fmt.Sprint(root), "--reason", "confirmed"); !strings.Contains(got, `"verified_by":"cli"`) {
		t.Fatalf("verify: %s", got)
	}
	if got := run("conflicts", "--project", "ledger"); !strings.Contains(got, `"status":"open"`) {
		t.Fatalf("conflicts: %s", got)
	}
	if got := run("conflicts", "--status", "resolved"); strings.TrimSpace(got) != "[]" {
		t.Fatalf("resolved conflicts: %s", got)
	}
	if got := run("revoke", fmt.Sprint(root), "--cascade=false"); !strings.Contains(got, `"cascaded_ids":[]`) {
		t.Fatalf("revoke without cascading: %s", got)
	}
	if got := run("revoke", fmt.Sprint(root), "--reason", "withdraw descendants"); !strings.Contains(got, fmt.Sprintf(`"cascaded_ids":[%d]`, leaf)) {
		t.Fatalf("revoke with default cascade: %s", got)
	}
	if got := run("audit", "log", "--limit", "1"); !strings.Contains(got, `"reason":"withdraw descendants"`) {
		t.Fatalf("audit log: %s", got)
	}
	if got := run("audit", "verify", "--limit", "1"); !strings.Contains(got, `"valid":true`) || !strings.Contains(got, `"entries":[{`) {
		t.Fatalf("verify audit with recent entries: %s", got)
	}
	for _, args := range [][]string{{"verify"}, {"revoke", "abc"}, {"conflicts", "--status", "typo"}, {"audit", "log", "--limit", "0"}} {
		if err := runTrustCommand(cfg, args[0], args[1:], &bytes.Buffer{}); err == nil {
			t.Fatalf("invalid args accepted: %v", args)
		}
	}
	st, err = store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Exec("UPDATE audit_log SET reason = 'tampered' WHERE seq = 1"); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runTrustCommand(cfg, "audit", nil, &out); err == nil || !strings.Contains(out.String(), `"valid":false`) {
		t.Fatalf("tampered audit: %s, %v", out.String(), err)
	}
}
