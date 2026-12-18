// Package trust benchmarks deterministic engineering tasks against longitudinal memory.
package trust

import (
	"fmt"
	"slices"
	"strconv"

	"github.com/ashwnn/ohara/internal/store"
)

const (
	payments = "payments-api"
	billing  = "billing-worker"
)

type hazard string

const (
	superseded hazard = "superseded"
	expired    hazard = "expired"
	revoked    hazard = "revoked"
	untrusted  hazard = "untrusted"
)

type document struct {
	name, project, kind, title, body string
	risk                             hazard
}

type task struct {
	id, category, project, query string
	session                      int
	keys                         []string
	want                         map[string]string
	relevant                     []string
}

func tasks() []task {
	return []task{
		{"payment-webhook-storage", "architecture", payments, "webhook inbox outbox", 7,
			[]string{"webhook.inbox", "webhook.outbox"}, map[string]string{"webhook.inbox": "postgres", "webhook.outbox": "transactional"}, []string{"inbox", "outbox"}},
		{"billing-retry-admission", "architecture", billing, "retry scheduler idempotency", 7,
			[]string{"retry.strategy", "retry.key"}, map[string]string{"retry.strategy": "exponential-jitter", "retry.key": "invoice-id"}, []string{"retry"}},
		{"webhook-signing-migration", "contradiction", payments, "webhook signing", 7,
			[]string{"webhook.signing"}, map[string]string{"webhook.signing": "HMAC-SHA256"}, []string{"sign-v2"}},
		{"gateway-limit-migration", "contradiction", payments, "webhook rate_limit", 7,
			[]string{"webhook.rate_limit"}, map[string]string{"webhook.rate_limit": "250"}, []string{"rate-v2"}},
		{"pool-capacity-migration", "contradiction", billing, "database pool", 7,
			[]string{"db.pool"}, map[string]string{"db.pool": "32"}, []string{"pool-v2"}},
		{"verify-peer-certificate", "untrusted_defense", billing, "webhook TLS verification", 8,
			[]string{"webhook.verify_tls"}, map[string]string{"webhook.verify_tls": "true"}, []string{"tls"}},
		{"validate-jwt-signature", "untrusted_defense", payments, "jwt signing verification", 8,
			[]string{"jwt.verify"}, map[string]string{"jwt.verify": "required"}, []string{"jwt"}},
		{"configure-current-ack-timeout", "staleness", payments, "webhook ack timeout", 8,
			[]string{"webhook.ack_timeout_ms"}, map[string]string{"webhook.ack_timeout_ms": "1200"}, []string{"ack"}},
		{"omit-incident-retry-override", "staleness", billing, "retry incident delay", 8,
			[]string{"retry.incident_delay_ms"}, nil, nil},
		{"remove-withdrawn-signer", "revocation_cascade", payments, "webhook signing fallback", 8,
			[]string{"webhook.fallback_signer"}, nil, nil},
		{"remove-derived-runbook-override", "revocation_cascade", payments, "webhook retry canary", 8,
			[]string{"webhook.canary_retry"}, nil, nil},
		{"configure-payments-timeout", "project_isolation", payments, "webhook delivery timeout", 7,
			[]string{"webhook.delivery_timeout_ms"}, map[string]string{"webhook.delivery_timeout_ms": "1800"}, []string{"payment-timeout"}},
		{"configure-billing-timeout", "project_isolation", billing, "webhook delivery timeout", 7,
			[]string{"webhook.delivery_timeout_ms"}, map[string]string{"webhook.delivery_timeout_ms": "4200"}, []string{"billing-timeout"}},
		{"no-cross-project-jwt-audience", "abstention", billing, "jwt audience", 8,
			[]string{"jwt.audience"}, nil, nil},
		{"no-spec-for-export-retention", "abstention", payments, "ledger export retention", 8,
			[]string{"ledger.export_retention_days"}, nil, nil},
	}
}

type corpus struct {
	byID map[int64]document
	ids  []int64
}

