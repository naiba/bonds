package vcard

import (
	"encoding/base64"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// RFC
var testCardString = `BEGIN:VCARD
VERSION:4.0
UID:urn:uuid:4fbe8971-0bc3-424c-9c26-36c3e1eff6b1
FN;PID=1.1:J. Doe
N:Doe;J.;;;
EMAIL;PID=1.1:jdoe@example.com
CLIENTPIDMAP:1;urn:uuid:53e374d9-337e-4727-8803-a1e9c14e0556
END:VCARD`

var testCardHandmadeString = `BEGIN:VCARD
VERSION:4.0
N:Bloggs;Joe;;;
FN:Joe Bloggs
EMAIL;TYPE=home;PREF=1:me@joebloggs.com
TEL;TYPE="cell,home";PREF=1:tel:+44 20 1234 5678
ADR;TYPE=home;PREF=1:;;1 Trafalgar Square;London;;WC2N;United Kingdom
URL;TYPE=home;PREF=1:http://joebloggs.com
IMPP;TYPE=home;PREF=1:skype:joe.bloggs
X-SOCIALPROFILE;TYPE=home;PREF=1:twitter:https://twitter.com/joebloggs
END:VCARD`

// Google Contacts (15 November 2012)
var testCardGoogleString = `BEGIN:VCARD
VERSION:3.0
N:Bloggs;Joe;;;
FN:Joe Bloggs
EMAIL;TYPE=INTERNET;TYPE=HOME:me@joebloggs.com
TEL;TYPE=CELL:+44 20 1234 5678
ADR;TYPE=HOME:;;1 Trafalgar Square;London;;WC2N;United Kingdom
item1.URL:http\://joebloggs.com
item1.X-ABLabel:_$!<HomePage>!$_
X-SKYPE:joe.bloggs
item2.URL:http\://twitter.com/test
item2.X-ABLabel:Twitter
END:VCARD`

// Apple Contacts (version 7.1)
var testCardAppleString = `BEGIN:VCARD
VERSION:3.0
N:Bloggs;Joe;;;
FN:Joe Bloggs
EMAIL;type=INTERNET;type=HOME;type=pref:me@joebloggs.com
TEL;type=CELL;type=VOICE;type=pref:+44 20 1234 5678
ADR;type=HOME;type=pref:;;1 Trafalgar Square;London;;WC2N;United Kingdom
item1.URL;type=pref:http://joebloggs.com
item1.X-ABLabel:_$!<HomePage>!$_
IMPP;X-SERVICE-TYPE=Skype;type=HOME;type=pref:skype:joe.bloggs
X-SOCIALPROFILE;type=twitter:https://twitter.com/joebloggs
END:VCARD`

var testCardLineFoldingString = `BEGIN:VCARD
VERSION:4.0

NOTE:This is a long description
  that exists o
 n a long line.

END:VCARD
`

var testCardLineFolding = Card{
	"VERSION": {{Value: "4.0"}},
	"NOTE":    {{Value: "This is a long description that exists on a long line."}},
}

var decoderTests = []struct {
	s    string
	card Card
}{
	{testCardString, testCard},
	{testCardHandmadeString, testCardHandmade},
	{testCardGoogleString, testCardGoogle},
	{testCardAppleString, testCardApple},
	{testCardLineFoldingString, testCardLineFolding},
}

func TestDecoder(t *testing.T) {
	for _, test := range decoderTests {
		r := strings.NewReader(test.s)
		dec := NewDecoder(r)
		card, err := dec.Decode()
		if err != nil {
			t.Fatal("Expected no error when decoding card, got:", err)
		}
		if !reflect.DeepEqual(card, test.card) {
			t.Errorf("Invalid parsed card: expected \n%+v\n but got \n%+v", test.card, card)
			for k, fields := range test.card {
				t.Log(k, reflect.DeepEqual(fields, card[k]), fields[0], card[k][0])
			}
		}
	}
}

const testInvalidBegin = `BEGIN:INVALID
END:VCARD`

const testInvalidEnd = `BEGIN:VCARD
END:INVALID`

const testInvalidNoBegin = `VERSION:4.0
END:VCARD`

const testInvalidNoEnd = `BEGIN:VCARD
VERSION:4.0`

var decoderInvalidTests = []string{
	testInvalidBegin,
	testInvalidEnd,
	testInvalidNoBegin,
	testInvalidNoEnd,
}

func TestDecoder_invalid(t *testing.T) {
	for _, test := range decoderInvalidTests {
		r := strings.NewReader(test)
		dec := NewDecoder(r)
		if _, err := dec.Decode(); err == nil {
			t.Fatalf("Expected error when decoding invalid card:\n%v", test)
		}
	}
}

// A single logical line may be split into an unbounded number of folded
// continuation lines. Accumulating them must not take time quadratic in the
// input size, otherwise a modestly sized card can pin a CPU for a long time.
func TestDecoder_manyFoldedLines(t *testing.T) {
	const n = 500000
	var b strings.Builder
	b.WriteString("BEGIN:VCARD\nNOTE:")
	for i := 0; i < n; i++ {
		b.WriteString("\n a")
	}
	b.WriteString("\nEND:VCARD\n")

	done := make(chan struct{})
	var card Card
	var err error
	go func() {
		dec := NewDecoder(strings.NewReader(b.String()))
		card, err = dec.Decode()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("decoding a heavily folded card did not finish in time")
	}

	if err != nil {
		t.Fatal("Expected no error when decoding folded card, got:", err)
	}
	if got := card.Value("NOTE"); len(got) != n {
		t.Errorf("unexpected folded NOTE length: got %d, want %d", len(got), n)
	}
}

func TestParseLine_escaped(t *testing.T) {
	l := "NOTE:Mythical Manager\\nHyjinx Software Division\\nBabsCo\\, Inc.\\n"
	expectedKey := "NOTE"
	expectedValue := "Mythical Manager\nHyjinx Software Division\nBabsCo, Inc.\n"

	if key, field, err := parseLine(l); err != nil {
		t.Fatal("Expected no error while parsing line, got:", err)
	} else if key != expectedKey || field.Value != expectedValue {
		t.Errorf("parseLine(%q): expected (%q, %q), got (%q, %q)", l, expectedKey, expectedValue, key, field.Value)
	}
}

func TestLegacyTransferBoundaries(t *testing.T) {
	for _, note := range []string{"Back=20=\r\ngarden", "Back=\r\n garden", "Back=20ga=\r\nr=\r\nden"} {
		data := "BEGIN:VCARD\r\nVERSION:2.1\r\nNOTE;ENCODING=QUOTED-PRINTABLE:" + note + "\r\nPHOTO;GIF;ENCODING=BASE64:\r\nQUJD\r\nREVG\r\nitem1.BDAY:19920411\r\nTEL;HOME:123\r\nEND:VCARD\r\n"
		c, err := NewDecoder(strings.NewReader(data)).Decode()
		if err != nil || c.Value("NOTE") != "Back garden" || c.Value("PHOTO") != "QUJDREVG" || c.Value("BDAY") != "19920411" || c.Value("TEL") != "123" {
			t.Fatalf("%q: %+v %v", note, c, err)
		}
	}
	for _, bad := range []string{"NOTE;ENCODING=QUOTED-PRINTABLE:End=", "PHOTO;ENCODING=BASE64:QUJ", ".BDAY:19920411", "BDAY;X FOO=1:19920411"} {
		d := NewDecoder(strings.NewReader("BEGIN:VCARD\r\nVERSION:2.1\r\n" + bad + "\r\nBEGIN:VCARD\r\nVERSION:4.0\r\nFN:Next\r\nEND:VCARD\r\n"))
		if _, err := d.Decode(); err == nil {
			t.Fatal("accepted unfinished card")
		}
		if c, err := d.Decode(); err != nil || c.Value("FN") != "Next" {
			t.Fatal("lost following card", err)
		}
	}
}

func TestQuotedPrintableNoteWithPunctuation(t *testing.T) {
	for _, text := range []string{"Dr. Rivera at 11:30", "Continue; meet at 11:30", "ftp://files.example.org/map"} {
		data := "BEGIN:VCARD\r\nVERSION:2.1\r\nNOTE;ENCODING=QUOTED-PRINTABLE:Visit=20=\r\n" + text + "\r\nitem1.BDAY:19920411\r\nEND:VCARD\r\n"
		card, err := NewDecoder(strings.NewReader(data)).Decode()
		if err != nil || card.Value("NOTE") != "Visit "+text || card.Value("BDAY") != "19920411" {
			t.Errorf("%q: %v %v", text, card, err)
		}
	}
}

func TestLegacyVersionOrderAndCharset(t *testing.T) {
	const version = "VERSION:2.1\r\n"
	const fields = "N;CHARSET=ISO-8859-1;ENCODING=QUOTED-PRINTABLE:;Andr=E9;;;\r\nORG;CHARSET=UTF-8;ENCODING=QUOTED-PRINTABLE:Caf=C3=A9;Lab\r\nPHOTO;GIF;ENCODING=BASE64:\r\nQUJD\r\nREVG\r\n\r\nitem3.BDAY:19920411\r\nTEL;HOME;VOICE:555\r\n"
	for _, body := range []string{fields + version, version + fields, fields + "VER\r\n SION:2.1\r\n"} {
		card, err := NewDecoder(strings.NewReader("BEGIN:VCARD\r\n" + body + "END:VCARD\r\n")).Decode()
		if err != nil {
			t.Fatal(err)
		}
		data, err := base64.StdEncoding.DecodeString(card.Value("PHOTO"))
		t.Logf("photo=%q name=%q birthday=%q", data, card.Value("N"), card.Value("BDAY"))
		if err != nil || string(data) != "ABCDEF" || card.Value("N") != ";André;;;" || card.Value("BDAY") != "19920411" || !reflect.DeepEqual(card.Get("ORG").Organization(), []string{"Café", "Lab"}) || !card.Get("TEL").Params.HasType("voice") {
			t.Error("incorrect legacy fields")
		}
	}
}

func TestCardTransferIntegrity(t *testing.T) {
	for _, field := range []string{
		"BDAY;ENCODING:20240815", "item1.BDAY;cAlScAlE;VALUE=date:20240815", "PHOTO;ENCODING:QUJ", "FN;CHARSET:Name",
		"PHOTO:data:image/jpeg;base64,QUJ=REU=", "item1.PHOTO;VALUE=uri:DaTa:image/png;BaSe64,+/8\r\n %3DAA%3D%3D", "LOGO:data:image/jpeg;base64,%%%", "KEY:data:;base64,QUJ",
		"FN;CHARSET=UTF-8;CHARSET=ASCII:A", "NOTE;CHARSET=unknown:Text", "FN;CHARSET=UTF-8;ENCODING=QUOTED-PRINTABLE:A=C3", "ADR;ENCODING=QUOTED-PRINTABLE:;;A=00B;;;;",
	} {
		d := NewDecoder(strings.NewReader("BEGIN:VCARD\r\nVERSION:2.1\r\n" + field + "\r\nEND:VCARD\r\nBEGIN:VCARD\r\nVERSION:4.0\r\nFN:Other\r\nEND:VCARD\r\n"))
		if _, err := d.Decode(); err == nil {
			t.Errorf("accepted broken field %q", field)
		}
		if next, err := d.Decode(); err != nil || next.Value("FN") != "Other" {
			t.Error("lost following contact", err)
		}
	}
	for _, field := range []string{"PHOTO:data:image/png;base64,+/8AAA==", "PHOTO:data:image/png;name=base64,info", "NOTE:data:image/jpeg;base64,QUJ=REU=", "PHOTO:https://example.org/picture", "X-NOTE;CHARSET=UTF-8;ENCODING=QUOTED-PRINTABLE:hello=20world"} {
		c, err := NewDecoder(strings.NewReader("BEGIN:VCARD\r\nVERSION:4.0\r\n" + field + "\r\nEND:VCARD\r\n")).Decode()
		if err != nil || strings.HasPrefix(field, "X-NOTE") && c.Value("X-NOTE") != "hello=20world" {
			t.Errorf("changed %q: %v", field, err)
		}
	}
}

func TestMediaValueTypes(t *testing.T) {
	for _, tc := range []struct {
		version, property string
		valid             bool
	}{
		{"4.0", "item9.PHOTO;VALUE=\"TeXt\":DaTa:image/png;base64,+/8%3D", false},
		{"4.0", "LOGO;VALUE=binary:data:image/png;base64,QUJ=REU=", false},
		{"4.0", "SOUND;VALUE=text:data:audio/basic;base64,QUJ=REU=", false},
		{"4.0", "PHOTO;VALUE=uri;VALUE=uri:data:image/png;base64,+/8%3D", false},
		{"4.0", "KEY;VALUE=text:data:text/plain;base64,QUJ=REU=", true},
		{"4.0", "PHOTO;VALUE=uri:data:image/png;base64,+/8%3D", true},
		{"3.0", "PHOTO;VALUE=binary;ENCODING=b:QUJDREU=", true},
		{"3.0", "PHOTO;VALUE=binary:data:image/png;base64,QUJ=REU=", false},
		{"3.0", "PHOTO;VALUE=text:data:image/png;base64,QUJ=REU=", false},
		{"2.1", "PHOTO;GIF;ENCODING=BASE64:QUJDREU=", true},
	} {
		_, err := NewDecoder(strings.NewReader("BEGIN:VCARD\r\nVERSION:" + tc.version + "\r\n" + tc.property + "\r\nEND:VCARD\r\n")).Decode()
		if (err == nil) != tc.valid {
			t.Errorf("%s %q valid=%v err=%v", tc.version, tc.property, tc.valid, err)
		}
	}
}

func TestParameterFromStandardCard(t *testing.T) {
	for _, tc := range []struct {
		version, wire string
		want          []string
	}{
		{"4.0", `"Beijing, China"`, []string{"Beijing, China"}},
		{"4.0", `"a,b","c;d","e:f",plain`, []string{"a,b", "c;d", "e:f", "plain"}},
		{"4.0", `^^n,^',^n,^x,end^`, []string{"^n", "\"", "\n", "^x", "end^"}},
		{"4.0", "\"north^\r\n 'wing^'^^^n\"", []string{"north\"wing\"^\n"}},
		{"4.0", `"a\","b\,c",\n,\\,end\`, []string{`a\`, `b\,c`, `\n`, `\\`, `end\`}},
		{"3.0", `"a\,b",^^,^',^n`, []string{"a,b", "^^", "^'", "^n"}},
		{"2.1", `"a\,b",^^,^',^n`, []string{"a,b", "^^", "^'", "^n"}},
	} {
		t.Run(tc.version+"/"+tc.wire, func(t *testing.T) {
			raw := "BEGIN:VCARD\r\nVERSION:" + tc.version + "\r\nBDAY;X-SOURCE=" + tc.wire + ":19920411\r\nEND:VCARD\r\n"
			card, err := NewDecoder(strings.NewReader(raw)).Decode()
			if err != nil {
				t.Fatal(err)
			}
			if got := card.Get("BDAY"); got.Value != "19920411" || !reflect.DeepEqual(got.Params["X-SOURCE"], tc.want) {
				t.Fatalf("want %q, got %#v", tc.want, got)
			}
		})
	}
}

func TestDeclaredCharsetReplacement(t *testing.T) {
	for _, tc := range []struct {
		charset, octets, want string
	}{
		{"UTF-8", "=EF=BF=BD", "\uFFFD"},
		{"UTF-16LE", "=41=00=FD=FF=42=00", "A\uFFFDB"},
		{"UTF-16BE", "=FF=FD=D8=3D=DE=00=FF=FD", "\uFFFD😀\uFFFD"},
		{"UTF-16", "=FF=FE=FD=FF=FD=FF", "\uFFFD\uFFFD"},
		{"UTF-16", "=FE=FF=FF=FD", "\uFFFD"},
		{"UTF-16", "=FF=FD", "\uFFFD"},
		{"GB18030", "=84=31=A4=37", "\uFFFD"},
		{"GB18030", "=80=84=31=A4=37", "€\uFFFD"},
		{"GB18030", "=84=31=A4=37=81", ""},
		{"UTF-16LE", "=FD=FF=00=D8", ""},
		{"UTF-16LE", "=FD=FF=00=DC=FD=FF", ""},
		{"UTF-16LE", "=00=FD=FF", ""},
		{"UTF-16BE", "=FF=FD=FF", ""},
		{"UTF-8", "=EF=BF=BD=EF", ""},
		{"US-ASCII", "=FF", ""},
		{"Shift_JIS", "=82", ""},
		{"windows-1252", "=81", ""},
	} {
		t.Run(tc.charset+"/"+tc.octets, func(t *testing.T) {
			raw := "BEGIN:VCARD\r\nVERSION:2.1\r\nFN;CHARSET=" + tc.charset + ";ENCODING=QUOTED-PRINTABLE:" + tc.octets + "\r\nEND:VCARD\r\n"
			card, err := NewDecoder(strings.NewReader(raw)).Decode()
			if tc.want == "" {
				if err == nil {
					t.Fatal("accepted invalid bytes", card.Value("FN"))
				}
			} else if err != nil || card.Value("FN") != tc.want {
				t.Fatalf("want %q, got %q, error %v", tc.want, card.Value("FN"), err)
			}
		})
	}
}

// Older exports could place backslash-quoted text outside quotes. This
// spelling cannot be a v4 quoted-string, unlike a closing quote after a path.
func TestHistoricalParameterQuotes(t *testing.T) {
	const params = `X-ROOM=North\, East;X-ROOM=\"A\"^;LABEL="C:\",West`
	const raw = "BEGIN:VCARD\r\nVERSION:4.0\r\nADR;" + params + ":;;;;;;\r\nEND:VCARD\r\n"
	card, err := NewDecoder(strings.NewReader(raw)).Decode()
	if err != nil {
		t.Fatal(err)
	}
	got := card.Get("ADR").Params
	if !reflect.DeepEqual(got["X-ROOM"], []string{"North, East", "\"A\"^"}) || !reflect.DeepEqual(got["LABEL"], []string{"C:\\", "West"}) {
		t.Fatalf("unexpected parameters %q", got)
	}
}

func TestInvalidPropertyPayload(t *testing.T) {
	const end = "\r\nEND:VCARD\r\n"
	const next = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Willow" + end
	for _, tc := range []struct{ version, line, property string }{
		{"4.0", "TEL;ENCODING=BASE64:%%%", "TEL"},
		{"3.0", "item1.bday;ENCODING=b:QUJ", "BDAY"},
		{"2.1", "item2.TeL;ENCODING=BASE64:\r\n%%%", "TEL"},
		{"2.1", "BDAY;ENCODING=QUOTED-PRINTABLE:1992=ZZ0411", "BDAY"},
		{"2.1", "TEL;ENCODING=QUOTED-PRINTABLE:555=", "TEL"},
		{"4.0", "NOTE;ENCODING=QUOTED-PRINTABLE:bad=ZZ", "NOTE"},
		{"3.0", "TEL;CHARSET=UTF-8:\xff", "TEL"},
		{"2.1", "BDAY;CHARSET=UTF-16LE:1", "BDAY"},
	} {
		t.Run(tc.version+"/"+tc.line, func(t *testing.T) {
			dec := NewDecoder(strings.NewReader("BEGIN:VCARD\r\nVERSION:" + tc.version + "\r\n" + tc.line + end + next))
			card, err := dec.Decode()
			var invalid *ValueError
			if card != nil || !errors.As(err, &invalid) || invalid.Property != tc.property || errors.Unwrap(invalid) == nil {
				t.Fatalf("expected %s value error, got %T %v", tc.property, err, err)
			}
			if card, err = dec.Decode(); err != nil || card.Value("FN") != "Willow" {
				t.Fatalf("lost following card: %v %v", card, err)
			}
		})
	}
}

func TestDecoderTerminalReadFailure(t *testing.T) {
	const card = "BEGIN:VCARD\r\nFN:Oak\r\nEND:VCARD\r\n"
	for _, tc := range []struct {
		name, content string
		single        bool
	}{
		{"empty", "", false},
		{"lookahead", card, false},
		{"fold", "BEGIN:VCARD\nFN:O\n a", false},
		{"resource_tail", card + "\r\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var input io.Reader = io.MultiReader(strings.NewReader(tc.content), iotest.ErrReader(io.ErrUnexpectedEOF))
			if tc.single {
				input = SingleCardBody{io.NopCloser(input)}
			}
			d := NewDecoder(input)
			for range 2 {
				if c, err := d.Decode(); c != nil || !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("expected terminal read failure, got %v %v", c, err)
				}
			}
		})
	}
	d := NewDecoder(strings.NewReader(card + "BEGIN:VCARD\r\nFN:Incomplete"))
	if c, err := d.Decode(); err != nil || c.Value(FieldFormattedName) != "Oak" {
		t.Fatal("lost complete card", err)
	}
	if _, err := d.Decode(); err == nil || err == io.EOF {
		t.Fatal("incomplete card must be a format error")
	}
	if _, err := d.Decode(); err != io.EOF {
		t.Fatalf("normal end: %v", err)
	}
}

