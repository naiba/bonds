package services

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

const vcardParamAppleOmitYear = "X-APPLE-OMIT-YEAR"

// Optional file fields can be omitted when the destination cannot
// represent them. A synchronization replacement must never do that.
var (
	errUnsupportedBirthday = fmt.Errorf("%w: unsupported birthday", ErrVCardInvalidData)
	errUnparsedBirthday    = fmt.Errorf("%w: unrecognized birthday", ErrVCardInvalidData)
)

// parseVCardBirthday is shared by file imports, subscription pulls and DAV PUT.
// Reading just BDAY's value would persist Apple's placeholder as a real year.
// Only the explicitly marked year is omitted: an unmarked 1604, or a real year
// entered by a client retaining the old parameter, must remain a known year.
func parseVCardBirthday(card vcard.Card) (year, month, day int, err error) {
	fields := card[vcard.FieldBirthday]
	if len(fields) == 0 {
		return
	}
	if len(fields) != 1 || fields[0] == nil {
		return 0, 0, 0, ErrVCardInvalidData
	}
	field := fields[0]
	// Legacy quoted-printable text has already been decoded. Binary
	// digits and unknown textual encodings cannot establish a date.
	if enc, ok := field.Params["ENCODING"]; ok && (len(enc) != 1 || !strings.EqualFold(enc[0], "7bit") && !strings.EqualFold(enc[0], "8bit")) {
		return 0, 0, 0, errUnsupportedBirthday
	}
	value := strings.TrimSpace(field.Value)
	markers, marked := field.Params[vcardParamAppleOmitYear]
	for _, key := range []string{"VALUE", "CALSCALE"} {
		if values, ok := field.Params[key]; ok && (len(values) != 1 || values[0] == "") {
			return 0, 0, 0, ErrVCardInvalidData
		}
	}
	if value == "" && !marked {
		return
	}
	// Equal digits in different calendars or in arbitrary text do not
	// denote the same day. Never let them qualify as a Gregorian echo.
	scale, kind := field.Params.Get("CALSCALE"), field.Params.Get("VALUE")
	if (scale != "" && !strings.EqualFold(scale, "gregorian")) ||
		(kind != "" && !strings.EqualFold(kind, "date") && !strings.EqualFold(kind, "date-and-or-time")) {
		if marked {
			return 0, 0, 0, ErrVCardInvalidData
		}
		return 0, 0, 0, errUnsupportedBirthday
	}
	year, month, day = parseBirthdayString(value)
	if month == 0 || day == 0 {
		if marked {
			return 0, 0, 0, ErrVCardInvalidData
		}
		return 0, 0, 0, errUnparsedBirthday
	}
	if marked {
		if len(markers) != 1 {
			return 0, 0, 0, ErrVCardInvalidData
		}
		omittedYear, parseErr := strconv.Atoi(markers[0])
		if parseErr != nil || !ValidCalendarYear(omittedYear) || fmt.Sprintf("%04d", omittedYear) != markers[0] {
			return 0, 0, 0, ErrVCardInvalidData
		}
		if year == omittedYear {
			year = 0
		}
	}
	return
}

// Before any ownership change or local-wins acknowledgement, allow a
// historical invalid date only as a verbatim echo by its current owner.
func validateIncomingBirthday(tx *gorm.DB, card vcard.Card, vaultID, contactID string, parseErr error) error {
	if parseErr != errUnparsedBirthday || contactID == "" {
		return parseErr
	}
	var current models.Contact
	if err := tx.Preload("ImportantDates.ContactImportantDateType").First(&current, "id=? AND vault_id=?", contactID, vaultID).Error; err != nil {
		return err
	}
	if uid := card.Value(vcard.FieldUID); uid != "" && uid != davOwnerUID(&current) {
		return parseErr
	}
	if card.Value(vcard.FieldBirthday) == contactBirthdayVCardValue(current.ImportantDates) {
		return nil
	}
	return parseErr
}
