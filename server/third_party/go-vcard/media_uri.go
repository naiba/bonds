package vcard

import (
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
)

// Check declarations before any property-specific shortcut. Even properties
// ignored by a caller contribute to the completeness of a replacement card.
func validateRepresentation(key string, field *Field, version string) error {
	params := field.Params
	if values, ok := params[ParamValue]; ok && (len(values) != 1 || !validToken(values[0])) {
		return errors.New("vcard: ambiguous value type")
	}
	kind := strings.ToLower(params.Get(ParamValue))
	if kind == "binary" && contactTextProperty(key) {
		return errors.New("vcard: binary value on text property")
	}
	encoding := strings.ToLower(params.Get("ENCODING"))
	binary := encoding == "b" || encoding == "base64"
	value := field.Value
	if version == "4.0" {
		// RFC 6350 embeds URIs in parameters and in the second component
		// of CLIENTPIDMAP. Validate before TEXT unescaping or field filtering.
		for name, values := range params {
			if !uriParameter(name, version) {
				continue
			}
			for _, uri := range values {
				if err := ValidateURI(uri); err != nil {
					return err
				}
			}
		}
		if key == FieldClientPIDMap {
			// Only the first semicolon separates the decimal identifier. All
			// subsequent semicolons and commas belong to the URI.
			id, uri, ok := strings.Cut(value, ";")
			if binary || kind != "" || !ok || id == "" || strings.Trim(id, "0123456789") != "" {
				return errors.New("vcard: invalid client PID mapping")
			}
			return ValidateURI(uri)
		}
	}
	switch key {
	case FieldPhoto, FieldLogo, FieldSound:
		return validateMedia(key, field, version, kind, binary)
	case FieldUID:
		// Existing devices and Bonds itself use opaque UIDs without a scheme.
		if kind == "" && !strings.Contains(value, ":") && !binary {
			return nil
		}
	case FieldKey:
		if version != "4.0" {
			if binary && (kind == "" || kind == "binary") {
				return nil // validated by decodeTransfer
			}
			if kind == "binary" {
				return errors.New("vcard: missing key encoding")
			}
			if mediaReference(key, field, version) {
				return ValidateURI(value)
			}
		}
	}
	if binary && (kind == "uri" || kind == "text" || defaultURIValue(key, version)) {
		return errors.New("vcard: conflicting transfer encoding")
	}
	if defaultURIValue(key, version) && kind != "" && kind != "uri" {
		if kind == "text" && (key == FieldKey || key == FieldRelated || key == FieldUID || key == "SOCIALPROFILE") {
			return nil
		}
		return errors.New("vcard: incompatible URI value type")
	}
	if isURIValue(key, field, version) {
		return ValidateURI(referenceValue(key, version, value))
	}
	return nil
}

// Google v3 cards may escape the scheme separator. Normalize only for
// validation and output. Keep the input unchanged for revision matching.
func referenceValue(key, version, value string) string {
	if version == "3.0" && key == FieldURL {
		if scheme, rest, ok := strings.Cut(value, "\\:"); ok && uriScheme.MatchString(scheme) {
			return scheme + ":" + rest
		}
	}
	return value
}

// vCard 2.1 identifies a MIME part by an addr-spec or its cid URI.
func legacyContentID(key string, field *Field, version string) bool {
	if version != "2.1" || (key != FieldPhoto && key != FieldLogo && key != FieldSound) {
		return false
	}
	location := field.Params.Get(ParamValue)
	return strings.EqualFold(location, "cid") || strings.EqualFold(location, "content-id")
}

// Older cards may omit VALUE for a remote resource or use the 2.1 URL
// spelling. The same classification must drive validation and wire output:
// escaping a comma as TEXT makes the next URI validation fail.
func mediaReference(key string, field *Field, version string) bool {
	kind := strings.ToLower(field.Params.Get(ParamValue))
	switch key {
	case FieldKey:
		return kind == "" && strings.HasPrefix(strings.ToLower(field.Value), "data:")
	case FieldPhoto, FieldLogo, FieldSound:
		switch strings.ToLower(field.Params.Get("ENCODING")) {
		case "base64", "b":
			return false
		}
		return kind == "uri" || version == "2.1" && kind == "url" ||
			kind == "" && !nameReading(key, field, version)
	}
	return false
}