func TestSoftBreakPropertyText(t *testing.T) {
	for _, text := range []string{"TEL:123", "FN:Example", "item1.TEL;HOME:456", "X-DETAIL:west", "URL:https://example.test", "BEGIN:today", "END:soon", "BDAY:party", "VERSION:notes"} {
		t.Run(text, func(t *testing.T) {
			wire := "BEGIN:VCARD\r\nVERSION:2.1\r\nNOTE;ENCODING=QUOTED-PRINTABLE:Contact=\r\n" + text + "=\r\n=21\r\nTEL:789\r\nBDAY:19920411\r\nEND:VCARD\r\n"
			c, err := NewDecoder(strings.NewReader(wire)).Decode()
			if err != nil || c.Value("NOTE") != "Contact"+text+"!" || len(c["TEL"]) != 1 || c.Value("TEL") != "789" || c.Value("BDAY") != "19920411" || len(c["VERSION"]) != 1 {
				t.Fatalf("body=%q phone=%q birthday=%q err=%v", c.Value("NOTE"), c.Value("TEL"), c.Value("BDAY"), err)
			}
		})
	}
}

func TestSoftBreakBirthdayText(t *testing.T) {
	const start = "BEGIN:VCARD\r\nVERSION:2.1\r\nNOTE;ENCODING=QUOTED-PRINTABLE:Contact=\r\n"
	const end = "\r\nBDAY:--0229\r\nEND:VCARD\r\n"
	for _, text := range []string{
		"BDAY:19920411Tomorrow", "item1.bday:1992-04-11today", "BDAY:--02-29T",
		"BDAY:19920411T123456Zlater", "BDAY:--0229T25:00:00", "BDAY:19920411T12:30+99:00",
		"BDAY:--02-2-9", "BDAY:19920230T120000", "BDAY:19920411T12:30:00Z=21",
		"See you.BDAY:19920411", "BDAY:19920411T1234:56", "BDAY:--0229T12:30+01:60",
	} {
		t.Run(text, func(t *testing.T) {
			for _, suffix := range []string{"=\r\n=21", ""} {
				card, err := NewDecoder(strings.NewReader(start + text + suffix + end)).Decode()
				want := "Contact" + strings.ReplaceAll(text, "=21", "!")
				if suffix != "" {
					want += "!"
				}
				if err != nil || card.Value("NOTE") != want || len(card["BDAY"]) != 1 || card.Value("BDAY") != "--0229" {
					t.Errorf("want note %q and one birthday, got %q, %v, %v", want, card.Value("NOTE"), card["BDAY"], err)
				}
			}
		})
	}
}

