package vcard

import (
	"errors"
	"io"
	"sort"
	"strings"
)

// An Encoder formats cards.
type Encoder struct {
	w io.Writer
}

// NewEncoder creates a new Encoder that writes cards to w.
func NewEncoder(w io.Writer) *Encoder {
	return &Encoder{w}
}

// Encode formats a card. The card must have a FieldVersion field.
func (enc *Encoder) Encode(c Card) error {
	return enc.encode(c, formatLine)
}

// EncodeRevision preserves the byte representation used for pending CardDAV
// receipts. It is only for comparing revisions, never for sending a card.
func (enc *Encoder) EncodeRevision(c Card) error {
	return enc.encode(c, func(key string, field *Field, version string) string {
		return formatContentLine(key, field, version, legacyRevision)
	})
}

// EncodeWireRevision keeps parameter ordering and quoting comparable to
// previous receipts, but formats text exactly as sent by Encode.
func (enc *Encoder) EncodeWireRevision(c Card) error {
	return enc.encode(c, func(key string, field *Field, version string) string {
		return formatContentLine(key, field, version, wireRevision)
	})
}

func (enc *Encoder) encode(c Card, line func(string, *Field, string) string) error {
	begin := "BEGIN:VCARD\r\n"
	if _, err := io.WriteString(enc.w, begin); err != nil {
		return err
	}

	version := c.Get(FieldVersion)
	if version == nil {
		return errors.New("vcard: VERSION field missing")
	}
	if _, err := io.WriteString(enc.w, line(FieldVersion, version, version.Value)+"\r\n"); err != nil {
		return err
	}

	var keys []string
	for k := range c {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fields := c[k]
		if strings.EqualFold(k, FieldVersion) {
			continue
		}
		for _, f := range fields {
			if _, err := io.WriteString(enc.w, line(k, f, version.Value)+"\r\n"); err != nil {
				return err
			}
		}
	}

	end := "END:VCARD\r\n"
	_, err := io.WriteString(enc.w, end)
	return err
}

func formatLine(key string, field *Field, version string) string {
	return formatContentLine(key, field, version, wireFormat)
}

type contentFormat uint8

const (
	wireFormat contentFormat = iota
	wireRevision
	legacyRevision
)

func formatContentLine(key string, field *Field, version string, format contentFormat) string {
	v4Params := format == wireFormat && version == "4.0"
	var s string

	if field.Group != "" {
		s += field.Group + "."
	}
	s += key

	var keys []string
	for k := range field.Params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, pk := range keys {
		for i, pv := range field.Params[pk] {
			// Params keeps the source declaration for revision checks. The
			// encoded value after conversion is always UTF-8.
			if pk == "CHARSET" && field.convertedCharset {
				pv = "UTF-8"
			}
			if i == 0 || !v4Params {
				s += ";" + pk + "="
			} else {
				s += ","
			}
			s += formatParam(pk, pv, version, v4Params)
		}
	}

	if structuredProperty(key) {
		s += ":" + field.formatComponents()
	} else if legacyContentID(key, field, version) && !strings.ContainsAny(field.Value, "\r\n") {
		// A quoted-pair belongs to the MIME address. Neither TEXT nor URI
		// escaping preserves the bytes of a bracketed Content-ID.
		s += ":" + field.Value
	} else if isURIValue(key, field, version) || version == "4.0" && key == FieldClientPIDMap ||
		format != legacyRevision && mediaReference(key, field, version) {
		// URI values are not TEXT: escaping the comma breaks data: PHOTO URIs.
		// Encode line breaks/backslashes as URI octets, never as content lines.
		s += ":" + uriValueFormatter.Replace(referenceValue(key, version, field.Value))
	} else if format == legacyRevision {
		s += ":" + revisionValueFormatter.Replace(field.Value)
	} else {
		s += ":" + formatValue(field.Value)
	}
	return s
}

// Explicit VALUE overrides the version's default type. PHOTO is URI by default
// in v4, but not v3; checking only VALUE=uri corrupts remote photos whose builders
// correctly omit that optional parameter. Keep this independent of data source.
func isURIValue(key string, field *Field, version string) bool {
	if valueType := field.Params.Get(ParamValue); valueType != "" {
		return strings.EqualFold(valueType, "uri")
	}
	return defaultURIValue(key, version)
}

func defaultURIValue(key, version string) bool {
	switch strings.ToUpper(key) {
	case "CAPURI":
		return version == "3.0"
	case FieldSource, FieldURL, FieldIMPP, FieldFreeOrBusyURL, FieldCalendarAddressURI, FieldCalendarURI:
		return version == "3.0" || version == "4.0"
	case FieldPhoto, FieldGeolocation, FieldLogo, FieldMember, FieldRelated,
		FieldSound, FieldUID, FieldKey, "CONTACT-URI", "ORG-DIRECTORY", "SOCIALPROFILE":
		return version == "4.0"
	default:
		return false
	}
}

// URI parameters can contain commas and semicolons. Use the same wire
// representation for GEO (RFC 6350) and AUTHOR (RFC 9554).
func uriParameter(key, version string) bool {
	return version == "4.0" && (key == ParamGeolocation || key == "AUTHOR")
}

func formatParam(k, v, version string, v4Params bool) string {
	if uriParameter(k, version) {
		return `"` + uriValueFormatter.Replace(v) + `"`
	}
	if v4Params {
		// RFC 6350 delimits each parameter element independently. RFC 6868
		// escapes quotes and newlines, but a backslash is ordinary data.
		value := caretFormatter.Replace(v)
		if strings.ContainsAny(value, ",:;") || strings.HasSuffix(value, `\`) {
			// TYPE also allows an entire list in quotes. Preserve the old
			// distinction for a custom label containing a literal comma.
			if strings.EqualFold(k, ParamType) {
				value = strings.ReplaceAll(value, ",", `\,`)
			}
			return `"` + value + `"`
		}
		return value
	}
	value := paramFormatter.Replace(v)
	// A colon or semicolon inside a value cannot delimit a property.
	if strings.ContainsAny(value, ":;") {
		value = `"` + value + `"`
	}
	return value
}

var uriValueFormatter = strings.NewReplacer("\r", "%0D", "\n", "%0A", "\\", "%5C")

var caretFormatter = strings.NewReplacer("^", "^^", `"`, "^'", "\r\n", "^n", "\r", "^n", "\n", "^n")

// A contact label can contain literal quotes even when no outer
// quotes are needed. Property TEXT has different escaping rules.
var paramFormatter = strings.NewReplacer(`\`, `\\`, `"`, `\"`, ",", `\,`, "\r\n", `\n`, "\n", `\n`, "\r", `\n`)

// Old receipts compare the original bytes, including raw carriage returns.
var revisionValueFormatter = strings.NewReplacer("\\", "\\\\", "\n", "\\n", ",", "\\,")

// A CRLF pair in stored text represents a single logical line break.
var valueFormatter = strings.NewReplacer("\r\n", "\\n", "\r", "\\n", "\\", "\\\\", "\n", "\\n", ",", "\\,")

func formatValue(v string) string {
	return valueFormatter.Replace(v)
}
