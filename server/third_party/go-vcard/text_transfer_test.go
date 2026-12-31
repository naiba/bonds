package vcard

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestLegacyBase64Text(t *testing.T) {
	for _, tc := range []struct{ property, charset, bytes, want string }{
		{"FN", "", "Alice", "Alice"},
		{"N", ";CHARSET=ISO-8859-1", "Du\\;Pont;Andr\xe9;A\\,B,C;;", "Du;Pont;André;A,B,C;;"},
		{"ADR", ";CHARSET=UTF-16LE", ";\x00;\x00A\x00;\x00B\x00;\x00;\x00;\x00", ";;A;B;;;"},
		{"NICKNAME", "", "River", "River"},
		{"EMAIL", "", "reader@example.test", "reader@example.test"},
		{"ORG", "", "One;Two", "One;Two"},
		{"TITLE", ";VALUE=text", "Editor", "Editor"},
		{"NOTE", "", "A\r\nB\rC\nD", "A\nB\nC\nD"},
	} {
		t.Run(tc.property, func(t *testing.T) {
			encoded := base64.StdEncoding.EncodeToString([]byte(tc.bytes))
			raw := "BEGIN:VCARD\r\nitem." + tc.property + tc.charset + ";ENCODING=Base64:\r\n" + encoded[:4] + "\r\n" + encoded[4:] + "\r\nPHOTO;GIF;ENCODING=BASE64:\r\n/wA=\r\nVERSION:2.1\r\nEND:VCARD\r\n"
			card, err := NewDecoder(strings.NewReader(raw)).Decode()
			if err != nil {
				t.Fatal(err)
			}
			f := card.Get(tc.property)
			if f == nil || f.Value != tc.want || f.Params.Get("ENCODING") != "" || f.Group != "item" {
				t.Fatalf("expected decoded %q, got %+v", tc.want, f)
			}
			if card.Value("PHOTO") != "/wA=" || card.Get("PHOTO").Params.Get("ENCODING") != "BASE64" {
				t.Fatal("binary content changed")
			}
			var buf strings.Builder
			if err := NewEncoder(&buf).Encode(card); err != nil {
				t.Fatal(err)
			}
			again, err := NewDecoder(strings.NewReader(buf.String())).Decode()
			if err != nil || again.Value(tc.property) != tc.want || again.Value("PHOTO") != "/wA=" {
				t.Fatalf("round trip %q: %v", buf.String(), err)
			}
			if tc.property == "N" && (again.Name().FamilyName != "Du;Pont" || again.Get("N").ListSeparators()[2] != "01") {
				t.Fatal("lost name boundaries")
			}
		})
	}
}

func TestTextLineBreaks(t *testing.T) {
	for _, br := range []string{"\r\n", "\r", "\n"} {
		card := Card{}
		card.SetValue("VERSION", "4.0")
		card.SetValue("NOTE", "A"+br+"B\\nC")
		var wire strings.Builder
		if err := NewEncoder(&wire).Encode(card); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(wire.String(), "\r\nNOTE:A\\nB\\\\nC\r\n") {
			t.Errorf("incorrect wire text %q", wire.String())
		}
	}
}

func TestTextTransferBoundaries(t *testing.T) {
	for _, line := range []string{"FN;VALUE=uri;ENCODING=BASE64:QUJD", "ORG;VALUE=binary;ENCODING=8bit:ABC", "N;CHARSET=UTF-16LE;ENCODING=BASE64:QQ=="} {
		if _, err := NewDecoder(strings.NewReader("BEGIN:VCARD\r\nVERSION:2.1\r\n" + line + "\r\nEND:VCARD\r\n")).Decode(); err == nil {
			t.Errorf("accepted %q", line)
		}
	}
	raw := "BEGIN:VCARD\r\nVERSION:2.1\r\nN;ENCODING=QUOTED-PRINTABLE:One=0D=0ATwo;Ada;A=2CB,C;;\r\nEND:VCARD\r\n"
	c, err := NewDecoder(strings.NewReader(raw)).Decode()
	if err != nil || c.Name().FamilyName != "One\nTwo" || c.Get("N").ListSeparators()[2] != "01" {
		t.Fatalf("changed boundaries: %v %v", c, err)
	}
	for _, version := range []string{"3.0", "4.0"} {
		card := Card{}
		card.SetValue("VERSION", version)
		card.SetValue("FN", "A\r\nB")
		var receipt strings.Builder
		if err := NewEncoder(&receipt).EncodeRevision(card); err != nil || !strings.Contains(receipt.String(), "\r\nFN:A\r\\nB\r\n") {
			t.Errorf("changed pending receipt bytes: %q %v", receipt.String(), err)
		}
	}
}
