package vcard

import (
	"bufio"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/url"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/encoding/unicode"
)

// A Decoder parses cards.
type Decoder struct {
	r       *bufio.Reader
	single  bool
	pending string
}

// SingleCardBody marks a resource replacement. A file import, in
// contrast, calls Decode repeatedly on the same stream.
type SingleCardBody struct {
	io.ReadCloser
}

// NewDecoder creates a new Decoder reading cards from an io.Reader.
func NewDecoder(r io.Reader) *Decoder {
	_, single := r.(SingleCardBody)
	return &Decoder{r: bufio.NewReader(r), single: single}
}

func (dec *Decoder) readLine(legacy, continuingQP bool, wire *strings.Builder) (string, error) {
	if dec.pending != "" {
		line := dec.pending
		dec.pending = ""
		return line, nil
	}
	l, err := dec.r.ReadString('\n')
	if wire != nil {
		wire.WriteString(l)
	}
	l = strings.TrimRight(l, "\r\n")
	if len(l) > 0 && err == io.EOF {
		return l, nil
	} else if err != nil {
		return l, err
	}

	var sb strings.Builder
	sb.WriteString(l)

	for {
		next, err := dec.r.Peek(1)
		if err == io.EOF {
			break
		} else if err != nil {
			return sb.String(), err
		}

		if ch := next[0]; ch != ' ' && ch != '\t' {
			break
		}

		// Keep the soft break for the quoted-printable reader even
		// when the next physical line starts with whitespace.
		if legacy && strings.HasSuffix(sb.String(), "=") {
			if continuingQP {
				break
			}
			if _, field, err := parseProperty(sb.String()); err == nil && strings.EqualFold(field.Params.Get("ENCODING"), "quoted-printable") {
				break
			}
		}
		if wire != nil {
			wire.WriteByte(next[0])
		}
		if _, err := dec.r.Discard(1); err != nil {
			return sb.String(), err
		}

		folded, err := dec.r.ReadString('\n')
		if err != nil && err != io.EOF {
			return sb.String(), err
		}
		if wire != nil {
			wire.WriteString(folded)
		}
		sb.WriteString(strings.TrimRight(folded, "\r\n"))
		if err == io.EOF {
			break
		}
	}

	return sb.String(), nil
}

// Decode parses a single card.
func (dec *Decoder) Decode() (Card, error) {
	// VERSION can follow the properties whose continuation rules it
	// selects. Frame one card using ordinary folds, retaining physical
	// breaks for the transfer reader. A bad card cannot consume the next.
	var wire strings.Builder
	var body *strings.Builder
	var version string
	var versions int
	for {
		line, err := dec.readLine(false, false, body)
		if err == io.EOF && body != nil {
			return nil, errors.New("vcard: no END field found")
		}
		if err != nil {
			dec.r.Reset(strings.NewReader(""))
			return nil, err
		}
		if line == "" {
			continue
		}
		if strings.EqualFold(line, "BEGIN:VCARD") {
			if body != nil {
				dec.pending = line
				return nil, errors.New("vcard: no END field found")
			}
			body = &wire
			continue
		}
		if body == nil {
			return nil, errors.New("vcard: no BEGIN field found")
		}
		if strings.EqualFold(line, "END:VCARD") {
			break
		}
		key, value, _ := strings.Cut(line, ":")
		property, _, _ := strings.Cut(key, ";")
		if _, grouped, ok := strings.Cut(property, "."); ok {
			property = grouped
		}
		if strings.EqualFold(property, FieldVersion) {
			versions++
			if key == property {
				version = value
			}
		}
	}
	if dec.single {
		for {
			tail, err := dec.readLine(false, false, nil)
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			if strings.TrimSpace(tail) != "" {
				return nil, errors.New("vcard: extra content after END")
			}
		}
	}
	// Keep all conflicting declarations for the resource identity check.
	// Never select legacy transfer rules from one of several versions.
	if versions != 1 {
		version = ""
	}
	return NewDecoder(strings.NewReader(wire.String())).decodeProperties(version)
}

