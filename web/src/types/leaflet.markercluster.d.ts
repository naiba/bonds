/// <reference types="leaflet.markercluster" />

// The plugin ships Leaflet 2 types. Use the Leaflet 1.9 declarations for its ESM export.
declare module "leaflet.markercluster" {
  export { MarkerClusterGroup } from "leaflet";
}
