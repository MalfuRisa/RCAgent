// Package intent maps user language to investigation intent.
package intent

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/MalfuRisa/RCAgent-Go/assets"
)

type Panel struct {
	Dataset string   `json:"dataset"`
	Metrics []string `json:"metrics"`
}

type Concept struct {
	Key     string  `json:"key"`
	Label   string  `json:"label"`
	Meaning string  `json:"meaning"`
	Panels  []Panel `json:"panels"`
	Pattern string  `json:"patternSource,omitempty"`
	Flags   string  `json:"patternFlags,omitempty"`
	match   *regexp.Regexp
}

type Dictionary struct {
	concepts []Concept
}

func LoadDictionary() (Dictionary, error) {
	contents, err := assets.FS.ReadFile("concepts.json")
	if err != nil {
		return Dictionary{}, err
	}
	return compileDictionary(contents)
}

func compileDictionary(contents []byte) (Dictionary, error) {
	var data struct {
		Concepts []Concept `json:"concepts"`
	}
	if err := json.Unmarshal(contents, &data); err != nil {
		return Dictionary{}, err
	}
	for i := range data.Concepts {
		item := &data.Concepts[i]
		expr := item.Pattern
		switch item.Flags {
		case "i":
			expr = "(?i)" + expr
		case "":
		default:
			return Dictionary{}, fmt.Errorf("concept %s: unsupported flags %q", item.Key, item.Flags)
		}
		match, err := regexp.Compile(expr)
		if err != nil {
			return Dictionary{}, fmt.Errorf("concept %s: %w", item.Key, err)
		}
		item.match = match
	}
	return Dictionary{data.Concepts}, nil
}

func (d Dictionary) Matches(question string) []Concept {
	normalized := normalizeJSInput(question)
	var out []Concept
	for _, item := range d.concepts {
		if item.match.MatchString(normalized) {
			item.Pattern, item.Flags = "", ""
			out = append(out, item)
		}
	}
	return out
}

func (d Dictionary) hasDataset(name string) bool {
	for _, concept := range d.concepts {
		for _, panel := range concept.Panels {
			if panel.Dataset == name {
				return true
			}
		}
	}
	return false
}

// ECMAScript /i without u keeps long s and Kelvin sign distinct from ASCII.
// Give those two characters a non-word placeholder so Go's Unicode folding
// cannot match the dictionary's ASCII terms. Preserve UTF-16 width for dot.
func normalizeJSInput(question string) string {
	var result strings.Builder
	for _, r := range question {
		switch {
		case r >= 'A' && r <= 'Z':
			result.WriteRune(r + ('a' - 'A'))
		case r == 'ſ' || r == 'K':
			result.WriteByte('\x01')
		case r == '\r' || r == '\u2028' || r == '\u2029':
			result.WriteByte('\n')
		case r > '\uffff':
			result.WriteString("\x01\x01")
		default:
			result.WriteRune(r)
		}
	}
	return result.String()
}
