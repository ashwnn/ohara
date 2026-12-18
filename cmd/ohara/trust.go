package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/ashwnn/ohara/internal/store"
)

func runTrustCommand(cfg store.Config, command string, args []string, out io.Writer) error {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var id int64
	var reason, project, status, auditMode string
	var cascade bool
	var limit int
	switch command {
	case "revoke", "verify":
		if len(args) == 0 {
			return fmt.Errorf("%s requires a memory ID", command)
		}
		var err error
		id, err = strconv.ParseInt(args[0], 10, 64)
		if err != nil || id <= 0 {
			return fmt.Errorf("invalid memory ID: %q", args[0])
		}
		args = args[1:]
		flags.StringVar(&reason, "reason", "", "reason for the change")
		if command == "revoke" {
			flags.BoolVar(&cascade, "cascade", true, "also revoke descendants")
		}
	case "conflicts":
		flags.StringVar(&project, "project", "", "filter by project")
		flags.StringVar(&status, "status", "open", "open or resolved")
		flags.IntVar(&limit, "limit", 50, "maximum conflicts")
	case "audit":
		auditMode = "verify"
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			auditMode, args = args[0], args[1:]
		}
		if auditMode != "verify" && auditMode != "log" {
			return fmt.Errorf("audit action must be verify or log")
		}
		flags.IntVar(&limit, "limit", 50, "maximum recent entries")
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected argument: %q", flags.Arg(0))
	}
	if (command == "audit" || command == "conflicts") && limit <= 0 {
		return fmt.Errorf("limit must be positive")
	}
	if command == "conflicts" && status != "" && status != "open" && status != "resolved" {
		return fmt.Errorf("status must be open or resolved")
	}
	s, err := store.New(cfg)
	if err != nil {
		return err
	}
	defer s.Close()
	enc := json.NewEncoder(out)
	switch command {
	case "revoke":
		if strings.TrimSpace(reason) == "" {
			reason = "revoked from CLI"
		}
		result, err := s.RevokeMemory(store.RevokeRequest{MemoryID: id, Reason: reason, Actor: "cli", Cascade: cascade})
		if err != nil {
			return err
		}
		return enc.Encode(result)
	case "verify":
		if err := s.VerifyMemory(id, "cli", reason); err != nil {
			return err
		}
		item, err := s.PeekMemory(id)
		if err != nil {
			return err
		}
		return enc.Encode(map[string]any{"id": id, "verified_at": item.VerifiedAt, "verified_by": item.VerifiedBy})
	case "conflicts":
		result, err := s.ListConflicts(project, status, limit)
		if err != nil {
			return err
		}
		return enc.Encode(result)
	case "audit":
		filter := store.AuditLogFilter{Limit: limit, Recent: true}
		if auditMode == "log" {
			entries, err := s.GetAuditLog(filter)
			if err != nil {
				return err
			}
			return enc.Encode(entries)
		}
		result, err := s.VerifyAuditLog()
		if err != nil {
			return err
		}
		var includeRecent bool
		flags.Visit(func(f *flag.Flag) { includeRecent = f.Name == "limit" })
		if includeRecent {
			entries, err := s.GetAuditLog(filter)
			if err != nil {
				return err
			}
			err = enc.Encode(struct {
				*store.AuditVerificationResult
				Entries []store.AuditLogEntry `json:"entries"`
			}{result, entries})
		} else {
			err = enc.Encode(result)
		}
		if err == nil && !result.Valid {
			return fmt.Errorf("audit verification failed: %s", result.Error)
		}
		return err
	}
	return fmt.Errorf("unknown command: %s", command)
}
