package handlers_test

import (
	"encoding/json"
	"net/http"
	"testing"
)

type mapTileLayerReport struct {
	GeocodedCount int `json:"geocoded_count"`
	TileLayer     *struct {
		URLTemplate string `json:"url_template"`
		Attribution string `json:"attribution"`
	} `json:"tile_layer"`
}

func fetchMapTileLayerReport(t *testing.T, ts *testServer, vaultID, token string) mapTileLayerReport {
	t.Helper()
	rec := ts.doRequest(http.MethodGet, "/api/vaults/"+vaultID+"/reports/map", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("map report: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var report mapTileLayerReport
	if err := json.Unmarshal(parseResponse(t, rec).Data, &report); err != nil {
		t.Fatalf("parse map report: %v", err)
	}
	return report
}

func TestMapReportTileLayerIsOptIn(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "map-tiles-admin@example.com")
	vault := ts.createTestVault(t, token, "Street Map Vault")
	contact := ts.createTestContact(t, token, vault.ID, "Street Contact")

	// Without coordinates there is nothing to draw on tiles, so the layer is not offered.
	rec := ts.doRequest(http.MethodPut, "/api/admin/settings",
		`{"settings":[{"key":"map.tile_url","value":"https://tiles.example.com/{z}/{x}/{y}.png"}]}`, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("save tile url: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if report := fetchMapTileLayerReport(t, ts, vault.ID, token); report.TileLayer != nil {
		t.Fatalf("vault without coordinates must not get a tile layer, got %+v", report.TileLayer)
	}

	rec = ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/addresses",
		`{"line_1":"Synthetic Street","city":"Example City","country":"United Kingdom","latitude":51.5,"longitude":-0.12}`,
		token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create address: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	// Clearing the URL turns tiles off: the default must keep every request in the browser.
	rec = ts.doRequest(http.MethodPut, "/api/admin/settings", `{"settings":[{"key":"map.tile_url","value":""}]}`, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear tile url: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	report := fetchMapTileLayerReport(t, ts, vault.ID, token)
	if report.GeocodedCount != 1 || report.TileLayer != nil {
		t.Fatalf("tiles must be off when no URL is configured, got %+v", report)
	}

	rec = ts.doRequest(http.MethodPut, "/api/admin/settings",
		`{"settings":[{"key":"map.tile_url","value":" https://tiles.example.com/{z}/{x}/{y}.png "},{"key":"map.tile_attribution","value":"© Example Tiles"}]}`,
		token)
	if rec.Code != http.StatusOK {
		t.Fatalf("save tile settings: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	report = fetchMapTileLayerReport(t, ts, vault.ID, token)
	if report.TileLayer == nil {
		t.Fatal("a configured tile URL must be returned with the map report")
	}
	if report.TileLayer.URLTemplate != "https://tiles.example.com/{z}/{x}/{y}.png" || report.TileLayer.Attribution != "© Example Tiles" {
		t.Fatalf("unexpected tile layer %+v", *report.TileLayer)
	}
}

// Provider templates put Leaflet placeholders in the host ({s} subdomains) and
// path ({r} retina suffix). These must be accepted and returned unchanged.
func TestMapReportAcceptsLeafletPlaceholderTemplates(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "map-tiles-subdomains@example.com")
	vault := ts.createTestVault(t, token, "Subdomain Tiles Vault")
	contact := ts.createTestContact(t, token, vault.ID, "Subdomain Contact")
	rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/addresses",
		`{"line_1":"Synthetic Street","city":"Example City","country":"United Kingdom","latitude":51.5,"longitude":-0.12}`,
		token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create address: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	for _, template := range []string{
		"https://{s}.tile.example.com/{z}/{x}/{y}.png",
		"https://{s}.basemaps.example.com/light_all/{z}/{x}/{y}{r}.png",
	} {
		body, _ := json.Marshal(map[string]any{"settings": []map[string]string{{"key": "map.tile_url", "value": template}}})
		rec := ts.doRequest(http.MethodPut, "/api/admin/settings", string(body), token)
		if rec.Code != http.StatusOK {
			t.Fatalf("tile url %q: expected 200, got %d: %s", template, rec.Code, rec.Body.String())
		}
		report := fetchMapTileLayerReport(t, ts, vault.ID, token)
		if report.TileLayer == nil || report.TileLayer.URLTemplate != template {
			t.Fatalf("tile url %q must be returned unchanged, got %+v", template, report.TileLayer)
		}
	}
}

func TestAdminSettingsRejectInvalidMapTileURL(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "map-tiles-invalid@example.com")

	for _, value := range []string{
		"https://tiles.example.com/tile.png",
		"javascript:alert(1)//{z}/{x}/{y}",
		"file:///tiles/{z}/{x}/{y}.png",
		"tiles.example.com/{z}/{x}/{y}.png",
	} {
		body, _ := json.Marshal(map[string]any{"settings": []map[string]string{{"key": "map.tile_url", "value": value}}})
		rec := ts.doRequest(http.MethodPut, "/api/admin/settings", string(body), token)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("tile url %q: expected 400, got %d: %s", value, rec.Code, rec.Body.String())
		}
	}

	rec := ts.doRequest(http.MethodGet, "/api/admin/settings", "", token)
	var settings struct {
		Settings []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"settings"`
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &settings); err != nil {
		t.Fatalf("parse settings: %v", err)
	}
	for _, setting := range settings.Settings {
		if setting.Key == "map.tile_url" && setting.Value != "" {
			t.Fatalf("a rejected tile url must not be stored, got %q", setting.Value)
		}
	}
}

// Commercial tile templates carry an API key in the query string, so the admin
// API must mask the stored URL like other credentials. Saving the masked value
// back unchanged must keep the template instead of failing URL validation.
func TestAdminSettingsMaskMapTileURLAndKeepItOnRoundTrip(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "map-tiles-secret@example.com")
	vault := ts.createTestVault(t, token, "Tile Key Vault")
	contact := ts.createTestContact(t, token, vault.ID, "Tile Key Contact")
	rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/addresses",
		`{"line_1":"Synthetic Street","city":"Example City","country":"United Kingdom","latitude":51.5,"longitude":-0.12}`,
		token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create address: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	const keyedTemplate = "https://tiles.example.com/{z}/{x}/{y}.png?key=synthetic-tile-key"
	body, _ := json.Marshal(map[string]any{"settings": []map[string]string{{"key": "map.tile_url", "value": keyedTemplate}}})
	rec = ts.doRequest(http.MethodPut, "/api/admin/settings", string(body), token)
	if rec.Code != http.StatusOK {
		t.Fatalf("save keyed tile url: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodGet, "/api/admin/settings", "", token)
	var settings struct {
		Settings []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"settings"`
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &settings); err != nil {
		t.Fatalf("parse settings: %v", err)
	}
	maskedValue := ""
	for _, setting := range settings.Settings {
		if setting.Key == "map.tile_url" {
			maskedValue = setting.Value
		}
	}
	if maskedValue != "***" {
		t.Fatalf("admin settings must mask the tile url, got %q", maskedValue)
	}

	rec = ts.doRequest(http.MethodPut, "/api/admin/settings",
		`{"settings":[{"key":"map.tile_url","value":"***"},{"key":"map.tile_attribution","value":"© Example Tiles"}]}`, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("round-trip masked tile url: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	report := fetchMapTileLayerReport(t, ts, vault.ID, token)
	if report.TileLayer == nil || report.TileLayer.URLTemplate != keyedTemplate || report.TileLayer.Attribution != "© Example Tiles" {
		t.Fatalf("masked round-trip must keep the stored tile url, got %+v", report.TileLayer)
	}
}
