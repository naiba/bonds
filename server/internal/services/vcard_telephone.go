package services

import (
	"strings"

	"github.com/emersion/go-vcard"
)

// TEL defaults to text in v4 (phone-number in v3). Only an explicit URI is
// converted: storing its tel: scheme makes Bonds' dial links add it twice.
// Keep the entire subscriber, including escaped parameters, so ext/isub and
// phone-context survive imports, subscriptions, edits and exports without loss.
func vcardInformationValue(field *vcard.Field, group string) (string, error) {
	if group != "phone" {
		return field.Value, nil
	}
	if !vcardTextDecoded(field) {
		return "", ErrVCardInvalidData
	}
	if values, present := field.Params[vcard.ParamValue]; present && (len(values) != 1 || strings.TrimSpace(values[0]) == "") {
		return "", ErrVCardInvalidData
	}
	switch strings.ToLower(field.Params.Get(vcard.ParamValue)) {
	case "", "text", "phone-number":
		return field.Value, nil
	case "uri":
		return telephoneURISubscriber(field.Value)
	default:
		return "", ErrVCardInvalidData
	}
}

func telephoneURISubscriber(value string) (string, error) {
	subscriber, err := vcard.TelephoneSubscriber(value)
	if err != nil {
		return "", ErrVCardInvalidData
	}
	return subscriber, nil
}

// Previous imports could retain the scheme. Match those rows without replacing
// their IDs; a successful subsequent write repairs Data in the same transaction.
func storedVCardInformationValue(value, group string) string {
	if group == "phone" {
		if subscriber, err := telephoneURISubscriber(value); err == nil {
			return subscriber
		}
	}
	return value
}
