package mcp

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/labstack/echo/v5"
)

// The address task tools must forward the coordinates the REST route already
// accepts, and update_address must merge into the stored record instead of
// blanking the fields the caller left out (issue #327).
func TestAddressToolsForwardCoordinatesAndMergeOnUpdate(t *testing.T) {
	e := echo.New()
	var posted, putBody map[string]interface{}
	e.POST("/api/vaults/:vault_id/contacts/:contact_id/addresses", func(c *echo.Context) error {
		if err := json.NewDecoder(c.Request().Body).Decode(&posted); err != nil {
			t.Fatalf("decode create body: %v", err)
		}
		posted["id"] = float64(7)
		return c.JSON(http.StatusOK, map[string]interface{}{"data": posted})
	})
	e.GET("/api/vaults/:vault_id/contacts/:contact_id/addresses", func(c *echo.Context) error {
		return c.JSON(http.StatusOK, map[string]interface{}{"data": []map[string]interface{}{{
			"id": 7, "line_1": "Rua A", "line_2": "", "city": "Lisbon", "province": "",
			"postal_code": "1100-148", "country": "PT", "latitude": 38.7223, "longitude": -9.1393,
		}}})
	})
	e.PUT("/api/vaults/:vault_id/contacts/:contact_id/addresses/:id", func(c *echo.Context) error {
		if err := json.NewDecoder(c.Request().Body).Decode(&putBody); err != nil {
			t.Fatalf("decode update body: %v", err)
		}
		return c.JSON(http.StatusOK, map[string]interface{}{"data": putBody})
	})

	tools := &ContactTools{executor: NewActionExecutor(e, nil)}

	created, ok := tools.Call("add_address", json.RawMessage(`{
		"vault_id": "v1", "contact_id": "c1", "city": "Lisbon", "country": "PT",
		"latitude": 38.7223, "longitude": -9.1393
	}`), "user", "Bearer token")
	if !ok {
		t.Fatal("add_address is not a task tool")
	}
	if created.IsError {
		t.Fatalf("add_address failed: %+v", created)
	}
	if posted["latitude"] != 38.7223 || posted["longitude"] != -9.1393 {
		t.Fatalf("add_address dropped the coordinates: latitude=%v longitude=%v", posted["latitude"], posted["longitude"])
	}

	updated, ok := tools.Call("update_address", json.RawMessage(`{
		"vault_id": "v1", "contact_id": "c1", "address_id": 7, "city": "Porto",
		"latitude": 41.1579, "longitude": -8.6291
	}`), "user", "Bearer token")
	if !ok {
		t.Fatal("update_address is not a task tool")
	}
	if updated.IsError {
		t.Fatalf("update_address failed: %+v", updated)
	}
	if putBody["latitude"] != 41.1579 || putBody["longitude"] != -8.6291 {
		t.Fatalf("update_address did not move the pin: latitude=%v longitude=%v", putBody["latitude"], putBody["longitude"])
	}
	if putBody["city"] != "Porto" {
		t.Fatalf("update_address did not change the city: %v", putBody["city"])
	}
	if putBody["country"] != "PT" || putBody["postal_code"] != "1100-148" || putBody["line_1"] != "Rua A" {
		t.Fatalf("update_address blanked the fields it was not given: %+v", putBody)
	}
}
