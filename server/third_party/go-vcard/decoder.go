package vcard

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

// ValueError identifies the property whose declared representation is
// invalid, without exposing the card's contents.
type ValueError struct {
	Property string
	Err      error
}

func (e *ValueError) Error() string { return e.Err.Error() }
func (e *ValueError) Unwrap() error { return e.Err }

// ReadError is a terminal input failure. Skipping a malformed card is
// safe only when the underlying stream can still be read.
type ReadError struct{ Err error }

func (e *ReadError) Error() string { return "vcard: input read failed: " + e.Err.Error() }
func (e *ReadError) Unwrap() error { return e.Err }

// A Decoder parses cards.
type Decoder struct {
	r         *bufio.Reader
	single    bool
	pending   string
	lookahead *Decoder // buffered prefix of the next card
	readErr   *ReadError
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
			if quotedPrintableProperty(sb.String()) {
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

func quotedPrintableProperty(line string) bool {
	_, field, err := parseProperty(line, "2.1")
	return err == nil && strings.EqualFold(field.Params.Get("ENCODING"), "quoted-printable")
}

// A read failure in framing or single-resource lookahead must not turn
// into a clean EOF on retry, even if the reader has no more data.
func (dec *Decoder) readInputLine(wire *strings.Builder) (string, error) {
	if dec.readErr != nil {
		return "", dec.readErr
	}
	if dec.lookahead != nil {
		line, err := dec.lookahead.readLine(false, false, wire)
		if err != io.EOF {
			return line, err
		}
		dec.lookahead = nil
	}
	line, err := dec.readLine(false, false, wire)
	if err != nil && err != io.EOF {
		dec.readErr = &ReadError{Err: err}
		return "", dec.readErr
	}
	return line, err
}

// A late VERSION alone can belong to either side of a soft break.
// Track identity properties outside continued text without interpreting
// any values or attempting a second decode after a property error.
type identityFields uint8

const (
	formattedName identityFields = 1 << iota
	structuredName
	uniqueID
)

func identityField(property string) identityFields {
	switch {
	case strings.EqualFold(property, FieldFormattedName):
		return formattedName
	case strings.EqualFold(property, FieldName):
		return structuredName
	case strings.EqualFold(property, FieldUID):
		return uniqueID
	}
	return 0
}

// Decode parses a single card. A ReadError terminates the stream.
func (dec *Decoder) Decode() (Card, error) {
	return dec.decode(false)
}

// DecodeImport tolerates legacy derived references only in file imports.
// Device replacements and subscription responses must remain complete.
func (dec *Decoder) DecodeImport() (Card, error) {
	return dec.decode(true)
}

func (dec *Decoder) decode(fileImport bool) (Card, error) {
	// VERSION can follow the properties whose continuation rules it
	// selects. Frame one card using ordinary folds, retaining physical
	// breaks for the transfer reader. A bad card cannot consume the next.
	var wire strings.Builder
	var body *strings.Builder
	var version string
	var versions int
	var softBreak bool
	var before, after identityFields
	var firstProperty int
	var versionAfterBegin, versionFirst bool
	possibleBegin, possibleEnd := -1, -1
	for {
		offset := wire.Len()
		line, err := dec.readInputLine(body)
		// An END after a soft break is text if there are still properties
		// or another END in this card. Never take the next card with it.
		if possibleEnd >= 0 {
			if err == io.EOF {
				break
			}
			if err == nil && strings.EqualFold(line, "BEGIN:VCARD") {
				dec.pending = line
				break
			}
			if line != "" {
				possibleEnd = -1
			}
		}
		if err == io.EOF && body != nil {
			return nil, errors.New("vcard: no END field found")
		}
		if err != nil {
			return nil, err
		}
		if line == "" {
			softBreak = false
			continue
		}
		if softBreak && (versions == 0 || versions == 1 && version == "2.1") {
			// A marker can be a whole line of quoted-printable text.
			// Wait for version evidence before splitting an unfinished
			// card from its neighbour, including a late VERSION.
			switch {
			case strings.EqualFold(line, "BEGIN:VCARD"):
				possibleBegin = offset
				firstProperty = wire.Len()
				before, after = before|after, 0
				versionAfterBegin, versionFirst = false, false
				softBreak = false
				continue
			case strings.EqualFold(line, "END:VCARD"):
				possibleEnd = wire.Len()
				softBreak = false
				continue
			}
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
		// VERSION-looking text after a soft break is payload. Decide
		// this before decoding: retrying with another version after a
		// bad TEL or BDAY would hide the error from the batch importer.
		if softBreak {
			softBreak = strings.HasSuffix(line, "=")
			continue
		}
		softBreak = (versions == 0 || version == "2.1") && strings.HasSuffix(line, "=") && quotedPrintableProperty(line)
		key, value, _ := strings.Cut(line, ":")
		property, _, _ := strings.Cut(key, ";")
		if _, grouped, ok := strings.Cut(property, "."); ok {
			property = grouped
		}
		after |= identityField(property)
		if strings.EqualFold(property, FieldVersion) {
			versions++
			if key == property {
				version = value
			}
			versionAfterBegin = possibleBegin >= 0
			versionFirst = offset == firstProperty
		}
		if versionAfterBegin {
			// With no VERSION on the damaged card, a second name or
			// UID can be the first evidence of another person. N and FN
			// may complement each other on one late-version card. Treat
			// a new name block headed by BEGIN + VERSION separately.
			const names = formattedName | structuredName
			newName := versionFirst && before&names != 0 && after&names != 0
			if versions != 1 || version != "2.1" || before&after != 0 || newName {
				dec.lookahead = NewDecoder(strings.NewReader(wire.String()[possibleBegin:]))
				return nil, errors.New("vcard: no END field found")
			}
		}
	}
	if dec.single {
		for {
			tail, err := dec.readInputLine(nil)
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
	if versions != 1 {
		version = ""
	}
	frame := wire.String()
	if possibleEnd >= 0 {
		frame = frame[:possibleEnd]
	}
	return NewDecoder(strings.NewReader(frame)).decodeProperties(version, fileImport)
}

func (dec *Decoder) decodeProperties(version string, fileImport bool) (Card, error) {
	var references map[string]bool
	var referenceError error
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
			// Sorted exports put IMPP and URL before X-SOCIALPROFILE.
			// Defer only redundant references, checking all later fields
			// (especially TEL and BDAY) before accepting the card.
			for _, profile := range card["X-SOCIALPROFILE"] {
				delete(references, profile.Value)
			}
			if len(references) != 0 {
				return nil, referenceError
			}
			return card, nil
		}
		key, field, err := parseProperty(line, version)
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
			if err := dec.decodeTransfer(key, field, legacy, values[0]); err != nil {
				return nil, err
			}
		}
		if err := decodeProperty(key, field, version); err != nil {
			if fileImport && version == "4.0" && (key == FieldIMPP || key == FieldURL) && field.Group == "" &&
				len(field.Params[ParamValue]) == 0 && len(field.Params["ENCODING"]) == 0 && len(field.Params["CHARSET"]) == 0 &&
				utf8.ValidString(field.Value) && ValidateURI(field.Value) != nil {
				if references == nil {
					references = make(map[string]bool)
					referenceError = err
				}
				references[parseValue(field.Value)] = true
				continue
			}
			return nil, err
		}
		card[key] = append(card[key], field)
	}
}

// Retain original parameter evidence for VERSION validation and for
// identifying edits on readback. Transcoding changes the text only.
func decodeProperty(key string, field *Field, version string) error {
	transfer := field.Params.Get("ENCODING")
	qp := version == "2.1" && strings.EqualFold(transfer, "quoted-printable")
	var charset encoding.Encoding
	if names, ok := field.Params["CHARSET"]; ok {
		if len(names) != 1 {
			return errors.New("vcard: ambiguous charset")
		}
		enc, err := ianaindex.MIME.Encoding(names[0])
		if err != nil || enc == nil {
			return errors.New("vcard: unsupported charset")
		}
		if !strings.EqualFold(transfer, "b") && !strings.EqualFold(transfer, "base64") && enc != unicode.UTF8 {
			charset = enc
			field.convertedCharset = true
		}
	}
	structured := structuredProperty(key)
	text := field.Value
	var separators []int
	if charset != nil || qp {
		var err error
		text, separators, err = decodeText(text, qp, structured, charset)
		if err != nil {
			return &ValueError{Property: key, Err: err}
		}
	}
	if !utf8.ValidString(text) || strings.IndexByte(text, 0) >= 0 {
		return &ValueError{Property: key, Err: errors.New("vcard: invalid text")}
	}
	field.Value = text
	if err := validateRepresentation(key, field, version); err != nil {
		return &ValueError{Property: key, Err: err}
	}
	if structured {
		if charset == nil && !qp {
			separators = componentSeparators(text)
		}
		parts, lists := parseComponents(text, separators, key != FieldOrganization)
		field.storeComponents(parts, lists)
	} else if !legacyContentID(key, field, version) {
		field.Value = parseValue(text)
	}
	if qp {
		delete(field.Params, "ENCODING")
	}
	return nil
}

// Decode complete characters before testing for separators. In UTF-16LE
// the decoder still needs another byte after a literal 0x3B, while in
// Shift_JIS a trailing 0x5C need not represent an escape.
func decodeText(wire string, qp, structured bool, charset encoding.Encoding) (string, []int, error) {
	var quoted map[int]bool
	if qp {
		if structured {
			quoted = make(map[int]bool)
		}
		var err error
		wire, err = decodeQuotedPrintable(wire, quoted)
		if err != nil {
			return "", nil, err
		}
	}
	text := wire
	if charset != nil {
		var err error
		text, err = charset.NewDecoder().String(wire)
		if err != nil || !validReplacements(charset, wire, text) {
			return "", nil, errors.New("vcard: invalid encoded text")
		}
	}
	if !structured {
		return text, nil, nil
	}
	separators := componentSeparators(text)
	if len(quoted) == 0 || len(separators) == 0 {
		return text, separators, nil
	}

	// =3B and =2C denote data. Only when it occurs do we need to map decoded
	// separators back to source octets. Limit output to each prefix and
	// then the single delimiter, keeping decoder state across components.
	var decoder *encoding.Decoder
	var src, dst []byte
	if charset != nil {
		decoder = charset.NewDecoder()
		src, dst = []byte(wire), make([]byte, len(text))
	}
	in, out := 0, 0
	literal := separators[:0]
	for _, pos := range separators {
		start, end := pos, pos+1
		if decoder != nil {
			prefix := pos - out
			n, consumed, err := decoder.Transform(dst[out:pos], src[in:], true)
			if n != prefix || err != transform.ErrShortDst {
				return "", nil, errors.New("vcard: invalid encoded prefix")
			}
			start = in + consumed
			n, consumed, err = decoder.Transform(dst[pos:pos+1], src[start:], true)
			if n != 1 || (err != nil && err != transform.ErrShortDst) {
				return "", nil, errors.New("vcard: invalid encoded separator")
			}
			end = start + consumed
			in, out = end, pos+1
		}
		for i := start; i < end; i++ {
			if wire[i] == text[pos] && !quoted[i] {
				literal = append(literal, pos)
				break
			}
		}
	}
	return text, literal, nil
}

// x/text also emits U+FFFD for damaged input. Check only the source
// characters at those positions. Re-encoding the entire field would reject
// valid alternative spellings such as GB18030's single-byte euro sign.
func validReplacements(charset encoding.Encoding, wire, text string) bool {
	if !strings.ContainsRune(text, utf8.RuneError) {
		return true
	}
	// A generic UTF-16 encoder always writes a big-endian BOM. Match
	// the byte order actually selected by the decoder instead.
	if charset == unicode.UTF16(unicode.BigEndian, unicode.UseBOM) {
		if strings.HasPrefix(wire, "\xff\xfe") {
			charset = unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM)
			wire = wire[2:]
		} else {
			charset = unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM)
			wire = strings.TrimPrefix(wire, "\xfe\xff")
		}
	}
	const replacement = "\uFFFD"
	marker, err := charset.NewEncoder().String(replacement)
	if err != nil {
		return false
	}
	decoder := charset.NewDecoder()
	src, dst := []byte(wire), make([]byte, len(text))
	for {
		i := strings.Index(text, replacement)
		if i < 0 {
			return true
		}
		// Bound the output to the prefix to locate the next source
		// character, even when the same bytes occur across a boundary.
		n, consumed, err := decoder.Transform(dst[:i], src, true)
		if n != i || err != transform.ErrShortDst || !bytes.HasPrefix(src[consumed:], []byte(marker)) {
			return false
		}
		text = text[i+len(replacement):]
		src = src[consumed+len(marker):]
	}
}

