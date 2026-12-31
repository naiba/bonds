package utils

import (
	"testing"

	"github.com/naiba/bonds/internal/models"
)

func TestNameTemplateWithoutMatchingField(t *testing.T) {
	const order = "%last_name%, %first_name% {nickname? (%nickname%)}"
	for _, tc := range []struct {
		order   string
		contact models.Contact
		want    string
	}{
		{order, models.Contact{MiddleName: new("Rose")}, "Rose"},
		{order, models.Contact{MiddleName: new("Rose"), Prefix: new("Dr"), Suffix: new("II")}, "Dr Rose II"},
		{order, models.Contact{Prefix: new("Dr")}, "Dr"},
		{order, models.Contact{}, "Unknown"},
		{"%nickname%", models.Contact{FirstName: new("Alice"), LastName: new("Smith")}, "Alice Smith"},
		{"%first_name%", models.Contact{Nickname: new("Leaf")}, "Leaf"},
		{"%first_name%", models.Contact{MaidenName: new("Grove")}, "Grove"},
		{order, models.Contact{FirstName: new("Alice"), LastName: new("Smith"), Nickname: new("Leaf")}, "Smith, Alice (Leaf)"},
		{"[%middle_name%]", models.Contact{MiddleName: new("Rose")}, "[Rose]"},
	} {
		if got := FormatContactName(tc.order, &tc.contact, "Unknown"); got != tc.want {
			t.Errorf("format %q got %q want %q", tc.order, got, tc.want)
		}
	}
}