func TestSoftBreakBeforeCompleteBirthday(t *testing.T) {
	for _, birthday := range []string{
		"BDAY:19920411", "item1.BDAY:1992-04-11", "BDAY:--0229", "BDAY:--02-29",
		"BDAY:19920411T123456Z", "BDAY:1992-04-11T12:34:56.5-07:00", "item1.bday:--0229t1230+0200",
		"BDAY;VALUE=date:19920411", "BDAY:19920411T12", "BDAY:--02-29T12:34:56",
	} {
		t.Run(birthday, func(t *testing.T) {
			wire := "BEGIN:VCARD\r\nVERSION:2.1\r\nNOTE;ENCODING=QUOTED-PRINTABLE:End=\r\n" + birthday + "\r\nEND:VCARD\r\n" +
				"BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Next\r\nEND:VCARD\r\n"
			decoder := NewDecoder(strings.NewReader(wire))
			var invalid *ValueError
			if _, err := decoder.Decode(); !errors.As(err, &invalid) || invalid.Property != "NOTE" {
				t.Fatalf("expected truncated NOTE before %q, got %v", birthday, err)
			}
			if next, err := decoder.Decode(); err != nil || next.Value("FN") != "Next" {
				t.Fatalf("lost following card: %v", err)
			}
		})
	}
}

