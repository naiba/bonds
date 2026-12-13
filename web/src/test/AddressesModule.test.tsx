import { beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { App as AntApp, ConfigProvider } from "antd";
import { MemoryRouter } from "react-router-dom";
import AddressesModule from "@/pages/contact/modules/AddressesModule";
import type { Address } from "@/api";

beforeAll(() => {
  globalThis.ResizeObserver = class {
    observe() {}
    unobserve() {}
    disconnect() {}
  };
});

const mockAddresses: Address[] = [
  {
    id: 1,
    line_1: "123 Main St",
    line_2: "",
    city: "Paris",
    province: "",
    postal_code: "75001",
    country: "France",
    latitude: 48.8566,
    longitude: 2.3522,
    is_past_address: true,
    date_from: "2025-03-01T00:00:00Z",
    date_to: "2025-04-01T00:00:00Z",
    created_at: "2025-01-01T00:00:00Z",
    updated_at: "2025-01-01T00:00:00Z",
  },
];

const saveMutate = vi.hoisted(() => vi.fn());

vi.mock("@tanstack/react-query", () => ({
  useQuery: (opts: { queryKey: unknown[] }) => {
    const key = JSON.stringify(opts.queryKey);
    if (key.includes("preferences"))
      return { data: { date_format: "YYYY-MM-DD" } };
    return { data: mockAddresses, isLoading: false };
  },
  useMutation: () => ({ mutate: saveMutate, isPending: false }),
  useQueryClient: () => ({ invalidateQueries: vi.fn() }),
}));

function renderModule() {
  return render(
    <ConfigProvider>
      <AntApp>
        <MemoryRouter>
          <AddressesModule vaultId="v1" contactId="c1" />
        </MemoryRouter>
      </AntApp>
    </ConfigProvider>,
  );
}

describe("AddressesModule", () => {
  beforeEach(() => {
    saveMutate.mockReset();
  });

  it("formats address timeline dates with the user date preference", () => {
    renderModule();
    expect(screen.getByText("2025-03 → 2025-04")).toBeInTheDocument();
  });

  it("loads the OpenStreetMap embed only after the map button is clicked", async () => {
    const user = userEvent.setup();
    const { baseElement } = renderModule();

    expect(screen.queryByTitle("Map of address")).not.toBeInTheDocument();
    expect(
      baseElement.querySelector('img[src*="/addresses/"]'),
    ).not.toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "View map" }));

    const map = await screen.findByTitle("Map of address");
    const src = decodeURIComponent(map.getAttribute("src") ?? "");
    expect(src).toContain("openstreetmap.org/export/embed.html");
    expect(src).toContain("marker=48.8566,2.3522");

    await user.click(screen.getByRole("button", { name: "Close" }));
    await waitFor(() =>
      expect(screen.queryByTitle("Map of address")).not.toBeInTheDocument(),
    );
  });

  it("registers the hidden coordinate fields the lookup fills", async () => {
    // antd's onFinish only hands over REGISTERED fields. A picked suggestion
    // writes latitude/longitude with setFieldsValue, so without these two
    // hidden Form.Items the coordinates silently never reach the server —
    // which is exactly what happened before they existed.
    const { baseElement } = renderModule();
    fireEvent.click(screen.getByRole("button", { name: /add/i }));
    await screen.findByText(/address line 1/i);
    expect(baseElement.querySelector("#latitude")).not.toBeNull();
    expect(baseElement.querySelector("#longitude")).not.toBeNull();
  });

  // Issue #332: often only a rough location is known, so no single address
  // part is required — but a completely empty address is still refused.
  it("saves an address that only has a city", async () => {
    const user = userEvent.setup();
    renderModule();
    await user.click(screen.getByRole("button", { name: /add/i }));
    const dialog = await screen.findByRole("dialog");
    const cityInput = dialog.querySelector<HTMLInputElement>("#city");
    expect(cityInput).not.toBeNull();
    await user.type(cityInput!, "Hamburg");
    await user.click(screen.getByRole("button", { name: "OK" }));

    await waitFor(() => expect(saveMutate).toHaveBeenCalledTimes(1));
    const operation = saveMutate.mock.calls[0][0] as {
      values: { city?: string; line_1?: string; country?: string };
    };
    expect(operation.values.city).toBe("Hamburg");
    expect(operation.values.line_1 ?? "").toBe("");
    expect(operation.values.country ?? "").toBe("");
  });

  it("refuses to save an address without any field", async () => {
    const user = userEvent.setup();
    renderModule();
    await user.click(screen.getByRole("button", { name: /add/i }));
    const dialog = await screen.findByRole("dialog");
    const lineInput = dialog.querySelector<HTMLInputElement>("#line_1");
    expect(lineInput).not.toBeNull();
    await user.type(lineInput!, "   ");
    await user.click(screen.getByRole("button", { name: "OK" }));

    expect(
      await screen.findByText("Enter at least one address field."),
    ).toBeInTheDocument();
    expect(saveMutate).not.toHaveBeenCalled();
  });
});