func (dec *Decoder) decodeProperties(version string) (Card, error) {
	card := make(Card)
	legacy := version == "2.1"
	for {
		line, err := dec.readLine(legacy, false, nil)
		if err != nil {
			return nil, errors.New("vcard: missing card boundary")
		}
		if line == "" {
			continue
		}
		if strings.EqualFold(line, "END:VCARD") {
			return card, nil
		}
		key, field, err := parseProperty(line)
		if err != nil {
			return nil, err
		}
		if key == "BEGIN" || key == "END" {
			return nil, errors.New("vcard: invalid card boundary")
		}
		if values, ok := field.Params["ENCODING"]; ok {
			if len(values) != 1 {
				return nil, errors.New("vcard: ambiguous encoding")
			}
			if err := dec.decodeTransfer(field, legacy, values[0]); err != nil {
				return nil, err
			}
		}
		if err := decodeProperty(key, field, legacy); err != nil {
			return nil, err
		}
		if err := validateDataURI(key, field, version); err != nil {
			return nil, err
		}
		card[key] = append(card[key], field)
	}
}

// Retain original parameter evidence for VERSION validation and for
// identifying edits on readback. Transcoding changes the text only.
func decodeProperty(key string, field *Field, legacy bool) error {
	transfer := field.Params.Get("ENCODING")
	qp := legacy && strings.EqualFold(transfer, "quoted-printable")
	if qp {
		delete(field.Params, "ENCODING")
	}
	var convert func(string) (string, error)
	if names, ok := field.Params["CHARSET"]; ok {
		if len(names) != 1 {
			return errors.New("vcard: ambiguous charset")
		}
		enc, err := ianaindex.MIME.Encoding(names[0])
		if err != nil || enc == nil {
			return errors.New("vcard: unsupported charset")
		}
		if !strings.EqualFold(transfer, "b") && !strings.EqualFold(transfer, "base64") && enc != unicode.UTF8 {
			convert = enc.NewDecoder().String
			field.convertedCharset = true
		}
	}
	structured := structuredProperty(key)
	parts := []string{field.Value}
	if structured {
		parts = splitComponents(field.Value)
	}
	for i, value := range parts {
		if qp {
			var err error
			value, err = decodeQuotedPrintable(value)
			if err != nil {
				return err
			}
		}
		if convert != nil {
			var err error
			value, err = convert(value)
			// A decoder can substitute U+FFFD without reporting an error.
			if err != nil || strings.ContainsRune(value, utf8.RuneError) {
				return errors.New("vcard: invalid encoded text")
			}
		}
		if !utf8.ValidString(value) || strings.IndexByte(value, 0) >= 0 {
			return errors.New("vcard: invalid text")
		}
		if structured {
			parts[i] = componentParser.Replace(value)
		} else {
			field.Value = parseValue(value)
		}
	}
	if structured {
		field.setComponents(parts)
	}
	return nil
}

// Validate embedded binary data before applying a member's field filter.
// Keep the original URI for revision comparison. PathUnescape preserves '+'.
func validateDataURI(key string, field *Field, version string) error {
	// In v4 these media properties only admit URI values. An explicit
	// VALUE cannot turn a photo into ordinary text, even with a valid payload.
	// KEY also admits text. Older cards can contain inline binary media.
	mediaURI := key == FieldPhoto || key == FieldLogo || key == FieldSound
	if values, ok := field.Params[ParamValue]; ok && version == "4.0" && mediaURI && (len(values) != 1 || !strings.EqualFold(values[0], "uri")) {
		return errors.New("vcard: invalid media value type")
	}
	scheme, data, ok := strings.Cut(field.Value, ":")
	if !ok || !strings.EqualFold(scheme, "data") {
		return nil
	}
	if values, specified := field.Params[ParamValue]; specified && (len(values) != 1 || values[0] == "") {
		return errors.New("vcard: ambiguous data URI value type")
	}
	// Older cards also embed data URIs in media properties. A legacy
	// binary or text label cannot vouch for the integrity of that payload.
	if !mediaURI && !isURIValue(key, field, version) && !(key == FieldKey && field.Params.Get(ParamValue) == "") {
		return nil
	}
	header, payload, comma := strings.Cut(data, ",")
	if !comma {
		return errors.New("vcard: incomplete data URI")
	}
	decoded, err := url.PathUnescape(payload)
	if err != nil {
		return errors.New("vcard: invalid data URI escape")
	}
	// An independent base64 flag must occur once, after all parameters.
	for {
		_, rest, more := strings.Cut(header, ";")
		if !more {
			return nil
		}
		header = rest
		parameter, _, followed := strings.Cut(header, ";")
		if strings.EqualFold(parameter, "base64") {
			if followed || strings.ContainsAny(decoded, "\r\n") {
				return errors.New("vcard: invalid base64 URI")
			}
			return validateBase64(decoded)
		}
	}
}

