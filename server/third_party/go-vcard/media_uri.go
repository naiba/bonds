package vcard

import (
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
)

// Check the unfolded value before TEXT unescaping or member filtering.
// A damaged photo must not authorize a whole-card birthday replacement.
func validateMediaURI(key string, field *Field, version string) error {
	media := key == FieldPhoto || key == FieldLogo || key == FieldSound
	kind := field.Params.Get(ParamValue)
	if media {
		if values, ok := field.Params[ParamValue]; ok && (len(values) != 1 || kind == "" || version == "4.0" && !strings.EqualFold(kind, "uri")) {
			return errors.New("vcard: invalid media value type")
		}
		encoding := field.Params.Get("ENCODING")
		if strings.EqualFold(encoding, "b") || strings.EqualFold(encoding, "base64") {
			// decodeTransfer checked the bytes. Only the typed 2.1 BASE64
			// form is supported on mixed-version cards. ENCODING=b alone
			// cannot replace the default URI required by v4.
			legacy := strings.EqualFold(encoding, "base64") && field.Params.Get(ParamType) != ""
			if kind != "" && !strings.EqualFold(kind, "binary") || version == "4.0" && !legacy {
				return errors.New("vcard: conflicting media encoding")
			}
			return nil
		}
	}
	value := field.Value
	scheme, body, _ := strings.Cut(value, ":")
	data := strings.EqualFold(scheme, "data")
	if !media && (!data || !isURIValue(key, field, version) && !(key == FieldKey && kind == "")) {
		return nil
	}
	if values, ok := field.Params[ParamValue]; ok && (len(values) != 1 || kind == "") {
		return errors.New("vcard: ambiguous data URI value type")
	}
	if !validAbsoluteURI(value) {
		return errors.New("vcard: invalid media URI")
	}
	if data {
		return validateDataURI(body)
	}
	return nil
}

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
			return validateBase64(decoded)
		}
		name, value, _ := strings.Cut(param, "=")
		if !mimeToken(name) || !mimeToken(value) {
			return errors.New("vcard: invalid data URI parameter")
		}
	}
	return nil
}
