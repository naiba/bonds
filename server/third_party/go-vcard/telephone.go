package vcard

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

var (
	invalidTelephone = errors.New("vcard: invalid telephone URI")
	globalNumber     = regexp.MustCompile(`^\+[0-9().-]*[0-9][0-9().-]*$`)
	localNumber      = regexp.MustCompile(`^[0-9A-Fa-f*#().-]*[0-9A-Fa-f*#][0-9A-Fa-f*#().-]*$`)
	contextDomain    = regexp.MustCompile(`^([a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?\.)*[a-zA-Z]([a-zA-Z0-9-]*[a-zA-Z0-9])?\.?$`)
	phoneParameter   = regexp.MustCompile(`^[A-Za-z0-9%_.!~*'()\[\]/:&+$-]+$`)
	subaddress       = regexp.MustCompile(`^[A-Za-z0-9%_.!~*'()/?:@&=+$,-]+$`)
)

// TelephoneSubscriber checks the RFC 3966 number and parameters and returns
// their original spelling without the scheme. Keep escapes intact for export.
func TelephoneSubscriber(value string) (string, error) {
	scheme, subscriber, ok := strings.Cut(value, ":")
	if !ok || !strings.EqualFold(scheme, "tel") {
		return "", invalidTelephone
	}
	parts := strings.Split(subscriber, ";")
	global := globalNumber.MatchString(parts[0])
	if !global && !localNumber.MatchString(parts[0]) {
		return "", invalidTelephone
	}
	seen := map[string]bool{}
	for _, part := range parts[1:] {
		name, param, hasValue := strings.Cut(part, "=")
		if !validToken(name) {
			return "", invalidTelephone
		}
		// Split before checking escapes. In a parameter %20 is data, and
		// %3B must not start another parameter. The grammar below rejects
		// raw whitespace and limits escapes to isub and extension values.
		if strings.Contains(param, "%") {
			decoded, err := url.PathUnescape(param)
			if err != nil || strings.ContainsFunc(decoded, unicode.IsControl) {
				return "", invalidTelephone
			}
		}
		name = strings.ToLower(name)
		if seen[name] {
			return "", invalidTelephone
		}
		seen[name] = true
		switch name {
		case "phone-context":
			if !globalNumber.MatchString(param) && !contextDomain.MatchString(param) {
				return "", invalidTelephone
			}
		case "ext":
			if !globalNumber.MatchString("+" + param) {
				return "", invalidTelephone
			}
		case "isub":
			if !subaddress.MatchString(param) {
				return "", invalidTelephone
			}
		default:
			if hasValue && !phoneParameter.MatchString(param) {
				return "", invalidTelephone
			}
		}
	}
	if seen["ext"] && seen["isub"] || global == seen["phone-context"] {
		return "", invalidTelephone
	}
	return subscriber, nil
}
