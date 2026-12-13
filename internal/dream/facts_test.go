package dream

import (
	"strings"
	"testing"

	"github.com/ashwnn/ohara/internal/token"
)

func TestSupportedFact(t *testing.T) {
	source := contentWords("Repository layer owns persistence and stores invoice events after commit.")
	for _, tc := range []struct {
		name, text string
		want       bool
	}{
		{"supported", "Repository layer owns persistence.", true},
		{"sixty percent", "Repository layer owns unknown invented.", true},
		{"unsupported", "Repository entirely replaces all backend infrastructure.", false},
		{"empty", "", false},
		{"only stopwords", "the and for", false},
		{"too long", strings.Repeat("repository ", 61), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := supportedFact(tc.text, source); got != tc.want {
				t.Errorf("supportedFact(%q) = %t, want %t", tc.text, got, tc.want)
			}
		})
	}
}

func TestChunkText(t *testing.T) {
	source := strings.Repeat("Repository stores invoice events after database commit. ", 800)
	chunks := chunkText(source, 1500, 150)
	if len(chunks) < 2 {
		t.Fatalf("expected overlapping chunks, got %d", len(chunks))
	}
	for _, chunk := range chunks {
		if count := token.Count(chunk); count > 1500 {
			t.Fatalf("chunk too long: %d", count)
		}
	}
}