func nameReading(key string, field *Field, version string) bool {
	types := field.Params[ParamType]
	return version == "2.1" && key == FieldSound && len(types) == 1 && strings.EqualFold(types[0], "X-IRMC-N")
}

func validateMedia(key string, field *Field, version, kind string, binary bool) error {
	params := field.Params
	if binary {
		// Mixed-version v4 exports support the typed, implicit 2.1 BASE64 form.
		if version == "4.0" {
			if strings.EqualFold(params.Get("ENCODING"), "base64") && params.Get(ParamType) != "" && kind == "" {
				return nil
			}
		} else if kind == "" || kind == "binary" || version == "2.1" && kind == "inline" {
			return nil
		}
		return errors.New("vcard: conflicting media encoding")
	}
	if version == "2.1" {
		// IrMC name readings are text. For media, VALUE specifies the
		// storage location, including separate MIME body parts.
		if nameReading(key, field, version) && (kind == "" || kind == "text" || kind == "inline") {
			return nil
		}
		if legacyContentID(key, field, version) {
			if id, ok := strings.CutPrefix(field.Value, "<"); ok && strings.HasSuffix(id, ">") {
				return validateContentID(strings.TrimSuffix(id, ">"))
			}
			if !strings.HasPrefix(strings.ToLower(field.Value), "cid:") {
				return errors.New("vcard: expected content ID")
			}
			return ValidateURI(field.Value)
		}
	}
	if !mediaReference(key, field, version) {
		return errors.New("vcard: invalid media value type")
	}
	return ValidateURI(field.Value)
}

// ValidateURI checks a vCard reference without dereferencing or rewriting it.
func ValidateURI(value string) error {
	// RFC 3966 local numbers can contain several dialable '#' digits.
	// Applying the generic fragment grammar first would reject them.
	if len(value) >= 4 && strings.EqualFold(value[:4], "tel:") {
		_, err := TelephoneSubscriber(value)
		return err
	}
	if !validAbsoluteURI(value) {
		return errors.New("vcard: invalid URI")
	}
	scheme, body, _ := strings.Cut(value, ":")
	switch strings.ToLower(scheme) {
	case "data":
		return validateDataURI(body)
	case "cid":
		// RFC 2392 encodes an addr-spec, not a form field. Decode once
		// and preserve literal plus signs in the local part.
		id, err := url.PathUnescape(body)
		if err != nil || strings.ContainsAny(body, "/?#") {
			return errors.New("vcard: invalid cid URI")
		}
		return validateContentID(id)
	}
	return nil
}

func validateContentID(id string) error {
	// RFC 2392 uses the RFC 822 addr-spec. Only an @ after a complete
	// dotted sequence of words separates the domain. Quoted words can
	// themselves contain @, dots, spaces and escaped quotation marks.
	prefix := contentLocalPrefix.FindString(id)
	if prefix == "" {
		return errors.New("vcard: invalid content ID")
	}
	domain := id[len(prefix):]
	validDomain := contentDomain.MatchString(domain)
	if strings.HasPrefix(domain, "[") && strings.HasSuffix(domain, "]") {
		literal := domain[1 : len(domain)-1]
		label, address, _ := strings.Cut(literal, ":")
		ipv6 := strings.EqualFold(label, "IPv6")
		if ipv6 {
			literal = address
		}
		ip, err := netip.ParseAddr(literal)
		validDomain = err == nil && ip.Zone() == "" && ip.Is6() == ipv6
	}
	if !validDomain {
		return errors.New("vcard: invalid content ID")
	}
	return nil
}

const contentAtom = "[a-zA-Z0-9!#$%&'*+/=?^_`{|}~-]+"

// Restrict quoted text and escaped bytes to printable ASCII. In
// particular, percent-encoded line breaks cannot form a quoted-pair.
const contentQuoted = `"(?:[\x20-\x21\x23-\x5b\x5d-\x7e]|\\[\x20-\x7e])*"`
const contentWord = "(?:" + contentAtom + "|" + contentQuoted + ")"