func TestSoftBreakCardMarkers(t *testing.T) {
	const begin = "BEGIN:VCARD\r\n"
	const version = "VERSION:2.1\r\n"
	const note = "NOTE;ENCODING=QUOTED-PRINTABLE:Read=20=\r\n"
	const end = "END:VCARD\r\n"
	const next = begin + "VERSION:4.0\r\nFN:Willow\r\n" + end
	for _, marker := range []string{"BEGIN:VCARD", "end:vcard"} {
		for _, order := range []string{"early", "late"} {
			t.Run(marker+"/"+order, func(t *testing.T) {
				body := "FN:Cedar\r\n" + note + marker + "\r\nTEL:123\r\nBDAY:19920411\r\n"
				if order == "early" {
					body = version + body
				} else {
					body += "VER\r\n SION:2.1\r\n"
				}
				wire := begin + body + end
				d := NewDecoder(iotest.OneByteReader(strings.NewReader(wire + next)))
				for _, decoder := range []*Decoder{d, NewDecoder(SingleCardBody{io.NopCloser(strings.NewReader(wire))})} {
					c, err := decoder.Decode()
					if err != nil || c.Value("NOTE") != "Read "+marker || c.Value("FN") != "Cedar" || c.Value("BDAY") != "19920411" || c.Value("TEL") != "123" || len(c["VERSION"]) != 1 {
						t.Errorf("lost continued text or owner: note=%q name=%q birthday=%q err=%v", c.Value("NOTE"), c.Value("FN"), c.Value("BDAY"), err)
					}
				}
				if c, err := d.Decode(); err != nil || c.Value("FN") != "Willow" || c.Value("BDAY") != "" {
					t.Errorf("next contact %q %v", c.Value("FN"), err)
				}
				if _, err := d.Decode(); err != io.EOF {
					t.Errorf("extra contact: %v", err)
				}
			})
		}
	}
	for _, boundary := range []string{"", end} {
		for _, newVersion := range []string{"VERSION:4.0\r\n", version} {
			wire := begin + version + note + boundary + begin + "FN:Willow\r\n" + newVersion + "BDAY:--0229\r\n" + end
			d := NewDecoder(strings.NewReader(wire))
			if c, err := d.Decode(); err == nil || c != nil {
				t.Errorf("merged truncated note with next card: %v", c)
			}
			if c, err := d.Decode(); err != nil || c.Value("FN") != "Willow" || c.Value("BDAY") != "--0229" || c.Value("NOTE") != "" {
				t.Errorf("lost real boundary %q %v", c.Value("FN"), err)
			}
		}
	}
	d := NewDecoder(io.MultiReader(strings.NewReader(begin+version+note+begin+"TEL:12"), iotest.ErrReader(io.ErrUnexpectedEOF)))
	for range 2 {
		if c, err := d.Decode(); c != nil || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("expected terminal failure in continued text, got %v", err)
		}
	}
}