func decodeBase64(value string) ([]byte, error) {
	if value == "" {
		return nil, errors.New("vcard: missing base64 data")
	}
	// A streaming decoder may accept another block after padding.
	decoded, err := base64.StdEncoding.Strict().DecodeString(value)
	if err != nil {
		return nil, errors.New("vcard: invalid base64 data")
	}
	return decoded, nil
}

// A transfer declaration on contact text must never become the stored
// value. Media and extensions can carry binary data. TEL and BDAY have
// their own representation and import error policies.
func contactTextProperty(key string) bool {
	switch key {
	case FieldFormattedName, FieldName, FieldNickname, FieldAddress, FieldEmail,
		FieldTitle, FieldRole, FieldOrganization, FieldCategories, FieldNote, FieldUID:
		return true
	}
	return false
}

// Only vCard 2.1 permits transfer encodings to continue without leading
// whitespace. A colon delimits base64, but is valid quoted-printable text.
func (dec *Decoder) decodeTransfer(key string, field *Field, legacy bool, encoding string) error {
	qp := strings.EqualFold(encoding, "quoted-printable")
	binary := strings.EqualFold(encoding, "base64") || strings.EqualFold(encoding, "b")
	if strings.EqualFold(encoding, "7bit") || strings.EqualFold(encoding, "8bit") {
		return nil
	}
	if !qp && !binary {
		return errors.New("vcard: unsupported transfer encoding")
	}
	// Keep unsupported declarations distinct from corrupt payloads.
	// A file importer needs the property even when transfer decoding fails
	// before representation validation.
	kind := field.Params.Get(ParamValue)
	if contactTextProperty(key) && (!legacy || kind != "" && !strings.EqualFold(kind, "text")) {
		return &ValueError{Property: key, Err: errors.New("vcard: unsupported text transfer encoding")}
	}
	if err := dec.decodePayload(key, field, legacy, binary); err != nil {
		return &ValueError{Property: key, Err: err}
	}
	return nil
}