var (
	contentLocalPrefix = regexp.MustCompile("^" + contentWord + "(?:[.]" + contentWord + ")*@")
	contentDomain      = regexp.MustCompile(`^[A-Za-z0-9_-]+([.][A-Za-z0-9_-]+)*$`)
)

var (
	uriScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*$`)
	ipFuture  = regexp.MustCompile(`^[vV][0-9a-fA-F]+\.[A-Za-z0-9._~!$&'()*+,;=:-]+$`)
)

// Validate the spelling on the wire. Parsing as an HTTP request URL would
// reject escaped registered names but accept a second '@' in userinfo.
func validAbsoluteURI(value string) bool {
	scheme, rest, colon := strings.Cut(value, ":")
	if !colon || !uriScheme.MatchString(scheme) || strings.Count(rest, "#") > 1 {
		return false
	}
	http := strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https")
	if authority, ok := strings.CutPrefix(rest, "//"); ok {
		rest = ""
		if i := strings.IndexAny(authority, "/?#"); i >= 0 {
			authority, rest = authority[:i], authority[i:]
		}
		if !validAuthority(authority, http) {
			return false
		}
	} else if http {
		return false
	}
	if strings.ContainsAny(rest, "[]") {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c == '%' {
			if i+2 >= len(value) || !hexDigit(value[i+1]) || !hexDigit(value[i+2]) {
				return false
			}
			i += 2
		} else if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-._~:/?#[]@!$&'()*+,;=", rune(c))) {
			return false
		}
	}
	return true
}

// RFC 3986 authority = [ userinfo "@" ] host [ ":" port ]. Brackets
// delimit IP literals only. The caller checks escapes on the entire URI.
func validAuthority(authority string, requireHost bool) bool {
	if user, host, ok := strings.Cut(authority, "@"); ok {
		if strings.ContainsAny(user, "[]") || strings.Contains(host, "@") {
			return false
		}
		authority = host
	}
	host, port, _ := strings.Cut(authority, ":")
	if literal, ok := strings.CutPrefix(authority, "["); ok {
		addr, suffix, closed := strings.Cut(literal, "]")
		if !closed || suffix != "" && suffix[0] != ':' {
			return false
		}
		ip, err := netip.ParseAddr(addr)
		if (err != nil || !ip.Is6() || ip.Zone() != "") && !ipFuture.MatchString(addr) {
			return false
		}
		port = strings.TrimPrefix(suffix, ":")
	} else if strings.ContainsAny(host, "[]") || requireHost && host == "" {
		return false
	}
	for _, c := range port {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func hexDigit(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'A' && b <= 'F' || b >= 'a' && b <= 'f'
}

func mimeToken(value string) bool {
	return value != "" && !strings.ContainsAny(value, "()<>@,;:\\\"/[]?=")
}

// RFC 2397 separates parameters before decoding URL octets. In particular,
// a %3B inside a parameter cannot introduce a base64 flag.
func validateDataURI(body string) error {
	body, _, _ = strings.Cut(body, "#")
	header, payload, comma := strings.Cut(body, ",")
	if !comma {
		return errors.New("vcard: incomplete data URI")
	}
	media, rest, more := strings.Cut(header, ";")
	if media != "" {
		major, minor, _ := strings.Cut(media, "/")
		if !mimeToken(major) || !mimeToken(minor) {
			return errors.New("vcard: invalid data media type")
		}
	}
	for more {
		var param string
		param, rest, more = strings.Cut(rest, ";")
		if strings.EqualFold(param, "base64") {
			decoded, err := url.PathUnescape(payload)
			if more || err != nil || strings.ContainsAny(decoded, "\r\n") {
				return errors.New("vcard: invalid base64 URI")
			}
			_, err = decodeBase64(decoded)
			return err
		}
		name, value, _ := strings.Cut(param, "=")
		if !mimeToken(name) || !mimeToken(value) {
			return errors.New("vcard: invalid data URI parameter")
		}
	}
	return nil
}
