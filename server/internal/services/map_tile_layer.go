package services

import (
	"errors"
	"net/url"
	"regexp"
	"strings"

	"github.com/naiba/bonds/internal/dto"
)

// Settings for the optional street map on the vault reports page. The tile URL
// is empty by default: drawing street tiles makes the reader's browser fetch
// images from a third party, so an operator has to choose that explicitly.
const (
	MapTileURLSettingKey         = "map.tile_url"
	MapTileAttributionSettingKey = "map.tile_attribution"
)

var ErrInvalidMapTileURL = errors.New("invalid map tile url")

// leafletPlaceholder matches Leaflet template variables such as {s}, {z} or {r}.
var leafletPlaceholder = regexp.MustCompile(`\{[A-Za-z_-]+\}`)

// ValidateMapTileURL accepts an empty value (tiles off) or an http(s) XYZ
// template containing {z}, {x} and {y}. Leaflet also expands {s} (subdomain)
// in the host and {r} in the path.
func ValidateMapTileURL(template string) error {
	template = strings.TrimSpace(template)
	if template == "" {
		return nil
	}
	for _, placeholder := range []string{"{z}", "{x}", "{y}"} {
		if !strings.Contains(template, placeholder) {
			return ErrInvalidMapTileURL
		}
	}
	// url.Parse rejects "{" in a host name, so "https://{s}.tile..." failed even
	// though providers document it. Placeholders are replaced with a plain
	// letter before parsing; only the scheme and host shape are checked.
	parsed, err := url.Parse(leafletPlaceholder.ReplaceAllString(template, "a"))
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return ErrInvalidMapTileURL
	}
	return nil
}

// MapTileLayer returns the configured street map tile source, or nil when the
// operator has not opted in. A stored value that is not a usable template
// (written before validation existed, or directly into the database) also
// returns nil, so the page keeps the country map instead of a broken one.
func MapTileLayer(settings *SystemSettingService) *dto.MapTileLayer {
	template := strings.TrimSpace(settings.GetWithDefault(MapTileURLSettingKey, ""))
	if template == "" || ValidateMapTileURL(template) != nil {
		return nil
	}
	return &dto.MapTileLayer{
		URLTemplate: template,
		Attribution: strings.TrimSpace(settings.GetWithDefault(MapTileAttributionSettingKey, "")),
	}
}
