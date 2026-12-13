package store

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"sort"
	"strings"

	"github.com/ashwnn/ohara/internal/token"
)

type primeMemory struct {
	ID             int64               `json:"id" xml:"id,attr"`
	Kind           string              `json:"kind" xml:"kind,attr"`
	Title          string              `json:"title" xml:"title,attr"`
	Body           string              `json:"body" xml:",chardata"`
	Tags           []string            `json:"tags" xml:"-"`
	Classification string              `json:"classification" xml:"-"`
	DerivedFrom    *int64              `json:"derived_from,omitempty" xml:"derived_from,attr,omitempty"`
	Why            *map[string]float64 `json:"why,omitempty" xml:"-"`
	WhyXML         string              `json:"-" xml:"why,attr,omitempty"`
}

type primeSection struct {
	Name  string        `json:"name" xml:"name,attr"`
	Items []primeMemory `json:"items" xml:"memory"`
}

type primeJSON struct {
	Project    string         `json:"project"`
	Domain     string         `json:"domain"`
	TokenCount int            `json:"token_count"`
	ItemCount  int            `json:"item_count"`
	Truncated  bool           `json:"truncated"`
	Sections   []primeSection `json:"sections"`
	Episodes   []primeMemory  `json:"episodes"`
}

type primeXML struct {
	XMLName   xml.Name       `xml:"context"`
	Project   string         `xml:"project,attr"`
	Truncated bool           `xml:"truncated,attr"`
	Sections  []primeSection `xml:"section"`
}

// BuildPrime renders the scored context selection for a prime request.
func (s *Store) BuildPrime(p PackParams, format string, showActor bool) (string, *PackResult, error) {
	if p.BudgetTokens <= 0 {
		p.BudgetTokens = 2000
	}
	p.MaxBudgetTokens = 8000
	selection, err := s.selectContext(p)
	if err != nil {
		return "", nil, err
	}
	result := renderContextSelection(selection)
	names := []string{"Identity & Preferences", "Decisions", "Patterns", "Known Failures", "Procedures", "Reference", "Episode Tier"}
	sections := make([][]contextEntry, len(names))
	for _, entry := range selection.entries {
		index := 5
		if entry.cand.Item.Classification == "observational" {
			index = 6
		} else {
			switch entry.cand.Item.Kind {
			case MemoryKindIdentity, MemoryKindUserPreference:
				index = 0
			case MemoryKindDecision:
				index = 1
			case MemoryKindPattern:
				index = 2
			case MemoryKindBugfix, MemoryKindPostmortem:
				index = 3
			case MemoryKindProcedure:
				index = 4
			}
		}
		sections[index] = append(sections[index], entry)
	}

	convert := func(entry contextEntry) primeMemory {
		item := entry.cand.Item
		memory := primeMemory{ID: item.ID, Kind: item.Kind, Title: item.Title, Body: entry.body, Tags: item.Tags, Classification: item.Classification, DerivedFrom: item.DerivedFrom}
		if p.Explain {
			why := make(map[string]float64)
			for key, value := range entry.cand.Components {
				if key != "final_score" && value != 0 {
					why[key] = value
				}
			}
			memory.Why = &why
			memory.WhyXML = primeWhy(entry.cand.Components)
		}
		return memory
	}
	data := primeJSON{Project: p.ProjectID, Domain: p.Domain, TokenCount: result.TokenCount, ItemCount: result.ItemCount, Truncated: result.Truncated, Sections: []primeSection{}, Episodes: []primeMemory{}}
	for i, entries := range sections {
		if len(entries) == 0 {
			continue
		}
		sec := primeSection{Name: names[i], Items: []primeMemory{}}
		for _, entry := range entries {
			sec.Items = append(sec.Items, convert(entry))
		}
		if i == len(names)-1 {
			data.Episodes = sec.Items
		} else {
			data.Sections = append(data.Sections, sec)
		}
	}
	var output string
	switch format {
	case "", "md":
		if result.ItemCount == 0 && strings.TrimSpace(p.Task) != "" {
			return "", result, nil
		}
		var b strings.Builder
		fmt.Fprintf(&b, "## Ohara Context: %s", p.ProjectID)
		if p.Domain != "" {
			fmt.Fprintf(&b, " [%s]", p.Domain)
		}
		b.WriteString("\n")
		for i, entries := range sections {
			if len(entries) == 0 {
				continue
			}
			fmt.Fprintf(&b, "\n### %s\n", names[i])
			for _, entry := range entries {
				item := entry.cand.Item
				fmt.Fprintf(&b, "\n**%s** (%s)", item.Title, item.Kind)
				b.WriteString(derivedFromAnnotation(item))
				if len(item.Tags) > 0 {
					fmt.Fprintf(&b, " [%s]", strings.Join(item.Tags, ", "))
				}
				if showActor && item.WrittenBy != "" {
					fmt.Fprintf(&b, " [%s]", item.WrittenBy)
				}
				if item.Kind == MemoryKindProcedure && item.TriggerCondition != "" {
					fmt.Fprintf(&b, " [when: %s]", item.TriggerCondition)
				}
				if item.UtilityWeight > 0 {
					fmt.Fprintf(&b, " [weight: %.2f]", item.UtilityWeight)
				}
				oc := entry.cand.Outcomes
				if oc.Success+oc.Failure+oc.Unknown > 0 {
					fmt.Fprintf(&b, " [outcomes: %d ok, %d fail, %d unknown]", oc.Success, oc.Failure, oc.Unknown)
				}
				if p.Explain {
					fmt.Fprintf(&b, " [why: %s]", primeWhy(entry.cand.Components))
				}
				fmt.Fprintf(&b, "\n%s\n", entry.body)
			}
		}
		fmt.Fprintf(&b, "\n*%d tokens | %d items*", token.Count(b.String()), result.ItemCount)
		if result.Truncated {
			b.WriteString(" (truncated)")
		}
		output = b.String()
	case "json":
		encoded, err := json.Marshal(data)
		if err != nil {
			return "", nil, err
		}
		output = string(encoded)
	case "xml":
		xmlSections := append([]primeSection(nil), data.Sections...)
		if len(data.Episodes) > 0 {
			xmlSections = append(xmlSections, primeSection{Name: "Episode Tier", Items: data.Episodes})
		}
		encoded, err := xml.Marshal(primeXML{Project: p.ProjectID, Truncated: result.Truncated, Sections: xmlSections})
		if err != nil {
			return "", nil, err
		}
		output = string(encoded)
	default:
		return "", nil, fmt.Errorf("unknown prime format %q", format)
	}
	result.Pack = output
	result.TokenCount = token.Count(output)
	return output, result, nil
}

func primeWhy(components map[string]float64) string {
	keys := make([]string, 0, len(components))
	for key, value := range components {
		if key != "final_score" && key != "base_retrieval_score" && value > 0 {
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if components[keys[i]] == components[keys[j]] {
			return keys[i] < keys[j]
		}
		return components[keys[i]] > components[keys[j]]
	})
	if len(keys) > 3 {
		keys = keys[:3]
	}
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s=%+.4f", key, components[key]))
	}
	return strings.Join(parts, ", ")
}
