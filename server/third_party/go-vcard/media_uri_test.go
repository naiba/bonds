package vcard

import (
	"strings"
	"testing"
)

func TestMediaURIIntegrity(t *testing.T) {
	for _, key := range []string{FieldPhoto, FieldLogo, FieldSound} {
		for _, tc := range []struct {
			value string
			valid bool
		}{
			{"images/photo", false}, {"1photo:image", false}, {"https:///portrait", false},
			{"https://example.org/%ZZ", false}, {"https://example.org/photo?key=%2G", false},
			{"https://example.org/photo#%0", false}, {"https://example.org/p\r\n ort%4", false},
			{"https://example.org/portrait#one#two", false}, {`https://example.org/images\,a`, false},
			{"data:image/png;name=A%ZZB;base64,QUJD", false}, {"data:image/png;base64 ,QUJD", false},
			{"data:image/png;name=A%3Bbase64;size;base64,+/8%3D", false},
			{"data:image/png;size=;base64,QUJD", false}, {"data:png;base64,QUJD", false},
			{"data:image/png;base64;size=3,QUJD", false}, {"data:;base64;BASE64,QUJD", false},
			{"data:;base64,+/8%253D", false}, {"data:image/png;base64,QUJ=REU=", false},
			{"data:image/png;name=A%3Bbase64;size=2;base64,+/8%3D", true},
			{"data:;bAsE64,+/8%3D", true}, {"data:,hello%20world", true},
			{"data:;charset=UTF-8,hi", true}, {"data:image/svg+xml,%3Csvg%2F%3E", true},
			{"https://example.org/pic,a?x=A%25B&b=+#part%23", true},
			{"https://[::1]:8080/img", true}, {"cid:portrait@example.org", true},
		} {
			property := "item8." + key + ";VALUE=uri:" + tc.value
			c, err := NewDecoder(strings.NewReader("BEGIN:VCARD\r\nVERSION:4.0\r\n" + property + "\r\nEND:VCARD\r\n")).Decode()
			t.Logf("%q valid=%t error=%v", property, tc.valid, err)
			if (err == nil) != tc.valid || tc.valid && c.Value(key) != tc.value {
				t.Errorf("unexpected media result %q: %v", property, err)
			}
		}
	}
}

func TestMediaReferences(t *testing.T) {
	for _, tc := range []struct {
		property string
		valid    bool
	}{
		{"PHOTO;ENCODING=b:QUJD", false},
		{"PHOTO;VALUE=uri;ENCODING=b:QUJD", false},
		{"PHOTO;GIF;ENCODING=BASE64:QUJDREU=", true},
		{"PHOTO:https://gallery.example.org:80:90/portrait", false},
		{"LOGO:https://a@b@gallery.example.org/drawing", false},
		{"SOUND:https://[%3A%3A1]/clip", false},
		{"PHOTO:https://%67allery.example.org/portrait", true},
		{"LOGO:https://[v1.ab]/drawing", true},
		{"PHOTO:https://[2001:db8::1]:8080/portrait", true},
		{"SOUND:https://gallery.example.org/clip?segment=a@b:c", true},
	} {
		c, err := NewDecoder(strings.NewReader("BEGIN:VCARD\r\nVERSION:4.0\r\n" + tc.property + "\r\nEND:VCARD\r\n")).Decode()
		if (err == nil) != tc.valid {
			t.Errorf("valid=%t %s: %v", tc.valid, tc.property, err)
		}
		if tc.valid && err == nil {
			key, value, _ := strings.Cut(tc.property, ":")
			key, _, _ = strings.Cut(key, ";")
			if c.Value(key) != value {
				t.Errorf("changed %s", tc.property)
			}
		}
	}
}

func TestMediaRepresentation(t *testing.T) {
	for _, key := range []string{FieldPhoto, FieldLogo, FieldSound} {
		for _, tc := range []struct {
			version, property string
			valid             bool
		}{
			{"2.1", ";VALUE=URL:https://example.org/file", true},
			{"2.1", ";VALUE=CONTENT-ID:cid:file@example.org", true},
			{"2.1", ";VALUE=binary:cid:file@example.org", false},
			{"2.1", ";VALUE=uri;ENCODING=BASE64:QUJD", false},
			{"3.0", ";VALUE=binary:https://example.org/file", false},
			{"3.0", ";VALUE=\"TeXt\":data:;base64,QUJD", false},
			{"3.0", ";VALUE=uri;VALUE=binary:cid:file@example.org", false},
			{"3.0", ";VALUE=uri,uri:cid:file@example.org", false},
			{"3.0", ";VALUE=uri;ENCODING=b:QUJD", false},
			{"3.0", ";VALUE=BiNaRy;ENCODING=b:QUJD", true},
			{"3.0", ";TYPE=X-IRMC-N;VALUE=binary:cid:file@example.org", false},
			{"4.0", ";TYPE=JPEG;ENCODING=BASE64;VALUE=binary:QUJD", false},
			{"4.0", ";VALUE=Uri:data:;base64,QUJD", true},
		} {
			raw := "BEGIN:VCARD\r\nitem." + key + tc.property + "\r\nVERSION:" + tc.version + "\r\nEND:VCARD\r\n"
			_, err := NewDecoder(strings.NewReader(raw)).Decode()
			if (err == nil) != tc.valid {
				t.Errorf("%q expected valid=%t, got %v", raw, tc.valid, err)
			}
		}
	}
}

func TestIrMCNameReading(t *testing.T) {
	for _, tc := range []struct{ version, property, reading string }{
		{"2.1", "item.SoUnD;TYPE=\"x-IrMc-N\";CHARSET=ISO-8859-1;ENCODING=QUOTED-PRINTABLE:Andr=\r\n=E9;Hana;;;", "André;Hana;;;"},
		{"2.1", "SOUND;X-IRMC-N;VALUE=text;ENCODING=8BIT:サトウ;ハナ;;;", "サトウ;ハナ;;;"},
		{"2.1", "SOUND;TYPE=X-IRMC-N;TYPE=WAVE:Lee;;;", ""},
		{"2.1", "SOUND;TYPE=\"WAVE,X-IRMC-N\":Lee;;;", ""},
		{"2.1", "SOUND;X-IRMC-N;VALUE=uri:Lee;;;", ""},
		{"2.1", "SOUND;X-IRMC-N;ENCODING=BASE64:QUJ", ""},
		{"2.1", "SOUND;X-IRMC-N;ENCODING=QUOTED-PRINTABLE:=GZ", ""},
		{"2.1", "PHOTO;X-IRMC-N:Lee;;;", ""},
		{"3.0", "SOUND;X-IRMC-N:Lee;;;", ""},
		{"4.0", "SOUND;X-IRMC-N:Lee;;;", ""},
	} {
		card, err := NewDecoder(strings.NewReader("BEGIN:VCARD\r\nVERSION:" + tc.version + "\r\n" + tc.property + "\r\nBDAY:19920411\r\nEND:VCARD\r\n")).Decode()
		if (err == nil) != (tc.reading != "") || err == nil && (card.Value(FieldSound) != tc.reading || card.Value(FieldBirthday) != "19920411") {
			t.Errorf("%s %q got %v %v", tc.version, tc.property, card, err)
		}
	}
}
