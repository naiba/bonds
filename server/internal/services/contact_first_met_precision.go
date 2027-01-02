package services

import (
	"errors"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

const (
	contactFirstMetPrecisionFull  = "full"
	contactFirstMetPrecisionMonth = "month"
	contactFirstMetPrecisionYear  = "year"
)

var ErrContactInvalidFirstMetPrecision = errors.New("invalid contact first met precision")

// A midnight input represents the selected calendar day, including when
// the client sent a numeric offset. Other legacy inputs are instants.
func contactFirstMetInput(at time.Time) (*time.Time, *bool) {
	if at.Hour() == 0 && at.Minute() == 0 && at.Second() == 0 && at.Nanosecond() == 0 {
		return new(civilDay(at)), new(false)
	}
	return &at, new(true)
}

// ContactFirstMetResponse projects only stored civil days to UTC.
// PostgreSQL may also return a genuine instant at local midnight or
// beyond the last year JSON can encode. Neither changes the stored value.
func ContactFirstMetResponse(stored *time.Time, instant *bool) *time.Time {
	if stored == nil {
		return nil
	}
	if utc := stored.UTC(); ValidCalendarYear(utc.Year()) && stored.Equal(civilDay(utc)) {
		// Only unmarked historical rows need the UTC midnight convention.
		// For older readers, express a coincident instant at a non-midnight
		// offset without changing the timestamp or calendar year.
		if instant != nil && *instant {
			return new(utc.In(time.FixedZone("", 3600)))
		}
		return &utc
	}
	return new(responseTime(*stored))
}

func matchesContactFirstMet(contact *models.Contact, req dto.UpdateContactRequest) bool {
	if contact.FirstMetAt != nil || req.FirstMetAt != nil {
		if contact.FirstMetAt == nil || req.FirstMetAt == nil {
			return false
		}
		// An unchanged full PUT can echo local midnight from a PostgreSQL
		// read of a non-midnight instant. An explicit field edit still selects
		// the calendar date in the submitted offset.
		if req.ChangedFields == nil && contact.FirstMetAt.Equal(*req.FirstMetAt) {
			return true
		}
		at, instant := contactFirstMetInput(*req.FirstMetAt)
		return contact.FirstMetAt.Equal(*at) && sameProfileValue(contact.FirstMetIsInstant, instant)
	}
	samePart := func(a, b *int) bool {
		return a == b || (a != nil && b != nil && *a == *b)
	}
	return req.FirstMetDatePrecision != nil && *req.FirstMetDatePrecision == responseContactFirstMetPrecision(contact) &&
		samePart(req.FirstMetYear, contact.FirstMetYear) &&
		samePart(req.FirstMetMonth, contact.FirstMetMonth) &&
		samePart(req.FirstMetDay, contact.FirstMetDay)
}

func applyContactFirstMet(reqFirstMetAt *time.Time, reqPrecision *string, reqYear *int, reqMonth *int, reqDay *int, contact *models.Contact) error {
	if reqFirstMetAt != nil {
		// time.Parse also accepts offsets of 24 hours, which cannot be
		// serialized by time.MarshalJSON or reliably round-tripped.
		_, offset := reqFirstMetAt.Zone()
		if !ValidCalendarYear(reqFirstMetAt.Year()) || offset <= -24*3600 || offset >= 24*3600 || offset%60 != 0 {
			return ErrContactInvalidFirstMetPrecision
		}
		contact.FirstMetAt, contact.FirstMetIsInstant = contactFirstMetInput(*reqFirstMetAt)
		fullPrecision := contactFirstMetPrecisionFull
		contact.FirstMetDatePrecision = &fullPrecision
		contact.FirstMetYear = nil
		contact.FirstMetMonth = nil
		contact.FirstMetDay = nil
		return nil
	}

	contact.FirstMetIsInstant = nil
	precision := ""
	if reqPrecision != nil {
		precision = *reqPrecision
	}

	if precision == "" {
		contact.FirstMetAt = nil
		contact.FirstMetDatePrecision = nil
		contact.FirstMetYear = nil
		contact.FirstMetMonth = nil
		contact.FirstMetDay = nil
		return nil
	}

	if !validCalendarParts(reqYear, reqMonth, reqDay) {
		return ErrContactInvalidFirstMetPrecision
	}
	switch precision {
	case contactFirstMetPrecisionYear:
		if reqYear == nil || reqMonth != nil || reqDay != nil {
			return ErrContactInvalidFirstMetPrecision
		}
	case contactFirstMetPrecisionMonth:
		if reqYear == nil || reqMonth == nil || reqDay != nil {
			return ErrContactInvalidFirstMetPrecision
		}
	case contactFirstMetPrecisionFull:
		if reqYear == nil || reqMonth == nil || reqDay == nil {
			return ErrContactInvalidFirstMetPrecision
		}
		fullDate := time.Date(*reqYear, time.Month(*reqMonth), *reqDay, 0, 0, 0, 0, time.UTC)
		contact.FirstMetAt = &fullDate
		contact.FirstMetIsInstant = new(false)
		fullPrecision := contactFirstMetPrecisionFull
		contact.FirstMetDatePrecision = &fullPrecision
		contact.FirstMetYear = nil
		contact.FirstMetMonth = nil
		contact.FirstMetDay = nil
		return nil
	default:
		return ErrContactInvalidFirstMetPrecision
	}

	contact.FirstMetAt = nil
	contact.FirstMetDatePrecision = reqPrecision
	contact.FirstMetYear = reqYear
	contact.FirstMetMonth = reqMonth
	contact.FirstMetDay = reqDay
	return nil
}

func responseContactFirstMetPrecision(contact *models.Contact) string {
	if contact.FirstMetDatePrecision != nil && *contact.FirstMetDatePrecision != "" {
		return *contact.FirstMetDatePrecision
	}
	if contact.FirstMetAt != nil {
		return contactFirstMetPrecisionFull
	}
	if contact.FirstMetYear != nil && contact.FirstMetMonth != nil {
		return contactFirstMetPrecisionMonth
	}
	if contact.FirstMetYear != nil {
		return contactFirstMetPrecisionYear
	}
	return ""
}
