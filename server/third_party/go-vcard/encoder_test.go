package vcard

import (
	"bytes"
	"reflect"
	"testing"
)

func TestEncoder(t *testing.T) {
	var b bytes.Buffer
	if err := NewEncoder(&b).Encode(testCard); err != nil {
		t.Fatal("Expected no error when formatting card, got:", err)
	}

	expected := "BEGIN:VCARD\r\nVERSION:4.0\r\nCLIENTPIDMAP:1;urn:uuid:53e374d9-337e-4727-8803-a1e9c14e0556\r\nEMAIL;PID=1.1:jdoe@example.com\r\nFN;PID=1.1:J. Doe\r\nN:Doe;J.;;;\r\nUID:urn:uuid:4fbe8971-0bc3-424c-9c26-36c3e1eff6b1\r\nEND:VCARD\r\n"
	if b.String() != expected {
		t.Errorf("Excpected vcard to be %q, but got %q", expected, b.String())
	}

	card, err := NewDecoder(&b).Decode()
	if err != nil {
		t.Fatal("Expected no error when parsing formatted card, got:", err)
	}

	if !reflect.DeepEqual(card, testCard) {
		t.Errorf("Invalid parsed card: expected \n%+v\n but got \n%+v", testCard, card)
	}
}

func TestFormatLine_withGroup(t *testing.T) {
	l := formatLine("FN", &Field{
		Value: "Akiyama Mio",
		Group: "item1",
	}, "4.0")

	expected := "item1.FN:Akiyama Mio"
	if l != expected {
		t.Errorf("Excpected formatted line with group to be %q, but got %q", expected, l)
	}
}

var testValue = []struct {
	v         string
	formatted string
}{
	{"Hello World!", "Hello World!"},
	{"this is a single value, with a comma encoded", "this is a single value\\, with a comma encoded"},
	{"Mythical Manager\nHyjinx Software Division", "Mythical Manager\\nHyjinx Software Division"},
	{"aa\\\nbb", "aa\\\\\\nbb"},
}

func TestFormatValue(t *testing.T) {
	for _, test := range testValue {
		if formatted := formatValue(test.v); formatted != test.formatted {
			t.Errorf("formatValue(%q): expected %q, got %q", test.v, test.formatted, formatted)
		}
	}
}

func TestEncoderDeterminism(t *testing.T) {
	card := Card{
		"first-key": []*Field{
			{
				Value: "value-a",
				Params: map[string][]string{
					"p-i":   {"s", "ss", "sss"},
					"p-ii":  {"s", "ss", "sss"},
					"p-iii": {"s", "ss", "sss"},
					"p-iv":  {"sss", "ss", "s"},
				},
				Group: "",
			},
			{
				Value: "value-B",
				Params: map[string][]string{
					"p-i":   {"t", "tt", "ttt"},
					"p-ii":  {"t", "tt", "ttt"},
					"p-iii": {"t", "tt", "ttt"},
					"p-iv":  {"ttt", "tt", "t"},
				},
				Group: "",
			},
			{
				Value:  "VALUE-C",
				Params: map[string][]string{},
				Group:  "",
			},
		},
		"second-KEY": []*Field{

			{
				Value: "value-a\\,b",
				Params: map[string][]string{
					"p-i":   {"s", "ss", "sss"},
					"p-ii":  {"s", "ss", "sss"},
					"p-iii": {"s", "ss", "sss"},
					"p-iv":  {"sss", "ss", "s"},
				},
				Group: "G1",
			},
			{
				Value: "value-B\\1,2",
				Params: map[string][]string{
					"p-i":   {"t", "tt", "ttt"},
					"p-ii":  {"t", "tt", "ttt"},
					"p-iii": {"t", "tt", "ttt"},
					"p-iv":  {"ttt", "tt", "t"},
				},
				Group: "GG",
			},
			{
				Value:  "VALUE-C,1,2",
				Params: map[string][]string{},
				Group:  "",
			},
		},
		"THIRD-KEY": []*Field{},
	}
	ToV4(card)
	var b bytes.Buffer
	if err := NewEncoder(&b).Encode(card); err != nil {
		t.Fatal("Expected no error when formatting card, got:", err)
	}
	canonical := b.String()

	for i := 0; i < 100; i++ {
		b.Reset()
		if err := NewEncoder(&b).Encode(card); err != nil {
			t.Fatal("Expected no error when formatting card, got:", err)
		}
		if b.String() != canonical {
			t.Fatalf("Encode: expected canonical %q, got %q", canonical, b.String())
		}
	}
}

