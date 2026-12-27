package vcard

import (
	"bufio"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"mime/quotedprintable"
	"strings"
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

func (dec *Decoder) readLine(legacy, continuingQP bool) (string, error) {
	if dec.pending != "" {
		line := dec.pending
		dec.pending = ""
		return line, nil
	}
	l, err := dec.r.ReadString('\n')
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
			if _, field, err := parseLine(sb.String()); err == nil && strings.EqualFold(field.Params.Get("ENCODING"), "quoted-printable") {
				break
			}
		}
		if _, err := dec.r.Discard(1); err != nil {
			return sb.String(), err
		}

		folded, err := dec.r.ReadString('\n')
		if err != nil && err != io.EOF {
			return sb.String(), err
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
	var card Card
	var invalid error
	for {
		line, err := dec.readLine(card.Value(FieldVersion) == "2.1", false)
		if err == io.EOF && card != nil {
			return nil, errors.New("vcard: no END field found")
		}
		if err != nil {
			// An import may continue after a bad card, but not after a read error.
			dec.r.Reset(strings.NewReader(""))
			return nil, err
		}
		if line == "" {
			continue
		}
		if card == nil {
			if !strings.EqualFold(line, "BEGIN:VCARD") {
				return nil, errors.New("vcard: no BEGIN field found")
			}
			card = make(Card)
			continue
		}
		if strings.EqualFold(line, "BEGIN:VCARD") {
			dec.pending = line
			return nil, errors.New("vcard: no END field found")
		}
		if strings.EqualFold(line, "END:VCARD") {
			if invalid != nil {
				return nil, invalid
			}
			if dec.single {
				for {
					tail, err := dec.readLine(false, false)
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
			return card, nil
		}
		// A skipped property looks like a deletion to a synchronizing client.
		// Drain the rest of this card so the next import starts at a boundary.
		if invalid != nil {
			continue
		}
		key, field, err := parseLine(line)
		if err != nil {
			invalid = err
		} else if key == "BEGIN" || key == "END" {
			invalid = errors.New("vcard: invalid card boundary")
		} else {
			if values, ok := field.Params["ENCODING"]; ok {
				if len(values) != 1 {
					invalid = errors.New("vcard: ambiguous encoding")
					continue
				}
				if err := dec.decodeTransfer(field, card.Value(FieldVersion) == "2.1", values[0]); err != nil {
					invalid = err
					continue
				}
			}
			card[key] = append(card[key], field)
		}
	}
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
			next, err := dec.readLine(true, qp)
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
		if value == "" {
			return errors.New("vcard: missing base64 data")
		}
		// A streaming decoder may accept another block after padding.
		if _, err := base64.StdEncoding.Strict().DecodeString(value); err != nil {
			return errors.New("vcard: invalid base64 data")
		}
		field.Value = value
		return nil
	}
	if strings.HasSuffix(value, "=") {
		return errors.New("vcard: truncated quoted-printable data")
	}
	// mime/quotedprintable tolerates stray equals signs in text.
	// In a replacement a damaged field would look like an omission.
	for rest := value; ; {
		_, tail, found := strings.Cut(rest, "=")
		if !found {
			break
		}
		if len(tail) < 2 {
			return errors.New("vcard: truncated quoted-printable data")
		}
		if !strings.HasPrefix(tail, "\r\n") {
			var octet [1]byte
			if _, err := hex.Decode(octet[:], []byte(tail[:2])); err != nil {
				return errors.New("vcard: invalid quoted-printable escape")
			}
		}
		rest = tail[2:]
	}
	decoded, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(value)))
	if err != nil {
		return errors.New("vcard: invalid quoted-printable data")
	}
	// A later version's extension parameter participates in revision
	// comparison. Only a 2.1 card declares this transfer syntax.
	if legacy {
		field.Value = string(decoded)
		delete(field.Params, "ENCODING")
	}
	return nil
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
		_, _, err := parseLine(line)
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

func parseLine(l string) (key string, field *Field, err error) {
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

	field.Value = parseValue(l)
	if key == FieldOrganization {
		// Preserve component boundaries before generic text unescaping loses them.
		field.organization = &organizationValue{value: field.Value, components: parseOrganization(l)}
	}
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
			params.Add(ParamType, s[:i])
			s = s[i+1:]
		} else {
			s = s[i+1:]
			for {
				value, rest, err := parseParamValue(s)
				if err != nil {
					return nil, "", err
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