func (dec *Decoder) decodePayload(key string, field *Field, legacy, binary bool) error {
	qp := !binary
	var body strings.Builder
	body.WriteString(field.Value)
	if legacy {
		for binary || strings.HasSuffix(body.String(), "=") {
			next, err := dec.readLine(true, qp, nil)
			if err != nil {
				return errors.New("vcard: truncated encoded property")
			}
			if binary && strings.Contains(next, ":") || qp && dec.endsSoftBreak(next) {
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
		decoded, err := decodeBase64(value)
		if err != nil {
			return err
		}
		if contactTextProperty(key) {
			// Consume the transfer before charset conversion and component
			// parsing. Only binary properties keep the Base64 wire form.
			value = string(decoded)
			delete(field.Params, "ENCODING")
		}
		field.Value = value
		return nil
	}
	if strings.HasSuffix(value, "=") {
		return errors.New("vcard: truncated quoted-printable data")
	}
	// Preserve transfer escapes until decodeText can record their origin.
	if legacy {
		field.Value = strings.ReplaceAll(value, "=\r\n", "")
		return nil
	}
	// Later versions retain their extension parameter and wire text.
	_, err := decodeQuotedPrintable(value, nil)
	return err
}

// Record escaped delimiters at their byte offsets before transcoding.
func decodeQuotedPrintable(value string, quoted map[int]bool) (string, error) {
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
		if quoted != nil && (octet[0] == ';' || octet[0] == ',') {
			quoted[decoded.Len()] = true
		}
		decoded.WriteByte(octet[0])
		value = tail[2:]
	}
}

// A soft break owns the following text, even "TEL:123". Preserve the
// existing protection against silently swallowing a complete birthday
// (including grouped BDAY) when a legacy exporter truncates a note.
func (dec *Decoder) endsSoftBreak(line string) bool {
	if strings.EqualFold(line, "END:VCARD") {
		// Only the final line of the framed payload closes the card.
		_, err := dec.r.Peek(1)
		return err == io.EOF
	}
	if strings.HasSuffix(line, "=") || !strings.Contains(line, ":") {
		return false
	}
	key, field, err := parseProperty(line, "2.1")
	if err != nil || key != FieldBirthday {
		return false
	}
	// A date prefix followed by "Tomorrow" is still note text. Only
	// reserve a date-time when the entire suffix is a valid clock and zone.
	date := field.Value
	if i := strings.IndexAny(date, "Tt"); i >= 0 {
		if !birthdayTime.MatchString(date[i+1:]) {
			return false
		}
		date = date[:i]
	}
	layout := "20060102"
	if strings.HasPrefix(date, "--") {
		date = "2000" + date[2:] // Use a leap year for month-day values.
		if len(date) == len("200601-02") {
			layout = "200601-02"
		}
	} else if len(date) == len(time.DateOnly) {
		layout = time.DateOnly
	}
	_, err = time.Parse(layout, date)
	return err == nil
}

// Keep basic and extended times distinct, with optional seconds and zone.
const (
	birthdayHour   = `(?:[01][0-9]|2[0-3])`
	birthdayMinute = `[0-5][0-9]`
	birthdaySecond = `(?:[0-5][0-9]|60)(?:[.,][0-9]+)?`
)

var birthdayTime = regexp.MustCompile(`^` + birthdayHour +
	`(?:` + birthdayMinute + `(?:` + birthdaySecond + `)?|:` + birthdayMinute + `(?::` + birthdaySecond + `)?)?` +
	`(?:[Zz]|[+-]` + birthdayHour + `(?::?` + birthdayMinute + `)?)?$`)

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
	key, field, err := parseProperty(l, "")
	if err == nil {
		err = decodeProperty(key, field, "")
	}
	return key, field, err
}