// Check the wire representation as well as decoding: symmetric TEXT escaping
// can hide a URI that standards-compliant clients cannot load.
func TestEncoderURIValues(t *testing.T) {
	for _, version := range []string{"3.0", "4.0"} {
		t.Run(version, func(t *testing.T) {
			card := Card{}
			card.SetValue(FieldVersion, version)
			card.SetValue(FieldNote, "Text, comma")
			card.Set(FieldPhoto, &Field{Value: "data:image/png;base64,aGVsbG8=", Params: Params{ParamValue: {"uri"}}})
			var output bytes.Buffer
			if err := NewEncoder(&output).Encode(card); err != nil {
				t.Fatal(err)
			}
			expected := "BEGIN:VCARD\r\nVERSION:" + version + "\r\nNOTE:Text\\, comma\r\nPHOTO;VALUE=uri:data:image/png;base64,aGVsbG8=\r\nEND:VCARD\r\n"
			if output.String() != expected {
				t.Fatalf("wire value: %q, want %q", output.String(), expected)
			}
			decoded, err := NewDecoder(&output).Decode()
			if err != nil || decoded.Value(FieldPhoto) != card.Value(FieldPhoto) || decoded.Value(FieldNote) != card.Value(FieldNote) {
				t.Fatalf("round trip: %v, %v", decoded, err)
			}
		})
	}
	line := formatLine(FieldPhoto, &Field{Value: "https://example.test/a\r\nFN:injected\\portrait", Params: Params{ParamValue: {"URI"}}}, "4.0")
	if line != "PHOTO;VALUE=URI:https://example.test/a%0D%0AFN:injected%5Cportrait" {
		t.Fatalf("unsafe URI line: %q", line)
	}
}

// Default value types matter even when a producer omits VALUE. Check wire bytes
// rather than decoding with the same codec, which can hide TEXT over-escaping.
func TestEncoderDefaultURIValues(t *testing.T) {
	for _, key := range []string{FieldSource, FieldPhoto, FieldIMPP, FieldGeolocation, FieldLogo, FieldMember, FieldRelated, FieldSound, FieldUID, FieldURL, FieldKey, FieldFreeOrBusyURL, FieldCalendarAddressURI, FieldCalendarURI} {
		t.Run(key, func(t *testing.T) {
			for _, explicit := range []bool{false, true} {
				card := Card{}
				card.SetValue(FieldVersion, "4.0")
				field := &Field{Value: "https://example.test/a,b"}
				expected := key + ":https://example.test/a,b\r\n"
				if explicit {
					field.Params = Params{ParamValue: {"text"}}
					expected = key + ";VALUE=text:https://example.test/a\\,b\r\n"
				}
				card.Set(key, field)
				var output bytes.Buffer
				if err := NewEncoder(&output).Encode(card); err != nil {
					t.Fatal(err)
				}
				if !bytes.Contains(output.Bytes(), []byte(expected)) {
					t.Fatalf("VALUE text=%v: expected %q in %q", explicit, expected, output.String())
				}
			}
		})
	}
	for _, version := range []string{"3.0", "4.0"} {
		card := Card{}
		card.SetValue(FieldVersion, version)
		card.SetValue(FieldURL, "https://example.test/a,b")
		card.SetValue(FieldIMPP, "xmpp:person@example.test,a")
		card.SetValue(FieldNote, "Text, comma")
		card.SetValue(FieldPhoto, "data:image/png;base64,aGVsbG8=")
		var output bytes.Buffer
		if err := NewEncoder(&output).Encode(card); err != nil {
			t.Fatal(err)
		}
		photo := "PHOTO:data:image/png;base64,aGVsbG8=\r\n"
		if version == "3.0" {
			var legacy bytes.Buffer
			if err := NewEncoder(&legacy).EncodeRevision(card); err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(legacy.Bytes(), []byte("PHOTO:data:image/png;base64\\,aGVsbG8=\r\n")) {
				t.Errorf("lost legacy photo revision: %q", legacy.String())
			}
		}
		for _, expected := range []string{photo, "URL:https://example.test/a,b\r\n", "IMPP:xmpp:person@example.test,a\r\n", "NOTE:Text\\, comma\r\n"} {
			if !bytes.Contains(output.Bytes(), []byte(expected)) {
				t.Errorf("version %s: expected %q in %q", version, expected, output.String())
			}
		}
	}
}

func TestParameterListRoundTrip(t *testing.T) {
	const resource = "BEGIN:VCARD\r\nVERSION:4.0\r\nitem.EMAIL;TYPE=work,home;X-SOURCE=\"north,east\",\r\n \"a:b;c\",d\\,e:leaf@example.org\r\nEND:VCARD\r\n"
	var buf bytes.Buffer
	buf.WriteString(resource)
	for i := 0; i < 2; i++ {
		card, err := NewDecoder(&buf).Decode()
		if err != nil {
			t.Fatal(err)
		}
		field := card.Get(FieldEmail)
		if field == nil || field.Group != "item" || field.Value != "leaf@example.org" || !reflect.DeepEqual(field.Params, Params{ParamType: {"work", "home"}, "X-SOURCE": {"north,east", "a:b;c", "d,e"}}) {
			t.Fatalf("decode %d: %+v", i, field)
		}
		if err := NewEncoder(&buf).Encode(card); err != nil {
			t.Fatal(err)
		}
	}
}

