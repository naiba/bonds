package dto

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"time"
)

var ErrFirstMeetingOffset = errors.New("invalid first meeting time zone offset")

// Go accepts minute 60 and hour 24 in numeric zones. Once normalized,
// such a request can even match a receipt for a different legal input.
// Other layouts (including Monica's date-only values) use their own parser.
func ValidFirstMeetingOffset(s string) bool {
	if len(s) < 6 {
		return true
	}
	zone := s[len(s)-6:]
	if (zone[0] != '+' && zone[0] != '-') || zone[3] != ':' {
		return true
	}
	return zone[1:3] < "24" && zone[4:] < "60"
}

type firstMeetingTime time.Time

// Both decoders first resolve their own escapes (including XML entities
// and CDATA). Validate that text before time.Parse loses the zone spelling.
func (at *firstMeetingTime) UnmarshalText(data []byte) error {
	text := string(data)
	if !ValidFirstMeetingOffset(text) {
		return ErrFirstMeetingOffset
	}
	t, err := time.Parse(time.RFC3339Nano, text)
	if err == nil {
		*at = firstMeetingTime(t)
	}
	return err
}

type createContactFields CreateContactRequest
type createContactInput struct {
	*createContactFields
	FirstMetAt *firstMeetingTime `json:"first_met_at" xml:"FirstMetAt"`
}

func (r *CreateContactRequest) UnmarshalJSON(data []byte) error {
	input := createContactInput{(*createContactFields)(r), (*firstMeetingTime)(r.FirstMetAt)}
	if err := json.Unmarshal(data, &input); err != nil {
		return err
	}
	r.FirstMetAt = (*time.Time)(input.FirstMetAt)
	return nil
}

func (r *CreateContactRequest) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	input := createContactInput{(*createContactFields)(r), (*firstMeetingTime)(r.FirstMetAt)}
	if err := d.DecodeElement(&input, &start); err != nil {
		return err
	}
	r.FirstMetAt = (*time.Time)(input.FirstMetAt)
	return nil
}

type updateContactFields UpdateContactRequest
type updateContactInput struct {
	*updateContactFields
	FirstMetAt *firstMeetingTime `json:"first_met_at" xml:"FirstMetAt"`
}

func (r *UpdateContactRequest) UnmarshalJSON(data []byte) error {
	input := updateContactInput{(*updateContactFields)(r), (*firstMeetingTime)(r.FirstMetAt)}
	if err := json.Unmarshal(data, &input); err != nil {
		return err
	}
	r.FirstMetAt = (*time.Time)(input.FirstMetAt)
	return nil
}

func (r *UpdateContactRequest) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	input := updateContactInput{(*updateContactFields)(r), (*firstMeetingTime)(r.FirstMetAt)}
	if err := d.DecodeElement(&input, &start); err != nil {
		return err
	}
	r.FirstMetAt = (*time.Time)(input.FirstMetAt)
	return nil
}
