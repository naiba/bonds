package services

import (
	"errors"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/testutil"
)

func setupAddressTest(t *testing.T) (*AddressService, string, string) {
	t.Helper()
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	authSvc := NewAuthService(db, cfg)
	vaultSvc := NewVaultService(db)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Test",
		LastName:  "User",
		Email:     "address-test@example.com",
		Password:  "password123",
	}, "en")
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	vault, err := vaultSvc.CreateVault(resp.User.AccountID, resp.User.ID, dto.CreateVaultRequest{Name: "Test Vault"}, "en")
	if err != nil {
		t.Fatalf("CreateVault failed: %v", err)
	}

	contactSvc := NewContactService(db)
	contact, err := contactSvc.CreateContact(vault.ID, resp.User.ID, dto.CreateContactRequest{FirstName: "John"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	return NewAddressService(db), contact.ID, vault.ID
}

func TestCreateAddress(t *testing.T) {
	svc, contactID, vaultID := setupAddressTest(t)

	address, err := svc.Create(contactID, vaultID, dto.CreateAddressRequest{
		Line1:   "123 Main St",
		City:    "Springfield",
		Country: "US",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if address.Line1 != "123 Main St" {
		t.Errorf("Expected line1 '123 Main St', got '%s'", address.Line1)
	}
	if address.City != "Springfield" {
		t.Errorf("Expected city 'Springfield', got '%s'", address.City)
	}
	if address.Country != "US" {
		t.Errorf("Expected country 'US', got '%s'", address.Country)
	}
	if address.VaultID != vaultID {
		t.Errorf("Expected vault_id '%s', got '%s'", vaultID, address.VaultID)
	}
	if address.ID == 0 {
		t.Error("Expected address ID to be non-zero")
	}
}

func TestListAddresses(t *testing.T) {
	svc, contactID, vaultID := setupAddressTest(t)

	_, err := svc.Create(contactID, vaultID, dto.CreateAddressRequest{Line1: "Address 1"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	_, err = svc.Create(contactID, vaultID, dto.CreateAddressRequest{Line1: "Address 2"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	addresses, err := svc.List(contactID, vaultID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(addresses) != 2 {
		t.Errorf("Expected 2 addresses, got %d", len(addresses))
	}
}

func TestUpdateAddress(t *testing.T) {
	svc, contactID, vaultID := setupAddressTest(t)

	created, err := svc.Create(contactID, vaultID, dto.CreateAddressRequest{
		Line1: "Original",
		City:  "OldCity",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	updated, err := svc.Update(created.ID, contactID, vaultID, dto.UpdateAddressRequest{
		Line1: "Updated",
		City:  "NewCity",
	})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if updated.Line1 != "Updated" {
		t.Errorf("Expected line1 'Updated', got '%s'", updated.Line1)
	}
	if updated.City != "NewCity" {
		t.Errorf("Expected city 'NewCity', got '%s'", updated.City)
	}
}

func TestDeleteAddress(t *testing.T) {
	svc, contactID, vaultID := setupAddressTest(t)

	created, err := svc.Create(contactID, vaultID, dto.CreateAddressRequest{Line1: "To delete"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	if err := svc.Delete(created.ID, contactID, vaultID); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	addresses, err := svc.List(contactID, vaultID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(addresses) != 0 {
		t.Errorf("Expected 0 addresses after delete, got %d", len(addresses))
	}
}

func TestAddressTimeline(t *testing.T) {
	svc, contactID, vaultID := setupAddressTest(t)

	from := time.Date(2024, 9, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2025, 8, 31, 0, 0, 0, 0, time.UTC)

	// Create with date_to set; service should auto-flip is_past_address.
	addr, err := svc.Create(contactID, vaultID, dto.CreateAddressRequest{
		Line1:    "10 rue François Mouthon",
		City:     "Paris",
		Country:  "FR",
		DateFrom: &from,
		DateTo:   &to,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if !addr.IsPastAddress {
		t.Errorf("DateTo set should auto-flip IsPastAddress=true, got false")
	}
	if addr.DateFrom == nil || !addr.DateFrom.Equal(from) {
		t.Errorf("DateFrom not round-tripped: got %v, want %v", addr.DateFrom, from)
	}
	if addr.DateTo == nil || !addr.DateTo.Equal(to) {
		t.Errorf("DateTo not round-tripped: got %v, want %v", addr.DateTo, to)
	}

	// List should return the same dates.
	all, err := svc.List(contactID, vaultID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("expected 1 address, got %d", len(all))
	}
	if all[0].DateFrom == nil || !all[0].DateFrom.Equal(from) {
		t.Errorf("List lost DateFrom")
	}

	// Current address (no DateTo): IsPastAddress stays false.
	current, err := svc.Create(contactID, vaultID, dto.CreateAddressRequest{
		Line1:    "Malet Street",
		City:     "London",
		Country:  "GB",
		DateFrom: &to, // moved here when she left Paris
	})
	if err != nil {
		t.Fatalf("Create current failed: %v", err)
	}
	if current.IsPastAddress {
		t.Errorf("DateTo nil should leave IsPastAddress=false (default), got true")
	}
	if current.DateTo != nil {
		t.Errorf("Expected DateTo nil for current address, got %v", current.DateTo)
	}

	// Update: setting DateTo should also flip IsPastAddress on existing rows.
	end := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)
	updated, err := svc.Update(current.ID, contactID, vaultID, dto.UpdateAddressRequest{
		Line1:   "Malet Street",
		City:    "London",
		Country: "GB",
		DateTo:  &end,
	})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if !updated.IsPastAddress {
		t.Errorf("Setting DateTo on update should flip IsPastAddress=true")
	}
}

func TestAddressNotFound(t *testing.T) {
	svc, contactID, vaultID := setupAddressTest(t)

	_, err := svc.Update(9999, contactID, vaultID, dto.UpdateAddressRequest{Line1: "nope"})
	if err != ErrAddressNotFound {
		t.Errorf("Expected ErrAddressNotFound, got %v", err)
	}

	err = svc.Delete(9999, contactID, vaultID)
	if err != ErrAddressNotFound {
		t.Errorf("Expected ErrAddressNotFound, got %v", err)
	}
}

// Issue #332: only a rough location is often known, so every address part is
// optional; an address with no text at all still carries no information.
func TestCreateAddressAcceptsPartialAddress(t *testing.T) {
	svc, contactID, vaultID := setupAddressTest(t)

	address, err := svc.Create(contactID, vaultID, dto.CreateAddressRequest{City: "Hamburg"})
	if err != nil {
		t.Fatalf("Create with only a city failed: %v", err)
	}
	if address.City != "Hamburg" || address.Line1 != "" || address.Country != "" {
		t.Fatalf("expected only city to be stored, got line1=%q city=%q country=%q", address.Line1, address.City, address.Country)
	}

	countryOnly, err := svc.Create(contactID, vaultID, dto.CreateAddressRequest{Country: "Austria"})
	if err != nil {
		t.Fatalf("Create with only a country failed: %v", err)
	}
	if countryOnly.Country != "Austria" || countryOnly.City != "" {
		t.Fatalf("expected only country to be stored, got city=%q country=%q", countryOnly.City, countryOnly.Country)
	}
}

func TestCreateAddressRejectsEmptyAddress(t *testing.T) {
	svc, contactID, vaultID := setupAddressTest(t)

	_, err := svc.Create(contactID, vaultID, dto.CreateAddressRequest{Line1: "  ", City: "\t"})
	if !errors.Is(err, ErrAddressEmpty) {
		t.Fatalf("expected ErrAddressEmpty, got %v", err)
	}
	addresses, err := svc.List(contactID, vaultID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(addresses) != 0 {
		t.Fatalf("expected no address to be stored, got %d", len(addresses))
	}
}

func TestUpdateAddressRejectsClearingEveryField(t *testing.T) {
	svc, contactID, vaultID := setupAddressTest(t)

	created, err := svc.Create(contactID, vaultID, dto.CreateAddressRequest{City: "Hamburg"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if _, err := svc.Update(created.ID, contactID, vaultID, dto.UpdateAddressRequest{}); !errors.Is(err, ErrAddressEmpty) {
		t.Fatalf("expected ErrAddressEmpty, got %v", err)
	}
	updated, err := svc.Update(created.ID, contactID, vaultID, dto.UpdateAddressRequest{Country: "Germany"})
	if err != nil {
		t.Fatalf("Update to only a country failed: %v", err)
	}
	if updated.Country != "Germany" || updated.City != "" {
		t.Fatalf("expected only country after update, got city=%q country=%q", updated.City, updated.Country)
	}
}