func parseProperty(l, version string) (key string, field *Field, err error) {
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
		field.Params, l, err = parseParams(l, version)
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

func parseParams(s, version string) (Params, string, error) {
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
			// Classify shorthand here so framing and transfer decoding
			// see the same declaration, including duplicate encodings.
			param := ParamType
			switch key {
			case "QUOTED-PRINTABLE", "BASE64", "B", "7BIT", "8BIT":
				if version == "2.1" {
					param = "ENCODING"
				}
			case "ENCODING", "CHARSET", ParamValue, ParamType, ParamCalendarScale, ParamLanguage, ParamAltID, ParamPID, ParamMediaType, ParamSortAs, ParamGeolocation, ParamTimezone, "X-APPLE-OMIT-YEAR":
				return nil, "", errors.New("vcard: missing parameter assignment")
			}
			params.Add(param, s[:i])
			s = s[i+1:]
		} else {
			s = s[i+1:]
			var err error
			params[key], s, err = parseParamValues(s, key == ParamType, version == "4.0", params[key])
			if err != nil {
				return nil, "", err
			}
			delimiter, s = s[0], s[1:]
		}
		if delimiter == ':' {
			return params, s, nil
		}
	}
}

// Some devices quote a whole TYPE list. Split it while escapes are
// still visible: "cell,home" is a list, "desk\,pref" is a single label.
// Other quoted parameters (including URIs) keep their commas.
func parseParamValues(s string, typeList, v4 bool, values []string) ([]string, string, error) {
	var value strings.Builder
	quoted := false
	start := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '"' && start {
			quoted = true
			start = false
			continue
		}
		start = false
		if c == '"' {
			if !quoted || i+1 == len(s) || strings.IndexByte(",;:", s[i+1]) < 0 {
				return nil, "", errors.New("vcard: malformed quoted parameter")
			}
			quoted = false
			continue
		}
		if c == ',' && (!quoted || typeList) || !quoted && (c == ';' || c == ':') {
			if !utf8.ValidString(value.String()) {
				return nil, "", errors.New("vcard: invalid parameter text")
			}
			element := value.String()
			// Unescape only after finding the boundaries. A decoded quote or
			// newline cannot start a new parameter or content line.
			if v4 {
				element = caretParser.Replace(element)
			}
			values = append(values, element)
			if c != ',' {
				return values, s[i:], nil
			}
			value.Reset()
			start = !quoted
			continue
		}
		if c == '\\' && v4 {
			// Older exporters escaped unquoted commas and quotes. Never
			// consume a closing quote, a quoted next element, or a second
			// literal backslash. TYPE also has legacy single-label commas.
			if i+1 < len(s) {
				next := s[i+1]
				oldComma := next == ',' && (typeList || !quoted && i > 0 && s[i-1] != '\\' && i+2 < len(s) && s[i+2] != '"')
				if oldComma || !quoted && next == '"' {
					i++
					c = next
				}
			}
		} else if c == '\\' {
			i++
			if i == len(s) {
				break
			}
			c = s[i]
			switch c {
			case 'n':
				value.WriteByte('\n')
				continue
			case '\\', '"', ',':
			default:
				// Preserve unknown escapes used by legacy clients.
				value.WriteByte('\\')
			}
		}
		if c < 0x20 && c != '\t' || c == 0x7f {
			return nil, "", errors.New("vcard: invalid parameter text")
		}
		value.WriteByte(c)
	}
	return nil, "", errors.New("vcard: unterminated parameter")
}

// RFC 6868 requires a single pass. In particular, ^^n means literal ^n.
var caretParser = strings.NewReplacer("^^", "^", "^'", `"`, "^n", "\n")

// Use one pass so an escaped backslash followed by N stays literal.
func textParser(extra ...string) *strings.Replacer {
	escapes := []string{"\r\n", "\n", "\r", "\n", "\\\\", "\\", "\\n", "\n", "\\N", "\n", "\\,", ","}
	return strings.NewReplacer(append(escapes, extra...)...)
}

var valueParser = textParser()

func parseValue(s string) string {
	return valueParser.Replace(s)
}
