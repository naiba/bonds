package vcard

import (
	"bufio"
	"errors"
	"io"
	"strings"
)

// A Decoder parses cards.
type Decoder struct {
	r      *bufio.Reader
	single bool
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

func (dec *Decoder) readLine() (string, error) {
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
		line, err := dec.readLine()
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
		if strings.EqualFold(line, "END:VCARD") {
			if invalid != nil {
				return nil, invalid
			}
			if dec.single {
				for {
					tail, err := dec.readLine()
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
			card[key] = append(card[key], field)
		}
	}
}

func parseLine(l string) (key string, field *Field, err error) {
	field = new(Field)
	field.Group, l = parseGroup(l)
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

func parseGroup(s string) (group, tail string) {
	i := strings.IndexAny(s, ".;:")
	if i < 0 || s[i] != '.' {
		return "", s
	}
	return s[:i], s[i+1:]
}

func parseKey(s string) (key string, params bool, tail string, err error) {
	i := strings.IndexAny(s, ";:")
	if i <= 0 {
		err = errors.New("vcard: invalid property key")
		return
	}
	return strings.ToUpper(s[:i]), s[i] == ';', s[i+1:], nil
}

func parseParams(s string) (Params, string, error) {
	params := make(Params)
	for {
		i := strings.IndexAny(s, "=;:")
		if i <= 0 {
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
