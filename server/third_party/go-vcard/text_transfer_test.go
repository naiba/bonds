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

func TestLegacyTransferShorthand(t *testing.T) {
	const begin = "BEGIN:VCARD\r\n"
	const version = "VERSION:2.1\r\n"
	const end = "END:VCARD\r\n"
	for _, prefix := range []string{"", "ENCODING="} {
		body := "FN;" + prefix + "Quoted-Printable;CHARSET=UTF-8:Oak=\r\n Tree\r\n" +
			"item.NICKNAME;" + prefix + "QUOTED-PRINTABLE:Read=\r\nBEGIN:VCARD\r\n" +
			"TEL;HOME;" + prefix + "8BIT;VOICE:123\r\n" +
			"TITLE;" + prefix + "7bit:Editor\r\n" +
			"ORG;" + prefix + "BASE64:\r\nQWJj\r\nO0RlZg==\r\n" +
			"PHOTO;GIF;" + prefix + "BASE64:/wA=\r\n" +
			"BDAY;" + prefix + "QUOTED-PRINTABLE:1992=2D04=2D11\r\n"
		for _, card := range []string{version + body, body + version} {
			c, err := NewDecoder(strings.NewReader(begin + card + end)).Decode()
			if err != nil {
				t.Errorf("prefix %q: %v", prefix, err)
				continue
			}
			if c.Value("FN") != "Oak Tree" || c.Value("NICKNAME") != "ReadBEGIN:VCARD" || c.Value("ORG") != "Abc;Def" || c.Value("BDAY") != "1992-04-11" || c.Value("TEL") != "123" || c.Value("PHOTO") != "/wA=" ||
				c.Get("PHOTO").Params.Get("ENCODING") != "BASE64" || !c.Get("PHOTO").Params.HasType("gif") || strings.Join(c.Get("TEL").Params.Types(), ",") != "home,voice" || c.Get("TITLE").Params.Get("ENCODING") != "7bit" {
				t.Errorf("wrong transfer with %q: %v", prefix, c)
			}
		}
	}
	for _, declaration := range []string{"b", "ENCODING=b"} {
		c, err := NewDecoder(strings.NewReader(begin + version + "FN;" + declaration + ":T2Fr\r\n" + end)).Decode()
		if err != nil || c.Value("FN") != "Oak" {
			t.Errorf("short base64 %q: %q, %v", declaration, c.Value("FN"), err)
		}
	}
	for _, v := range []string{"3.0", "4.0"} {
		c, err := NewDecoder(strings.NewReader(begin + "VERSION:" + v + "\r\nFN;QUOTED-PRINTABLE:A=\r\nEND:VCARD\r\n")).Decode()
		if err != nil || c.Value("FN") != "A=" || !c.Get("FN").Params.HasType("QUOTED-PRINTABLE") {
			t.Errorf("changed a later-version type %s: %v", v, err)
		}
	}
	for _, kind := range []string{"BASE64", "QUOTED-PRINTABLE", "B", "HOME"} {
		c, err := NewDecoder(strings.NewReader(begin + version + "TEL;TYPE=" + kind + ":123\r\n" + end)).Decode()
		if err != nil || !c.Get("TEL").Params.HasType(kind) || c.Get("TEL").Params.Get("ENCODING") != "" {
			t.Errorf("changed explicit type %q: %v", kind, err)
		}
	}
}

func TestEscapedTextLineBreaks(t *testing.T) {
	const text = "A\\NB\\nC\\\\ND\\\\nE"
	const want = "A\nB\nC\\ND\\nE"
	for _, version := range []string{"2.1", "3.0", "4.0"} {
		raw := "BEGIN:VCARD\r\nVERSION:" + version + "\r\nFN:" + text + "\r\nN:;" + text + ";;;\r\nADR:;;" + text + ";;;;\r\nTITLE:" + text + "\r\nNOTE:" + text + "\r\nEND:VCARD\r\n"
		for _, stage := range []string{"input", "export"} {
			c, err := NewDecoder(strings.NewReader(raw)).Decode()
			if err != nil {
				t.Fatal(err)
			}
			for key, expected := range map[string]string{"FN": want, "N": ";" + want + ";;;", "ADR": ";;" + want + ";;;;", "TITLE": want, "NOTE": want} {
				if c.Value(key) != expected {
					t.Errorf("%s %s %s got %q, want %q", version, stage, key, c.Value(key), expected)
				}
			}
			var out strings.Builder
			if err := NewEncoder(&out).Encode(c); err != nil {
				t.Fatal(err)
			}
			raw = out.String()
			if !strings.Contains(raw, "\r\nFN:A\\nB\\nC\\\\ND\\\\nE\r\n") {
				t.Errorf("incorrect wire escaping %q", raw)
			}
		}
	}
}
