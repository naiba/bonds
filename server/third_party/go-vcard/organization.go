package vcard

import "strings"

type structuredValue struct {
	value      string
	components []string
}

// Organization returns the organization name followed by its optional units.
// Component boundaries must be decoded before text escapes: \\; and \; have
// different meanings even though generic parseValue collapses them identically.
func (f *Field) Organization() []string {
	if f == nil {
		return nil
	}
	return append([]string(nil), f.components()...)
}

// NewOrganization constructs an ORG field from unescaped components.
func NewOrganization(components []string) *Field {
	f := new(Field)
	f.setComponents(append([]string(nil), components...))
	return f
}

func structuredProperty(key string) bool {
	switch strings.ToUpper(key) {
	case FieldOrganization, FieldAddress, FieldName:
		return true
	}
	return false
}

// The public Value is a flat view. Only retain a separate component list
// when joining the decoded text would lose information. A caller assigning
// a different Value replaces that view, just as for a literal Field.
func (f *Field) setComponents(parts []string) {
	f.Value = strings.Join(parts, ";")
	f.structured = nil
	if strings.Contains(f.Value, "\\") || strings.Count(f.Value, ";") != len(parts)-1 {
		f.structured = &structuredValue{f.Value, parts}
	}
}

func (f *Field) components() []string {
	if f.structured != nil && f.structured.value == f.Value {
		return f.structured.components
	}
	return parseComponents(f.Value, componentSeparators(f.Value))
}

func escapedSeparator(text string, pos int) bool {
	i := pos
	for i > 0 && text[i-1] == '\\' {
		i--
	}
	return (pos-i)%2 != 0
}

func componentSeparators(text string) []int {
	var separators []int
	for i, r := range text {
		if r == ';' && !escapedSeparator(text, i) {
			separators = append(separators, i)
		}
	}
	return separators
}

func parseComponents(text string, separators []int) []string {
	parts := make([]string, 0, len(separators)+1)
	start := 0
	for _, end := range separators {
		parts = append(parts, componentParser.Replace(text[start:end]))
		start = end + 1
	}
	return append(parts, componentParser.Replace(text[start:]))
}

var componentParser = strings.NewReplacer("\\\\", "\\", "\\;", ";", "\\,", ",", "\\n", "\n", "\\N", "\n")

func formatComponents(components []string) string {
	escaped := make([]string, len(components))
	replacer := strings.NewReplacer("\\", "\\\\", ";", "\\;", ",", "\\,", "\r\n", "\\n", "\n", "\\n", "\r", "\\n")
	for i, component := range components {
		escaped[i] = replacer.Replace(component)
	}
	return strings.Join(escaped, ";")
}