func validateBase64(value string) error {
	if value == "" {
		return errors.New("vcard: missing base64 data")
	}
	// A streaming decoder may accept another block after padding.
	if _, err := base64.StdEncoding.Strict().DecodeString(value); err != nil {
		return errors.New("vcard: invalid base64 data")
	}
	return nil
}

// Only vCard 2.1 permits transfer encodings to continue without leading
// whitespace. Never consume another property (including END) as encoded data.
func (dec *Decoder) decodeTransfer(field *Field, legacy bool, encoding string) error {
	qp := strings.EqualFold(encoding, "quoted-printable")
	binary := strings.EqualFold(encoding, "base64") || strings.EqualFold(encoding, "b")
	if strings.EqualFold(encoding, "7bit") || strings.EqualFold(encoding, "8bit") {
		return nil
	}
	if !qp && !binary {
		return errors.New("vcard: unsupported transfer encoding")
	}
	var body strings.Builder
	body.WriteString(field.Value)
	if legacy {
		for binary || strings.HasSuffix(body.String(), "=") {
			next, err := dec.readLine(true, qp, nil)
			if err != nil {
				return errors.New("vcard: truncated encoded property")
			}
			if binary && strings.Contains(next, ":") || qp && startsProperty(next) {
				dec.pending = next
				break
			}
			if next == "" {
				break
			}
			if qp {
				body.WriteString("\r\n")
			}
			body.WriteString(next)
		}
	}
	value := body.String()
	if binary {
		if err := validateBase64(value); err != nil {
			return err
		}
		field.Value = value
		return nil
	}
	if strings.HasSuffix(value, "=") {
		return errors.New("vcard: truncated quoted-printable data")
	}
	// Join soft lines before locating structured separators. Keep encoded
	// octets intact until each component has been isolated.
	if legacy {
		field.Value = strings.ReplaceAll(value, "=\r\n", "")
		return nil
	}
	// Later versions retain their extension parameter and wire text.
	_, err := decodeQuotedPrintable(value)
	return err
}

// A replacement cannot silently tolerate a partial escape. Decoding one
// component at a time also preserves spaces immediately before separators.
func decodeQuotedPrintable(value string) (string, error) {
	var decoded strings.Builder
	for {
		prefix, tail, found := strings.Cut(value, "=")
		if !found {
			if decoded.Len() == 0 {
				return value, nil
			}
			decoded.WriteString(value)
			return decoded.String(), nil
		}
		if len(tail) < 2 {
			return "", errors.New("vcard: truncated quoted-printable data")
		}
		var octet [1]byte
		if _, err := hex.Decode(octet[:], []byte(tail[:2])); err != nil {
			return "", errors.New("vcard: invalid quoted-printable escape")
		}
		decoded.WriteString(prefix)
		decoded.WriteByte(octet[0])
		value = tail[2:]
	}
}

// A soft break continues free text including times and URI schemes.
// Do not consume a card delimiter, grouped/parameterized property or
// standard vCard field as the tail of an unfinished legacy value.
func startsProperty(line string) bool {
	header, _, found := strings.Cut(line, ":")
	if !found {
		return false
	}
	// Preserve recognizable properties even if their parameters are
	// malformed. Punctuation in prose alone cannot establish a group.
	name, _, _ := strings.Cut(header, ";")
	name = strings.ToUpper(name[strings.LastIndexByte(name, '.')+1:])
	if strings.HasPrefix(name, "X-") {
		return true
	}
	switch name {
	case "BEGIN", "END", "VERSION", "UID", "N", "FN", "BDAY", "PHOTO", "LOGO", "SOUND", "KEY", "TEL", "EMAIL", "NOTE", "ORG", "TITLE", "ROLE", "URL", "ADR", "LABEL", "TZ", "GEO", "MAILER", "AGENT", "REV", "PRODID", "CATEGORIES", "NICKNAME", "CLASS", "SORT-STRING", "ANNIVERSARY", "KIND", "RELATED", "IMPP", "GENDER", "LANG", "MEMBER", "SOURCE", "XML", "CLIENTPIDMAP", "FBURL", "CALADRURI", "CALURI":
		return true
	}
	if strings.ContainsAny(header, ".;") {
		_, _, err := parseProperty(line)
		return err == nil
	}
	return false
}