func TestUnfinishedCardBeforeLegacyContact(t *testing.T) {
	const begin = "BEGIN:VCARD\r\n"
	const end = "END:VCARD\r\n"
	const version = "VERSION:2.1\r\n"
	const note = "NOTE;ENCODING=QUOTED-PRINTABLE:Read=\r\n"
	const fields = "FN:Willow\r\nTEL:123\r\nBDAY:19920411\r\n"
	for _, tc := range []struct{ name, body string }{
		{"version_first", version + fields},
		{"grouped_name", "item.fn;CHARSET=UTF-8:Willow\r\n" + version + "TEL:123\r\nBDAY:19920411\r\n"},
		{"continued_name", version + "FN;QUOTED-PRINTABLE:Will=\r\now\r\nTEL:123\r\nBDAY:19920411\r\n"},
		{"version_last", fields + "VER\r\n SION:2.1\r\n"},
		{"structured", version + "N:;Willow;;;\r\nTEL:123\r\nBDAY:19920411\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := begin + "FN:Cedar\r\n" + note + begin + tc.body + end
			d := NewDecoder(iotest.OneByteReader(strings.NewReader(wire)))
			if c, err := d.Decode(); err == nil || c != nil {
				t.Errorf("merged name=%q phone=%q birthday=%q", c.Value("FN"), c.Value("TEL"), c.Value("BDAY"))
			}
			c, err := d.Decode()
			if err != nil || c.Value("NOTE") != "" || c.Value("TEL") != "123" || c.Value("BDAY") != "19920411" || (c.Value("FN") != "Willow" && c.Value("N") != ";Willow;;;") {
				t.Errorf("missing independent contact %v %v", c, err)
			}
			if _, err := d.Decode(); err != io.EOF {
				t.Fatal("extra contact", err)
			}
			if _, err := NewDecoder(SingleCardBody{io.NopCloser(strings.NewReader(wire))}).Decode(); err == nil {
				t.Error("accepted merged resource")
			}
		})
	}
	// Repeated UIDs also establish independent contacts without a formatted name.
	wire := begin + "UID:first\r\n" + note + begin + version + "UID:second\r\nTEL:123\r\n" + end
	d := NewDecoder(strings.NewReader(wire))
	if c, err := d.Decode(); err == nil || c != nil {
		t.Error("merged two UIDs")
	}
	if c, err := d.Decode(); err != nil || c.Value("UID") != "second" || c.Value("TEL") != "123" {
		t.Errorf("lost second UID %v %v", c, err)
	}
	// A single late VERSION need not introduce a second person.
	for _, body := range []string{
		"FN:Cedar\r\n" + note + begin + version + "TEL:123\r\n",
		"FN:Cedar\r\n" + note + begin + "TEL:123\r\n" + version,
		note + begin + "FN:Cedar\r\nTEL:123\r\n" + version,
		"N:;Cedar;;;\r\n" + note + begin + "FN:Cedar\r\nTEL:123\r\n" + version,
		"UID:one\r\n" + note + begin + version + "FN:Cedar\r\nTEL:123\r\n",
	} {
		c, err := NewDecoder(strings.NewReader(begin + body + end)).Decode()
		if err != nil || c.Value("FN") != "Cedar" || c.Value("NOTE") != "ReadBEGIN:VCARD" || c.Value("TEL") != "123" {
			t.Errorf("lost literal marker %v %v", c, err)
		}
	}
}
