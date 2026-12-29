package vcard

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func TestOrganizationComponentEscapesRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		wire string
		want []string
	}{
		{`Acme;Sales`, []string{"Acme", "Sales"}},
		{`Acme;`, []string{"Acme", ""}},
		{`;Sales`, []string{"", "Sales"}},
		{`;`, []string{"", ""}},
		{`Acme\;Partners;Sales`, []string{"Acme;Partners", "Sales"}},
		{`Acme\\;Sales`, []string{`Acme\`, "Sales"}},
		{`Acme\, Inc.;Sales`, []string{"Acme, Inc.", "Sales"}},
		{`公司\;研发;销售`, []string{"公司;研发", "销售"}},
		{`Acme\nPartners;Sales`, []string{"Acme\nPartners", "Sales"}},
	} {
		t.Run(tc.wire, func(t *testing.T) {
			card, err := NewDecoder(strings.NewReader("BEGIN:VCARD\r\nVERSION:3.0\r\nORG:" + tc.wire + "\r\nEND:VCARD\r\n")).Decode()
			if err != nil {
				t.Fatal(err)
			}
			if got := card.Get(FieldOrganization).Organization(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("decoded %q, want %q", got, tc.want)
			}
			for _, field := range []*Field{card.Get(FieldOrganization), NewOrganization(tc.want)} {
				card.Set(FieldOrganization, field)
				var encoded bytes.Buffer
				if err := NewEncoder(&encoded).Encode(card); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(encoded.String(), "ORG:"+tc.wire+"\r\n") {
					t.Fatalf("wrong wire escaping: %q", encoded.String())
				}
				decoded, err := NewDecoder(&encoded).Decode()
				if err != nil {
					t.Fatal(err)
				}
				if got := decoded.Get(FieldOrganization).Organization(); !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("roundtrip %q, want %q", got, tc.want)
				}
			}
		})
	}
}

func TestOrganizationValueMutationInvalidatesComponents(t *testing.T) {
	field := NewOrganization([]string{"Acme;Partners"})
	field.Value = "Other;Sales"
	if got := field.Organization(); !reflect.DeepEqual(got, []string{"Other", "Sales"}) {
		t.Fatalf("stale components: %q", got)
	}
}

func TestStructuredComponentEscapes(t *testing.T) {
	const name = `N:Grove\\\;West;June;;Dr;II`
	const address = `ADR:;;Building A\; Floor 2;Town\\;Region;AB12;UK`
	wire := "BEGIN:VCARD\r\nVERSION:4.0\r\n" + name + "\r\n" + address + "\r\nNOTE:first;second\r\nEND:VCARD\r\n"
	card, err := NewDecoder(strings.NewReader(wire)).Decode()
	if err != nil {
		t.Fatal(err)
	}
	n, a := card.Name(), card.Addresses()[0]
	if n.FamilyName != `Grove\;West` || n.GivenName != "June" || n.AdditionalName != "" || n.HonorificPrefix != "Dr" || n.HonorificSuffix != "II" || a.StreetAddress != "Building A; Floor 2" || a.Locality != `Town\` || a.Region != "Region" || a.PostalCode != "AB12" || a.Country != "UK" || card.Value("NOTE") != "first;second" {
		t.Errorf("shifted components: %+v %+v", n, a)
	}
	var out bytes.Buffer
	if err := NewEncoder(&out).Encode(card); err != nil || !strings.Contains(out.String(), name+"\r\n") || !strings.Contains(out.String(), address+"\r\n") {
		t.Errorf("export %q: %v", out.String(), err)
	}
	card.Get(FieldName).Value = "Tree;Ash;;;"
	if n = card.Name(); n.GivenName != "Ash" || n.FamilyName != "Tree" {
		t.Fatal("stale components after replacing Value", n)
	}
}

func TestOrganizationStatefulCharset(t *testing.T) {
	// In ISO-2022-JP the first byte of 山 is ';' and the last byte of
	// 本 is '\'. Neither has its ASCII meaning until the shift back.
	const wire = "BEGIN:VCARD\r\nVERSION:2.1\r\nORG;CHARSET=ISO-2022-JP:\x1b$B;3K\\\x1b(B;Sales\r\nEND:VCARD\r\n"
	card, err := NewDecoder(strings.NewReader(wire)).Decode()
	if err != nil {
		t.Fatal(err)
	}
	if got := card.Get(FieldOrganization).Organization(); !reflect.DeepEqual(got, []string{"山本", "Sales"}) {
		t.Fatalf("shifted company or department: %q", got)
	}
}

func TestStructuredCharacterBoundaries(t *testing.T) {
	for _, tc := range []struct {
		charset, wire string
		want          []string
	}{
		{"UTF-16LE", "=41=00;=00=42=00", []string{"A", "B"}},
		{"UTF-16BE", "=00=41=00;=00=42", []string{"A", "B"}},
		{"UTF-16", "=FF=FE;=00=41=00;=00;=00", []string{"", "A", "", ""}},
		{"UTF-16", "=FE=FF=00=41=00=3B=00=42=00;=00=43", []string{"A;B", "C"}},
		{"UTF-16LE", "=41=00=3B=00=42=00;=00=43=00", []string{"A;B", "C"}},
		{"UTF-16LE", "=41=00=5C=00;=00=42=00;=00=43=00", []string{"A;B", "C"}},
		{"UTF-16LE", ";=01=00;;=00=FD=FF", []string{"Ļ㬀", "�"}},
		{"Shift_JIS", "=83=5C;=41=3B=42", []string{"ソ", "A;B"}},
	} {
		for _, property := range []string{"N", "ADR", "ORG"} {
			t.Run(tc.charset+"/"+property, func(t *testing.T) {
				body := "BEGIN:VCARD\r\nVERSION:2.1\r\n" + property + ";CHARSET=" + tc.charset + ";ENCODING=QUOTED-PRINTABLE:" + tc.wire + "\r\nEND:VCARD\r\n"
				card, err := NewDecoder(strings.NewReader(body)).Decode()
				if err != nil {
					t.Fatal(err)
				}
				field := card.Get(property)
				if field.Value != strings.Join(tc.want, ";") || !reflect.DeepEqual(field.components(), tc.want) {
					t.Fatalf("decoded %q components %q, want %q", field.Value, field.components(), tc.want)
				}
			})
		}
	}
}
