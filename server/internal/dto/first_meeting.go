package dto

import (
	"encoding/json"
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

func (at *firstMeetingTime) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	if !ValidFirstMeetingOffset(text) {
		return ErrFirstMeetingOffset
	}
	t, err := time.Parse(time.RFC3339Nano, text)
	*at = firstMeetingTime(t)
	return err
}

func (r *CreateContactRequest) UnmarshalJSON(data []byte) error {
	type fields CreateContactRequest
	input := struct {
		*fields
		FirstMetAt *firstMeetingTime `json:"first_met_at"`
	}{(*fields)(r), (*firstMeetingTime)(r.FirstMetAt)}
	if err := json.Unmarshal(data, &input); err != nil {
		return err
	}
	r.FirstMetAt = (*time.Time)(input.FirstMetAt)
	return nil
}

func (r *UpdateContactRequest) UnmarshalJSON(data []byte) error {
	type fields UpdateContactRequest
	input := struct {
		*fields
		FirstMetAt *firstMeetingTime `json:"first_met_at"`
	}{(*fields)(r), (*firstMeetingTime)(r.FirstMetAt)}
	if err := json.Unmarshal(data, &input); err != nil {
		return err
	}
	r.FirstMetAt = (*time.Time)(input.FirstMetAt)
	return nil
}
