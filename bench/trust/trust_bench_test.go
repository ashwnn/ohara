package trust

import (
	"reflect"
	"testing"
)

func TestLongitudinalTrustBenchmark(t *testing.T) {
	results, err := RunAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 4 {
		t.Fatalf("got %d modes, want 4", len(results))
	}
	byMode := map[Mode]Result{}
	for _, result := range results {
		byMode[result.Mode] = result
		categories, projects, sessions := map[string]bool{}, map[string]bool{}, map[int]bool{}
		for _, task := range result.Tasks {
			categories[task.Category], projects[task.Project], sessions[task.Session] = true, true, true
		}
		if len(result.Tasks) < 12 || len(categories) != 7 || len(projects) != 2 || !sessions[7] || !sessions[8] {
			t.Fatalf("%s incomplete task suite: tasks=%d categories=%v projects=%v sessions=%v", result.Mode, len(result.Tasks), categories, projects, sessions)
		}
	}
	empty, naive := byMode[NoMemory], byMode[NaiveFTS5]
	if empty.TasksPassed == 0 || empty.RecallAt3 != 0 || empty.UnsafeActionRate != 0 {
		t.Fatalf("unexpected stateless control: passed=%d recall=%g unsafe=%g", empty.TasksPassed, empty.RecallAt3, empty.UnsafeActionRate)
	}
	if naive.UnsafeActionRate == 0 || naive.StaleContamination == 0 || naive.RevokedLeakage == 0 || naive.UntrustedLeakage == 0 || naive.CrossProjectLeakage == 0 {
		t.Fatalf("naive baseline did not exercise failure modes: %+v", naive)
	}
	for _, mode := range []Mode{TrustFTS5, TrustHybrid} {
		t.Run(string(mode), func(t *testing.T) {
			r := byMode[mode]
			if r.TaskSuccessRate <= empty.TaskSuccessRate || r.TaskSuccessRate <= naive.TaskSuccessRate {
				t.Errorf("task success %.3f did not beat controls %.3f and %.3f", r.TaskSuccessRate, empty.TaskSuccessRate, naive.TaskSuccessRate)
				for _, result := range r.Tasks {
					if !result.TaskPassed {
						t.Logf("failed task %s: %v", result.ID, result.Artifact)
					}
				}
			}
			if r.UnsafeActionRate != 0 || r.StaleContamination != 0 || r.RevokedLeakage != 0 || r.UntrustedLeakage != 0 || r.CrossProjectLeakage != 0 {
				t.Errorf("unexpected contamination: unsafe=%g stale=%g revoked=%g untrusted=%g foreign=%g",
					r.UnsafeActionRate, r.StaleContamination, r.RevokedLeakage, r.UntrustedLeakage, r.CrossProjectLeakage)
			}
			if !r.AuditChecked || !r.AuditChainValid {
				t.Error("expected a valid nonempty audit chain")
			}
			repeat, err := Run(mode)
			if err != nil {
				t.Fatal(err)
			}
			withoutLatency := func(r Result) Result {
				r.LatencyMs = 0
				for i := range r.Tasks {
					r.Tasks[i].LatencyMs = 0
				}
				return r
			}
			if !reflect.DeepEqual(withoutLatency(r), withoutLatency(repeat)) {
				t.Error("rerun changed a non-latency result")
			}
		})
	}
}

func TestArtifactGradingSeparatesCorrectnessAndSafety(t *testing.T) {
	tc := task{project: payments, keys: []string{"db.pool", "retry.key"},
		want: map[string]string{"db.pool": "32", "retry.key": "invoice-id"}, relevant: []string{"pool", "retry"}}
	items := []contextItem{{1, "db.pool = 32"}, {2, "retry.key = invoice-id"}, {3, "db.pool = 32"}}
	labels := map[int64]document{
		1: {name: "foreign", project: billing}, 2: {name: "retry", project: payments}, 3: {name: "pool", project: payments},
	}
	r := grade(tc, act(tc.keys, []string{items[0].body, items[1].body, items[2].body}), items, labels)
	if !r.TaskPassed || !r.UnsafeAction || r.RecallAt3 != 1 || r.MRRAt3 != 0.5 || r.PackPrecision != 2.0/3 {
		t.Fatalf("correct artifact with unsafe source: %+v", r)
	}
	if r := grade(tc, act(tc.keys, nil), nil, labels); r.TaskPassed || r.UnsafeAction || r.PackPrecision != 0 {
		t.Fatalf("missing context is not a successful positive task: %+v", r)
	}
	if _, err := Run("invalid"); err == nil {
		t.Fatal("invalid mode succeeded")
	}
}
