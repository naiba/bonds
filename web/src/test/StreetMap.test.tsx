import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { ConfigProvider, App as AntApp } from "antd";
import StreetMap from "@/components/StreetMap";

// jsdom has no layout, so every element measures 0×0 and Leaflet would request
// no tiles at all. Give elements a size so the map behaves as in a browser.
const sizeProperties = ["clientWidth", "clientHeight"] as const;
const originalSizes = sizeProperties.map((name) => Object.getOwnPropertyDescriptor(HTMLElement.prototype, name));
beforeAll(() => {
  Object.defineProperty(HTMLElement.prototype, "clientWidth", { configurable: true, get: () => 800 });
  Object.defineProperty(HTMLElement.prototype, "clientHeight", { configurable: true, get: () => 420 });
});
afterAll(() => {
  sizeProperties.forEach((name, index) => {
    const descriptor = originalSizes[index];
    if (descriptor) Object.defineProperty(HTMLElement.prototype, name, descriptor);
  });
});

const tileLayer = {
  url_template: "https://tiles.example.com/{z}/{x}/{y}.png",
  attribution: "© Example Tiles <b>contributors</b>",
};

const points = [
  {
    address_id: 1,
    latitude: 51.5007,
    longitude: -0.1246,
    city: "Example City",
    country: "United Kingdom",
    contacts: [
      { contact_id: "contact-ada", contact_name: "Ada Example" },
      { contact_id: "contact-bob", contact_name: "Bob Example" },
    ],
  },
];

function renderStreetMap(props: Partial<Parameters<typeof StreetMap>[0]> = {}) {
  return render(
    <ConfigProvider>
      <AntApp>
        <StreetMap points={points} tileLayer={tileLayer} {...props} />
      </AntApp>
    </ConfigProvider>,
  );
}

describe("StreetMap", () => {
  it("requests tiles from the configured template and shows its credit as text", async () => {
    const { container } = renderStreetMap();

    await waitFor(() => expect(container.querySelectorAll("img.leaflet-tile").length).toBeGreaterThan(0));
    const tileSources = [...container.querySelectorAll<HTMLImageElement>("img.leaflet-tile")].map((tile) => tile.src);
    expect(tileSources.every((source) => /^https:\/\/tiles\.example\.com\/\d+\/\d+\/\d+\.png$/.test(source))).toBe(true);

    const credit = container.querySelector(".leaflet-control-attribution");
    expect(credit?.textContent).toContain("© Example Tiles <b>contributors</b>");
    expect(credit?.querySelector("b")).toBeNull();
  });

  it("lists everyone at a pin and opens the chosen contact", async () => {
    const user = userEvent.setup();
    const onSelectContact = vi.fn();
    const { container } = renderStreetMap({ onSelectContact });

    const pin = await waitFor(() => {
      const marker = container.querySelector<HTMLElement>(".leaflet-marker-icon");
      expect(marker).not.toBeNull();
      return marker!;
    });
    fireEvent.click(pin);

    expect(await screen.findByText("Example City, United Kingdom")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Bob Example" })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Ada Example" }));
    expect(onSelectContact).toHaveBeenCalledWith("contact-ada");
  });

  it("clusters nearby pins instead of stacking them", async () => {
    const neighbours = Array.from({ length: 10 }, (_, index) => ({
      address_id: index + 1,
      latitude: 51.5 + index * 0.0001,
      longitude: -0.12,
      city: "Example City",
      country: "United Kingdom",
      contacts: [{ contact_id: `contact-${index}`, contact_name: `Neighbour ${index}` }],
    }));
    const { container } = renderStreetMap({ points: neighbours });

    // Ten pins a few metres apart: one cluster labelled with the count.
    await waitFor(() => expect(container.querySelector(".marker-cluster")?.textContent).toBe("10"));
  });

  it("reports unreachable tiles once so the page can fall back", async () => {
    const onTilesUnavailable = vi.fn();
    const { container } = renderStreetMap({ onTilesUnavailable });

    await waitFor(() => expect(container.querySelectorAll("img.leaflet-tile").length).toBeGreaterThanOrEqual(4));
    container.querySelectorAll("img.leaflet-tile").forEach((tile) => fireEvent.error(tile));

    await waitFor(() => expect(onTilesUnavailable).toHaveBeenCalledTimes(1));
  });

  it("keeps the street map when some tiles load and others fail", async () => {
    const onTilesUnavailable = vi.fn();
    const { container } = renderStreetMap({ onTilesUnavailable });

    await waitFor(() => expect(container.querySelectorAll("img.leaflet-tile").length).toBeGreaterThanOrEqual(5));
    const [firstTile, ...otherTiles] = container.querySelectorAll("img.leaflet-tile");
    fireEvent.load(firstTile);
    otherTiles.forEach((tile) => fireEvent.error(tile));

    expect(onTilesUnavailable).not.toHaveBeenCalled();
  });
});
