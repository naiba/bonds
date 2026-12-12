import { useEffect, useRef } from "react";
// leaflet.markercluster extends the Leaflet object in place, so Leaflet is
// imported as that object rather than as a namespace snapshot.
import L from "leaflet";
import "leaflet.markercluster";
import "leaflet/dist/leaflet.css";
import "leaflet.markercluster/dist/MarkerCluster.css";
import "leaflet.markercluster/dist/MarkerCluster.Default.css";
import { Typography, theme } from "antd";
import { useTranslation } from "react-i18next";
import type { AddressAttribution, MapPoint, MapTileLayer } from "@/api";
import { fitTargets } from "@/components/mapProjection";

const { Text } = Typography;

/**
 * Errors tolerated before the tile source is treated as unreachable. One
 * missing tile is normal (the edge of a provider's coverage); a run of
 * failures with nothing loaded means the endpoint is down or blocked.
 */
const TILE_FAILURES_BEFORE_FALLBACK = 4;

/** Closest zoom used when framing pins; tiles past this show single buildings. */
const FRAMING_MAX_ZOOM = 16;

type Props = {
  points: MapPoint[];
  tileLayer: MapTileLayer;
  /** Credits for the geocoded coordinates, shown with the tile credit. */
  attribution?: AddressAttribution[];
  height?: number;
  onSelectContact?: (contactId: string) => void;
  /** Called once when no tile could be loaded, so the page can fall back. */
  onTilesUnavailable?: () => void;
};

function escapeHtml(value: string): string {
  const element = document.createElement("span");
  element.textContent = value;
  return element.innerHTML;
}

export default function StreetMap({
  points,
  tileLayer,
  attribution = [],
  height = 420,
  onSelectContact,
  onTilesUnavailable,
}: Props) {
  const { t } = useTranslation();
  const { token } = theme.useToken();
  const containerRef = useRef<HTMLDivElement>(null);
  // The map is built once per data change. The callbacks come from a parent
  // that re-renders freely, so they are read through a ref instead of being
  // effect dependencies that would rebuild the map and lose the reader's view.
  const callbacksRef = useRef({ onSelectContact, onTilesUnavailable });
  useEffect(() => {
    callbacksRef.current = { onSelectContact, onTilesUnavailable };
  });

  useEffect(() => {
    const container = containerRef.current;
    if (!container) return;

    const map = L.map(container, { worldCopyJump: true });
    map.attributionControl.setPrefix(false);

    // The attribution control renders HTML; the admin-entered credit is text.
    const tiles = L.tileLayer(tileLayer.url_template ?? "", {
      maxZoom: 19,
      attribution: escapeHtml(tileLayer.attribution ?? ""),
    });
    let loadedTiles = 0;
    let failedTiles = 0;
    let reportedUnavailable = false;
    tiles.on("tileload", () => {
      loadedTiles += 1;
    });
    tiles.on("tileerror", () => {
      failedTiles += 1;
      if (!reportedUnavailable && loadedTiles === 0 && failedTiles >= TILE_FAILURES_BEFORE_FALLBACK) {
        reportedUnavailable = true;
        callbacksRef.current.onTilesUnavailable?.();
      }
    });
    tiles.addTo(map);

    const pinIcon = L.divIcon({
      className: "",
      iconSize: [16, 16],
      html: `<span style="display:block;width:16px;height:16px;border-radius:50%;background:${token.colorInfo};border:2px solid ${token.colorBgContainer};box-sizing:border-box"></span>`,
    });

    // Nearby pins collapse into a counted cluster until the reader zooms in, so
    // a street with ten households stays readable at city zoom.
    const clusters = L.markerClusterGroup();
    for (const point of points) {
      const marker = L.marker([point.latitude ?? 0, point.longitude ?? 0], { icon: pinIcon });
      const popup = document.createElement("div");
      const place = document.createElement("strong");
      place.textContent = [point.city, point.country].filter(Boolean).join(", ");
      popup.appendChild(place);
      for (const contact of point.contacts ?? []) {
        const contactId = contact.contact_id;
        const link = document.createElement("button");
        link.type = "button";
        link.textContent = contact.contact_name ?? "";
        link.style.cssText = `display:block;padding:2px 0;border:0;background:none;cursor:pointer;color:${token.colorLink};font:inherit;text-align:left`;
        link.addEventListener("click", () => {
          if (contactId) callbacksRef.current.onSelectContact?.(contactId);
        });
        popup.appendChild(link);
      }
      marker.bindPopup(popup);
      clusters.addLayer(marker);
    }
    clusters.addTo(map);

    // Frame where people actually are; a single mis-geocoded address on another
    // continent must not zoom the view out to the whole world.
    const framed = fitTargets(points.map((point) => ({ latitude: point.latitude ?? 0, longitude: point.longitude ?? 0 })));
    map.fitBounds(
      L.latLngBounds(framed.map((point) => [point.latitude, point.longitude] as [number, number])),
      { padding: [24, 24], maxZoom: FRAMING_MAX_ZOOM },
    );

    return () => {
      map.remove();
    };
  }, [points, tileLayer.url_template, tileLayer.attribution, token.colorInfo, token.colorBgContainer, token.colorLink]);

  return (
    <div>
      <div
        ref={containerRef}
        role="region"
        aria-label={t("vault.reports.map.street_aria_label")}
        style={{ width: "100%", height, borderRadius: token.borderRadiusLG, zIndex: 0 }}
      />
      <Text type="secondary" style={{ fontSize: 12, display: "block", marginTop: 8 }}>
        {t("vault.reports.map.street_hint")} {attribution.map((credit, index) => (
          <span key={credit.url}>
            {index > 0 && " · "}
            <a href={credit.url} target="_blank" rel="noopener noreferrer">
              {credit.label}
            </a>
          </span>
        ))}
      </Text>
    </div>
  );
}