// A literal comma belongs to its element even in clients that quote a
// complete TYPE list. Decoding first would erase that distinction.
func TestContactParameterBoundaries(t *testing.T) {
	for _, tc := range []struct {
		wire  string
		types []string
	}{
		{`TYPE=home,work;TYPE="cell","voice"`, []string{"home", "work", "cell", "voice"}},
		{`TYPE="cell,home"`, []string{"cell", "home"}},
		{`TYPE="zeta\,pref"`, []string{"zeta,pref"}},
		{`TYPE=one\\,two`, []string{`one\`, "two"}},
		{`TYPE=one\\\,two`, []string{`one\,two`}},
		{`TYPE="north\\,desk\,room"`, []string{`north\`, "desk,room"}},
		{`TYPE=office \"direct\"`, []string{`office "direct"`}},
		{`TYPE=\"office direct\"`, []string{`"office direct"`}},
		{`TYPE="北区;desk:\"a\\b\""`, []string{`北区;desk:"a\b"`}},
		{`TYPE=^',^^,^n`, []string{"^'", "^^", "^n"}},
		{"TYPE=zeta\\\r\n ,pref", []string{"zeta,pref"}},
		{`TYPE=a\nb`, []string{"a\nb"}},
		{`HOME;VOICE`, []string{"HOME", "VOICE"}},
	} {
		t.Run(tc.wire, func(t *testing.T) {
			version := "3.0"
			if tc.wire == "HOME;VOICE" {
				version = "2.1"
			}
			raw := []byte("BEGIN:VCARD\r\nVERSION:" + version + "\r\nFN:River\r\nTEL;" + tc.wire + ";X-SOURCE=\"one,two\":123\r\nEND:VCARD\r\n")
			for pass := 0; pass < 2; pass++ {
				card, err := NewDecoder(bytes.NewReader(raw)).Decode()
				if err != nil {
					t.Fatal(err)
				}
				params := card.Get(FieldTelephone).Params
				if !reflect.DeepEqual(params[ParamType], tc.types) || !reflect.DeepEqual(params["X-SOURCE"], []string{"one,two"}) {
					t.Fatalf("pass %d expected %q, got %#v", pass, tc.types, params)
				}
				var buf bytes.Buffer
				if err = NewEncoder(&buf).Encode(card); err != nil {
					t.Fatal(err)
				}
				raw = buf.Bytes()
				t.Logf("pass=%d params=%q encoded=%q", pass, params, raw)
			}
		})
	}
}

func TestBrokenContactParameter(t *testing.T) {
	for _, bad := range []string{`"unfinished`, `"home"suffix`, `un"quoted`, "one\x7ftwo", "one\x01two", `trailing\`} {
		if _, _, err := parseLine("TEL;PREF=1;TYPE=" + bad + ":123"); err == nil {
			t.Errorf("accepted malformed parameter %q", bad)
		}
	}
}

// Compare with independently written content lines. A private escaping scheme
// shared by the encoder and decoder would also pass a round-trip test.
func TestParameterWireFormat(t *testing.T) {
	for _, tc := range []struct {
		version, key string
		values       []string
		wire         string
	}{
		{"4.0", "LABEL", []string{"Office, East"}, `LABEL="Office, East"`},
		{"4.0", "LABEL", []string{"North: \"A\"; 1^2\r\nEast"}, `LABEL="North: ^'A^'; 1^^2^nEast"`},
		{"4.0", "X-ROOM", []string{"a,b", "c;d", "e:f", `a\b`, "^n", "x\ny"}, `X-ROOM="a,b","c;d","e:f",a\b,^^n,x^ny`},
		{"4.0", "X-ROOM", []string{`a\`, `b\,c`}, `X-ROOM="a\","b\,c"`},
		{"4.0", "TYPE", []string{"home", "work"}, `TYPE=home,work`},
		{"3.0", "LABEL", []string{"Office, East", "^n"}, `LABEL=Office\, East;LABEL=^n`},
		{"2.1", "X-ROOM", []string{"^\"a\\b\n"}, `X-ROOM=^\"a\\b\n`},
	} {
		t.Run(tc.version+"/"+tc.wire, func(t *testing.T) {
			card := Card{"VERSION": {{Value: tc.version}}, "ADR": {{Value: ";;;;;;", Params: Params{tc.key: tc.values}}}}
			var b bytes.Buffer
			if err := NewEncoder(&b).Encode(card); err != nil {
				t.Fatal(err)
			}
			want := "BEGIN:VCARD\r\nVERSION:" + tc.version + "\r\nADR;" + tc.wire + ":;;;;;;\r\nEND:VCARD\r\n"
			if b.String() != want {
				t.Fatalf("want %q, got %q", want, b.String())
			}
		})
	}
}
