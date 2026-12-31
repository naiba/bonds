package vcard

import (
	"maps"
	"strings"
)

type structuredValue struct {
	value      string
	components []string
	lists      map[int]string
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

// ListSeparators returns the comma roles of multi-valued N and ADR
// components. Each byte corresponds to one comma in the flat component:
// '1' separates values and '0' denotes a literal comma. Single values
// need no metadata. The returned map is independent of the field.
func (f *Field) ListSeparators() map[int]string {
	if f == nil || f.structured == nil || f.structured.value != f.Value {
		return nil
	}
	return maps.Clone(f.structured.lists)
}

// SetListSeparators restores list boundaries on an assembled N or ADR.
// Discard mismatches rather than interpreting arbitrary text as a list.
func (f *Field) SetListSeparators(lists map[int]string) {
	parts := f.components()
	lists = maps.Clone(lists)
	for i, roles := range lists {
		if i < 0 || i >= len(parts) || strings.Count(parts[i], ",") != len(roles) || !strings.Contains(roles, "1") || strings.Trim(roles, "01") != "" {
			delete(lists, i)
		}
	}
	f.storeComponents(parts, lists)
}

func (f *Field) setComponents(parts []string) {
	// Name and Address expose editable flat strings. Only unchanged
	// components can inherit previously decoded list boundaries.
	lists := f.ListSeparators()
	for i := range lists {
		if i >= len(parts) || parts[i] != f.structured.components[i] {
			delete(lists, i)
		}
	}
	f.storeComponents(parts, lists)
}

func (f *Field) storeComponents(parts []string, lists map[int]string) {
	f.Value = strings.Join(parts, ";")
	f.structured = nil
	if len(lists) != 0 || strings.Contains(f.Value, "\\") || strings.Count(f.Value, ";") != len(parts)-1 {
		f.structured = &structuredValue{f.Value, parts, lists}
	}
}

func (f *Field) components() []string {
	if f.structured != nil && f.structured.value == f.Value {
		return f.structured.components
	}
	parts, _ := parseComponents(f.Value, componentSeparators(f.Value), false)
	return parts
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
		if (r == ';' || r == ',') && !escapedSeparator(text, i) {
			separators = append(separators, i)
		}
	}
	return separators
}

func parseComponents(text string, separators []int, multi bool) ([]string, map[int]string) {
	var parts []string
	var lists map[int]string
	var roles strings.Builder
	start, cursor := 0, 0
	for _, end := range append(separators, len(text)) {
		if end < len(text) && text[end] == ',' {
			if multi {
				roles.WriteString(strings.Repeat("0", strings.Count(text[cursor:end], ",")))
				roles.WriteByte('1')
				cursor = end + 1
			}
			continue
		}
		if roles.Len() != 0 {
			if lists == nil {
				lists = make(map[int]string)
			}
			roles.WriteString(strings.Repeat("0", strings.Count(text[cursor:end], ",")))
			lists[len(parts)] = roles.String()
			roles.Reset()
		}
		parts = append(parts, componentParser.Replace(text[start:end]))
		start, cursor = end+1, end+1
	}
	return parts, lists
}

var componentParser = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\\\\", "\\", "\\;", ";", "\\,", ",", "\\n", "\n", "\\N", "\n")

func (f *Field) formatComponents() string {
	components, lists := f.components(), f.ListSeparators()
	escaped := make([]string, len(components))
	replacer := strings.NewReplacer("\\", "\\\\", ";", "\\;", ",", "\\,", "\r\n", "\\n", "\n", "\\n", "\r", "\\n")
	for i, component := range components {
		if lists[i] == "" {
			escaped[i] = replacer.Replace(component)
			continue
		}
		var b strings.Builder
		for _, role := range lists[i] {
			part, rest, _ := strings.Cut(component, ",")
			b.WriteString(replacer.Replace(part))
			if role == '0' {
				b.WriteByte('\\')
			}
			b.WriteByte(',')
			component = rest
		}
		b.WriteString(replacer.Replace(component))
		escaped[i] = b.String()
	}
	return strings.Join(escaped, ";")
}
