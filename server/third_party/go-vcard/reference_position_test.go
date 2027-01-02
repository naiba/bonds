package vcard

import (
	"strings"
	"testing"
)

// A property ignored by the address book can still invalidate the whole
// replacement. Check wire spelling as well as matching encoder/decoder output.
func TestReferencePositions(t *testing.T) {
	for _, tc := range []struct {
		version, line string
		valid         bool
	}{
		{"4.0", "item7.ORG-DIRECTORY:https://directory.example.org:8x43/a,b;c", false},
		{"4.0", "item7.ORG-DIRECTORY:https://directory.example.org:8443/a,b;c", true},
		{"4.0", "ORG-DIRECTORY;VALUE=text:https://example.org/%3Z", false},
		{"4.0", "ORG-DIRECTORY;VALUE=uri;VALUE=uri:https://example.org/", false},
		{"4.0", "ORG-DIRECTORY;VALUE=uri:https://example.org/%3Z", false},
		{"3.0", "ORG-DIRECTORY:https://example.org/%3Z", true},
		{"4.0", "SOUND:cid:desk.%22a%40b%20c%5C%22d%22.part+tag%40example.org", true},
		{"4.0", "SOUND:cid:desk.%22open%40example.org", false},
		{"4.0", "SOUND:cid:%22a%5C", false},
		{"4.0", "SOUND:cid:%22a%22%40b%40example.org", false},
		{"4.0", "SOUND:cid:desk..%22a%22%40example.org", false},
		{"4.0", "SOUND:cid:%22a%22%40", false},
		{"4.0", "SOUND:cid:%22a%22%40%5BIPv6:127.0.0.1%5D", false},
		{"4.0", "SOUND:cid:%22a%22%40%5BIPv6:fe80::1%25en0%5D", false},
		{"4.0", "SOUND:cid:%22a%22%2540example.org", false},
		{"4.0", "SOUND:cid:%22a%5C%0A%22%40example.org", false},
		{"2.1", "PHOTO;VALUE=CONTENT-ID:<voice%40example.org>", false},
		{"2.1", "PHOTO;VALUE=CID:cid:%22a,b%22%40example.org", true},
		{"2.1", "SOUND;VALUE=CID:<desk.\",bad@example.org>", false},
		{"2.1", "LOGO;VALUE=CONTENT-ID:<desk.\"a@b, c\\\"d\\\\x\"@example.org>", true},
		{"4.0", "item1.CLIENTPIDMAP:7;https://cal.example.org/a;b?x=%2G", false},
		{"4.0", "item1.CLIENTPIDMAP:7;https://cal.example.org/a;b,c?x=%2F", true},
		{"4.0", "item8.CONTACT-URI:https://contact.example.org/form%ZZ", false},
		{"4.0", "item8.CONTACT-URI:https://contact.example.org/form%25", true},
		{"4.0", "SOCIALPROFILE;SERVICE-TYPE=Mastodon:https://example.org/@river%ZZ", false},
		{"4.0", "SOCIALPROFILE;SERVICE-TYPE=Mastodon:https://example.org/@river%25", true},
		{"4.0", "item4.NOTE;AUTHOR=\"https://directory.example.org/a,b%ZZ\":Reviewed", false},
		{"4.0", "item4.NOTE;AUTHOR=\"https://directory.example.org/a,b%25\":Reviewed", true},
		{"4.0", "SOCIALPROFILE;SERVICE-TYPE=Mastodon;VALUE=text:River%ZZ", true},
		{"4.0", "CONTACT-URI;VALUE=text:River%ZZ", false},
		{"4.0", "X-SOCIALPROFILE:River%ZZ", true},
		{"3.0", "NOTE;AUTHOR=River:Review%ZZ", true},
		{"4.0", "CLIENTPIDMAP:1", false},
		{"4.0", "CLIENTPIDMAP:1\\;https://cal.example.org/", false},
		{"4.0", "CLIENTPIDMAP:;https://cal.example.org/", false},
		{"4.0", "CLIENTPIDMAP:1;", false},
		{"4.0", "CLIENTPIDMAP;VALUE=text:1;https://example.org/%ZZ", false},
		{"4.0", "item2.ADR;GEO=\"geo:40.1,5.2;u=1;ref=x%2G\":;;River;Forest;;;", false},
		{"4.0", "ADR;GEO=\"geo:40,5\",\"geo:41,5%ZZ\":;;;;;;", false},
		{"4.0", "item2.ADR;GEO=\"geo:40.1,5.2;u=1;ref=x%2F\":;;River;Forest;;;", true},
		{"3.0", "GEO:40.1;5.2", true},
		{"3.0", "UID:Desk: Spring 17", true},
		{"4.0", "UID;VALUE=text:Desk: Spring 17", true},
		{"4.0", "UID;VALUE=uri:https://example.org/%ZZ", false},
		{"4.0", "NOTE:Desk: %ZZ", true},
		{"4.0", "RELATED;VALUE=text:Desk: %ZZ", true},
		{"4.0", "X-UNKNOWN:Desk: %ZZ", true},
		{"4.0", "LOGO:cid:Voice+tag%40%5BiPv6%3A2001%3Adb8%3A%3Ab%5D", true},
		{"2.1", "PHOTO;VALUE=CONTENT-ID:<Voice+tag@[iPv6:2001:db8::b]>", true},
	} {
		t.Run(tc.line, func(t *testing.T) { checkReferencePosition(t, tc.version, tc.line, tc.valid) })
	}
	for _, key := range []string{"CALURI", "CALADRURI", "FBURL", "CAPURI"} {
		t.Run(key, func(t *testing.T) {
			checkReferencePosition(t, "3.0", key+":https://example.org/x,y%4", false)
			checkReferencePosition(t, "3.0", key+":https://example.org/x,y%41", true)
		})
	}
}

func checkReferencePosition(t *testing.T, version, line string, valid bool) {
	t.Helper()
	wire := "BEGIN:VCARD\r\nVERSION:" + version + "\r\n" + line + "\r\nEND:VCARD\r\n"
	card, err := NewDecoder(strings.NewReader(wire)).Decode()
	if (err == nil) != valid {
		t.Fatalf("line %q valid=%t err=%v", line, valid, err)
	}
	if !valid {
		return
	}
	var out strings.Builder
	if err := NewEncoder(&out).Encode(card); err != nil || out.String() != wire {
		t.Fatalf("changed reference %q -> %q: %v", wire, out.String(), err)
	}
	if _, err := NewDecoder(strings.NewReader(out.String())).Decode(); err != nil {
		t.Fatal(err)
	}
}