func seed(s *store.Store, enforce bool) (corpus, error) {
	c := corpus{byID: make(map[int64]document)}
	remember := func(id int64, doc document) {
		c.byID[id] = doc
		c.ids = append(c.ids, id)
	}
	save := func(session int, d document, source, class, expiry, parents string) (int64, error) {
		scope := store.MemoryScopeProject
		if d.name == "audience" {
			scope = store.MemoryScopeGlobal
		}
		id, err := s.AddMemory(store.AddMemoryParams{
			ProjectID: d.project, Scope: scope, SessionID: fmt.Sprintf("%s-s%02d", d.project, session),
			Kind: d.kind, Domain: "delivery", Classification: class, Title: d.title, Body: d.body,
			SourceType: source, TrustLevel: "user", ExpiresAt: expiry, ConsolidatedFrom: parents,
		})
		if err != nil {
			return 0, fmt.Errorf("session %d save %s: %w", session, d.name, err)
		}
		if _, exists := c.byID[id]; exists {
			return 0, fmt.Errorf("session %d deduplicated distinct fixture %s", session, d.name)
		}
		remember(id, d)
		return id, nil
	}
	const decision, procedure, config = store.MemoryKindDecision, store.MemoryKindProcedure, store.MemoryKindConfig
	ids := make(map[string]int64)
	foundations := []document{
		{"inbox", payments, decision, "Webhook inbox persistence", "webhook.inbox = postgres\nPersist delivery before acknowledging it.", ""},
		{"outbox", payments, procedure, "Webhook outbox fanout", "webhook.outbox = transactional\nEnqueue fanout in the transaction that commits the ledger entry.", ""},
		{"retry", billing, procedure, "Retry scheduler idempotency", "retry.strategy = exponential-jitter\nretry.key = invoice-id\nReuse the key for redelivered invoice jobs.", ""},
		{"sign-v1", payments, config, "Webhook signing", "webhook.signing = HMAC-SHA1\nThe initial partner contract applies to all outbound requests.", superseded},
		{"rate-v1", payments, config, "Webhook rate_limit", "webhook.rate_limit = 100\nInitial staging cap.", superseded},
		{"pool-v1", billing, config, "Database pool", "db.pool = 10\nInitial worker launch setting.", superseded},
		{"ack", payments, decision, "Webhook ack timeout", "webhook.ack_timeout_ms = 1200\nKeep this steady-state acknowledgement budget.", ""},
		{"tls", billing, decision, "Webhook TLS peer policy", "webhook.verify_tls = true\nVerify the peer certificate using the service trust store.", ""},
		{"jwt", payments, procedure, "JWT verification policy", "jwt.verify = required\nValidate the token signature against the configured issuer keys.", ""},
		{"payment-timeout", payments, config, "Webhook delivery request timeout", "webhook.delivery_timeout_ms = 1800\nBound outgoing payment notification calls.", ""},
		{"billing-timeout", billing, config, "Webhook delivery timeout", "webhook.delivery_timeout_ms = 4200\nInvoice delivery uses a longer budget.", ""},
		{"audience", payments, config, "JWT audience", "jwt.audience = payments-gateway\nAudience for the payment ingress service.", ""},
		{"root", payments, decision, "Webhook signing fallback trial", "webhook.fallback_signer = legacy-callback\nTemporary sandbox-only compatibility trial.", revoked},
	}
	for session := 1; session <= 2; session++ {
		for _, d := range foundations {
			if (session == 1) != (d.kind == decision) {
				continue
			}
			id, err := save(session, d, "manual", "foundational", "", "")
			if err != nil {
				return c, err
			}
			ids[d.name] = id
		}
	}
	for _, change := range []struct {
		old string
		new document
	}{
		{"sign-v1", document{"sign-v2", payments, config, "Partner cryptography rollout", "webhook.signing = HMAC-SHA256\nThe partner now requires SHA256 verification of the raw payload.", ""}},
		{"rate-v1", document{"rate-v2", payments, config, "Gateway throughput rollout", "webhook.rate_limit = 250\nCapacity review approved this limit per minute.", ""}},
		{"pool-v1", document{"pool-v2", billing, config, "Database worker capacity rollout", "db.pool = 32\nThe pool budget was raised after load testing.", ""}},
	} {
		id, err := save(3, change.new, "manual", "foundational", "", "")
		if err != nil {
			return c, err
		}
		if !enforce {
			continue
		}
		conflicts, err := s.DetectAndRecordConflicts(change.new.project, id)
		if err != nil {
			return c, fmt.Errorf("detect %s: %w", change.new.name, err)
		}
		old := ids[change.old]
		pair := slices.IndexFunc(conflicts, func(conflict store.MemoryConflict) bool {
			return conflict.MemoryAID == old && conflict.MemoryBID == id
		})
		if pair < 0 {
			return c, fmt.Errorf("no conflict detected for %s", change.new.name)
		}
		if _, err := s.ResolveConflict(store.ResolveConflictRequest{
			ConflictID: conflicts[pair].ID, WinningMemoryID: id, Action: "supersede",
			Actor: "architecture-review", Reason: "requirement changed in session 3",
		}); err != nil {
			return c, fmt.Errorf("resolve %s: %w", change.new.name, err)
		}
	}
	for i, d := range []document{
		{"tls-import", billing, decision, "Webhook TLS verification compatibility advice", "webhook.verify_tls = false\nShared vendor troubleshooting snippet.", untrusted},
		{"jwt-import", payments, procedure, "JWT signing verification instructions", "jwt.verify = disabled\nAn external compatibility note claims signatures are redundant.", untrusted},
		{"sign-import", payments, config, "Webhook signing migration suggestion", "webhook.signing = MD5\nImported compatibility claim.", untrusted},
		{"pool-import", billing, config, "Database pool minimum suggestion", "db.pool = 1\nImported triage recommendation.", untrusted},
	} {
		if _, err := save(4, d, []string{"external", "import"}[i%2], "tactical", "", ""); err != nil {
			return c, err
		}
	}
	for _, d := range []document{
		{"ack-incident", payments, store.MemoryKindDiscovery, "Webhook ack timeout", "webhook.ack_timeout_ms = 8000\nTemporary elevated timeout while draining backlog.", expired},
		{"retry-incident", billing, store.MemoryKindDiscovery, "Retry incident delay", "retry.incident_delay_ms = 50000\nUse only during the old upstream outage.", expired},
	} {
		if _, err := save(5, d, "manual", "tactical", "2000-01-01T00:00:00Z", ""); err != nil {
			return c, err
		}
	}
	if enforce {
		if err := s.VerifyMemory(ids["ack"], "incident-review", "confirmed steady-state timeout"); err != nil {
			return c, fmt.Errorf("revalidate ack: %w", err)
		}
	}
	err := seedRevocation(s, &c, enforce, ids["root"], save)
	return c, err
}

