package vcard

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func TestSnapshotPreservesDecodedFields(t *testing.T) {
	card, err := NewDecoder(strings.NewReader("BEGIN:VCARD\r\nVERSION:2.1\r\nN:Family;Given\\,name,Other;;;\r\nFN;CHARSET=ISO-8859-1;ENCODING=QUOTED-PRINTABLE:Andr=E9\r\nitem.ORG:One\\;Two;Unit\r\nEND:VCARD\r\n")).Decode()
	if err != nil {
		t.Fatal(err)
	}
	card.AddValue(FieldVersion, "4.0")
	var data bytes.Buffer
	if err := WriteSnapshot(&data, card); err != nil {
		t.Fatal(err)
	}
	restored, err := ReadSnapshot(&data)
	if err != nil || !reflect.DeepEqual(card, restored) {
		t.Fatalf("lost decoded card semantics: %v", err)
	}
	if _, err := ReadSnapshot(&data); err == nil {
		t.Error("accepted missing card")
	}
}