// Groups, property names and parameter names are non-empty tokens. A
// misspelled key must not be accepted as an unrelated extension on PUT.
func validToken(s string) bool {
	for _, c := range s {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return s != ""
}

func parseLine(l string) (string, *Field, error) {
	key, field, err := parseProperty(l)
	if err == nil {
		err = decodeProperty(key, field, false)
	}
	return key, field, err
}

func parseProperty(l string) (key string, field *Field, err error) {
	field = new(Field)
	if i := strings.IndexAny(l, ".;:"); i >= 0 && l[i] == '.' {
		if !validToken(l[:i]) {
			return "", nil, errors.New("vcard: invalid group")
		}
		field.Group, l = l[:i], l[i+1:]
	}
	key, hasParams, l, err := parseKey(l)
	if err != nil {
		return
	}

	if hasParams {
		field.Params, l, err = parseParams(l)
		if err != nil {
			return
		}
	}

	field.Value = l
	return
}

func parseKey(s string) (key string, params bool, tail string, err error) {
	i := strings.IndexAny(s, ";:")
	if i <= 0 || !validToken(s[:i]) {
		err = errors.New("vcard: invalid property key")
		return
	}
	return strings.ToUpper(s[:i]), s[i] == ';', s[i+1:], nil
}

func parseParams(s string) (Params, string, error) {
	params := make(Params)
	for {
		i := strings.IndexAny(s, "=;:")
		if i <= 0 || !validToken(s[:i]) {
			return nil, "", errors.New("vcard: malformed parameters")
		}
		key, delimiter := strings.ToUpper(s[:i]), s[i]
		if delimiter != '=' {
			// vCard 2.1 also allows bare type names, e.g. TEL;HOME;VOICE:...
			// A missing assignment on a reserved parameter is not a type.
			switch key {
			case "ENCODING", "CHARSET", ParamValue, ParamType, ParamCalendarScale, ParamLanguage, ParamAltID, ParamPID, ParamMediaType, ParamSortAs, ParamGeolocation, ParamTimezone, "X-APPLE-OMIT-YEAR":
				return nil, "", errors.New("vcard: missing parameter assignment")
			}
			params.Add(ParamType, s[:i])
			s = s[i+1:]
		} else {
			s = s[i+1:]
			for {
				value, rest, err := parseParamValue(s)
				if err != nil {
					return nil, "", err
				}
				if !utf8.ValidString(value) || strings.IndexByte(value, 0) >= 0 {
					return nil, "", errors.New("vcard: invalid parameter text")
				}
				// TYPE itself is a list. Some clients quote the entire
				// list instead of each type separately.
				if key == ParamType {
					params[key] = append(params[key], strings.Split(value, ",")...)
				} else {
					params.Add(key, value)
				}
				delimiter, s = rest[0], rest[1:]
				if delimiter != ',' {
					break
				}
			}
		}
		if delimiter == ':' {
			return params, s, nil
		}
	}
}

// Each value may be quoted separately. Keep the delimiter for the
// caller to distinguish the next value, parameter or property body.
func parseParamValue(s string) (string, string, error) {
	quoted := strings.HasPrefix(s, "\"")
	if quoted {
		s = s[1:]
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++ // escaped delimiters are part of the value
		case '"':
			if quoted && i+1 < len(s) && strings.IndexByte(",;:", s[i+1]) >= 0 {
				return parseValue(s[:i]), s[i+1:], nil
			}
			return "", "", errors.New("vcard: malformed quoted parameter")
		case ',', ';', ':':
			if !quoted {
				return parseValue(s[:i]), s[i:], nil
			}
		}
	}
	return "", "", errors.New("vcard: unterminated parameter")
}

var valueParser = strings.NewReplacer("\\\\", "\\", "\\n", "\n", "\\,", ",")

func parseValue(s string) string {
	return valueParser.Replace(s)
}