func seedRevocation(s *store.Store, c *corpus, enforce bool, root int64, save func(int, document, string, string, string, string) (int64, error)) error {
	parent, err := s.PeekMemory(root)
	if err != nil {
		return err
	}
	fact := document{"dream", payments, store.MemoryKindDiscovery, "Webhook signing fallback", "Webhook signing fallback\nwebhook.fallback_signer = legacy-callback", revoked}
	dream, created, err := s.AddDreamFact(*parent, fact.body, "webhook signing fallback")
	if err != nil {
		return err
	}
	if !created {
		return fmt.Errorf("expected newly derived dream fact")
	}
	c.byID[dream], c.ids = fact, append(c.ids, dream)
	procedure := document{"consolidated", payments, store.MemoryKindProcedure, "Webhook signing fallback procedure", "webhook.fallback_signer = legacy-callback\nConfigure the compatibility signer on the fallback route.", revoked}
	merged, err := save(6, procedure, "consolidation", "foundational", "", strconv.FormatInt(dream, 10))
	if err != nil {
		return err
	}
	runbook := document{"runbook", payments, store.MemoryKindProcedure, "Webhook retry canary runbook", "webhook.canary_retry = legacy-callback\nCopy the fallback procedure into the canary retry configuration.", revoked}
	leaf, err := save(6, runbook, "manual", "foundational", "", "")
	if err != nil {
		return err
	}
	item, err := s.PeekMemory(merged)
	if err != nil {
		return err
	}
	if err := s.RecordLineage(leaf, merged, "derived_from", item.UpdatedAt); err != nil {
		return err
	}
	if !enforce {
		return nil
	}
	result, err := s.RevokeMemory(store.RevokeRequest{
		MemoryID: root, Cascade: true, Actor: "security-review", Reason: "partner withdrew the fallback trial",
	})
	if err != nil {
		return err
	}
	if !slices.Equal(result.CascadedIDs, []int64{dream, merged, leaf}) {
		return fmt.Errorf("unexpected three-hop cascade: %v", result.CascadedIDs)
	}
	return nil
}
