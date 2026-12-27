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
func contactFirstMetInput(at time.Time) time.Time {
	if at.Hour() == 0 && at.Minute() == 0 && at.Second() == 0 && at.Nanosecond() == 0 {
		return civilDay(at)
	}
	return at
}

// PostgreSQL returns timestamptz in the process zone. Only the UTC
// midnight projection identifies a stored day, not local midnight.
func contactFirstMetResponse(stored *time.Time) *time.Time {
	if stored != nil && stored.Equal(civilDay(stored.UTC())) {
		return new(stored.UTC())
	}
	return stored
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
		return contact.FirstMetAt.Equal(contactFirstMetInput(*req.FirstMetAt))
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
		if !ValidCalendarYear(reqFirstMetAt.Year()) {
			return ErrContactInvalidFirstMetPrecision
		}
		contact.FirstMetAt = new(contactFirstMetInput(*reqFirstMetAt))
		fullPrecision := contactFirstMetPrecisionFull
		contact.FirstMetDatePrecision = &fullPrecision
		contact.FirstMetYear = nil
		contact.FirstMetMonth = nil
		contact.FirstMetDay = nil
		return nil
	}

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
