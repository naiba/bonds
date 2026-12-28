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
	parts := splitComponents(f.Value)
	for i, value := range parts {
		parts[i] = componentParser.Replace(value)
	}
	return parts
}

// Split the wire text, before =3B becomes a semicolon. Each backslash
// quotes the next byte, so an even run leaves a real delimiter.
func splitComponents(value string) []string {
	var parts []string
	start := 0
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '\\':
			i++
		case ';':
			parts = append(parts, value[start:i])
			start = i + 1
		}
	}
	return append(parts, value[start:])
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
