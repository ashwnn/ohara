package dream

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ashwnn/ohara/internal/token"
)

var stopwords = map[string]bool{
	"the": true, "and": true, "for": true, "are": true, "but": true,
	"not": true, "you": true, "all": true, "can": true, "had": true,
	"was": true, "our": true, "has": true, "have": true, "been": true,
	"were": true, "they": true, "this": true, "that": true, "with": true,
	"from": true, "will": true, "would": true, "their": true, "what": true,
	"when": true, "which": true, "your": true, "into": true, "than": true,
	"then": true, "these": true, "only": true, "over": true, "about": true,
}

func normalizedWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func normalizeFact(text string) string {
	return strings.Join(normalizedWords(text), " ")
}

func contentWords(text string) map[string]bool {
	result := map[string]bool{}
	for _, word := range normalizedWords(text) {
		if utf8.RuneCountInString(word) >= 3 && !stopwords[word] {
			result[word] = true
		}
	}
	return result
}

func supportedFact(text string, source map[string]bool) bool {
	if strings.TrimSpace(text) == "" || len(strings.Fields(text)) > 60 {
		return false
	}
	words := contentWords(text)
	if len(words) == 0 {
		return false
	}
	matches := 0
	for word := range words {
		if source[word] {
			matches++
		}
	}
	return matches*5 >= len(words)*3
}

func chunkText(text string, maxTokens, overlap int) []string {
	words := strings.Fields(text)
	if len(words) == 0 {
		return nil
	}
	var chunks []string
	for start := 0; start < len(words); {
		lo, hi := start+1, len(words)
		end := lo
		for lo <= hi {
			mid := lo + (hi-lo)/2
			if token.Count(strings.Join(words[start:mid], " ")) <= maxTokens {
				end, lo = mid, mid+1
			} else {
				hi = mid - 1
			}
		}
		chunks = append(chunks, strings.Join(words[start:end], " "))
		if end == len(words) {
			break
		}
		next := end
		for next > start+1 && token.Count(strings.Join(words[next-1:end], " ")) <= overlap {
			next--
		}
		start = next
	}
	return chunks
}
