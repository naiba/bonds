package vcard

import (
	"encoding/gob"
	"io"
)

// A snapshot is private to one running sync. Re-encoding as wire text
// would discard duplicate VERSION fields and normalize parameter values.
// Gob alone would lose the decoded structure and charset flags of Field.
type snapshotField struct {
	Field      Field
	Converted  bool
	Components []string
	Lists      map[int]string
}

// WriteSnapshot saves a decoded card for temporary local storage.
func WriteSnapshot(w io.Writer, card Card) error {
	fields := make(map[string][]snapshotField, len(card))
	for key, values := range card {
		for _, f := range values {
			item := snapshotField{Field: *f, Converted: f.convertedCharset}
			if s := f.structured; s != nil && s.value == f.Value {
				item.Components, item.Lists = s.components, s.lists
			}
			fields[key] = append(fields[key], item)
		}
	}
	return gob.NewEncoder(w).Encode(fields)
}

// ReadSnapshot accepts only data written by WriteSnapshot in this process.
func ReadSnapshot(r io.Reader) (Card, error) {
	var fields map[string][]snapshotField
	if err := gob.NewDecoder(r).Decode(&fields); err != nil {
		return nil, err
	}
	card := make(Card, len(fields))
	for key, values := range fields {
		for _, item := range values {
			field := item.Field
			field.convertedCharset = item.Converted
			if item.Components != nil {
				field.structured = &structuredValue{field.Value, item.Components, item.Lists}
			}
			card[key] = append(card[key], &field)
		}
	}
	return card, nil
}
