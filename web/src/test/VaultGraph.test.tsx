import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { useState } from "react";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { App as AntApp, ConfigProvider } from "antd";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import VaultGraph from "@/pages/vault/VaultGraph";
import NetworkGraph from "@/components/NetworkGraph";
import {
  vaultGraphQueryKey,
  vaultGraphURL,
} from "@/components/networkGraphQueryKey";
import type { VaultGraphFilters } from "@/components/networkGraphQueryKey";

const httpMocks = vi.hoisted(() => ({ get: vi.fn() }));

vi.mock("@/api", () => ({
  httpClient: { instance: { get: httpMocks.get } },
}));

vi.mock("react-router-dom", async () => {
  const actual = await vi.importActual("react-router-dom");
  return {
    ...(actual as object),
    useParams: () => ({ id: "vault-1" }),
  };
});

function renderWithProviders(ui: React.ReactNode) {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <ConfigProvider>
      <AntApp>
        <QueryClientProvider client={queryClient}>
          <MemoryRouter>{ui}</MemoryRouter>
        </QueryClientProvider>
      </AntApp>
    </ConfigProvider>,
  );
}

function graphResponse(overrides: Record<string, unknown> = {}) {
  return {
    data: {
      success: true,
      data: {
        nodes: [
          { id: "a", label: "Alice", is_center: false },
          { id: "b", label: "Bob", is_center: false },
        ],
        edges: [],
        components: 1,
        isolated_contacts: 0,
        external_relationships: 0,
        truncated: false,
        facets: [],
        filtered_out: 0,
        ...overrides,
      },
    },
  };
}

beforeEach(() => {
  httpMocks.get.mockReset();
});

describe("VaultGraph page", () => {
  it("reads the whole vault rather than one contact's component", async () => {
    httpMocks.get.mockResolvedValue(graphResponse());

    renderWithProviders(<VaultGraph />);

    await waitFor(() => expect(httpMocks.get).toHaveBeenCalled());
    expect(httpMocks.get).toHaveBeenCalledWith(
      "/vaults/vault-1/relationships/graph?limit=1000",
    );
    expect(await screen.findByText("2 contacts drawn")).toBeInTheDocument();
  });

  // A vault whose largest cluster alone exceeds the default is the case this
  // control exists for: without it the page shows a fraction and says so.
  it("re-asks the server when the reader raises the limit", async () => {
    httpMocks.get.mockResolvedValue(graphResponse({ truncated: true }));

    renderWithProviders(<VaultGraph />);
    await screen.findByText("2 contacts drawn");

    fireEvent.mouseDown(screen.getByRole("combobox"));
    fireEvent.click(await screen.findByTitle("2500 contacts"));

    await waitFor(() =>
      expect(httpMocks.get).toHaveBeenCalledWith(
        "/vaults/vault-1/relationships/graph?limit=2500",
      ),
    );
  });

  it("accounts for the contacts and relationships it left out", async () => {
    httpMocks.get.mockResolvedValue(
      graphResponse({
        components: 3,
        isolated_contacts: 7,
        external_relationships: 2,
        truncated: true,
      }),
    );

    renderWithProviders(<VaultGraph />);

    expect(await screen.findByText("3 separate clusters")).toBeInTheDocument();
    expect(
      screen.getByText("7 not shown, with no relationship inside this vault"),
    ).toBeInTheDocument();
    expect(
      screen.getByText("2 relationships lead outside this vault"),
    ).toBeInTheDocument();
    expect(
      screen.getByText(
        "Too large to draw in full; the smallest clusters were left out",
      ),
    ).toBeInTheDocument();
  });

  it("stays quiet about exclusions that did not happen", async () => {
    httpMocks.get.mockResolvedValue(graphResponse());

    renderWithProviders(<VaultGraph />);

    await screen.findByText("2 contacts drawn");
    expect(screen.queryByText(/not shown/)).not.toBeInTheDocument();
    expect(screen.queryByText(/lead outside/)).not.toBeInTheDocument();
    expect(screen.queryByText(/Too large/)).not.toBeInTheDocument();
    expect(screen.queryByText(/separate clusters/)).not.toBeInTheDocument();
  });

  // The page and the canvas are two components reading the same thing; keying
  // them identically is what keeps that to a single request.
  it("shares one request with the canvas it renders", async () => {
    httpMocks.get.mockResolvedValue(graphResponse());

    renderWithProviders(
      <>
        <VaultGraph />
        <NetworkGraph vaultId="vault-1" limit={1000} />
      </>,
    );

    await screen.findByText("2 contacts drawn");
    await waitFor(() => expect(httpMocks.get).toHaveBeenCalledTimes(1));
    expect(vaultGraphQueryKey("vault-1", 1000)).toEqual([
      "vaults",
      "vault-1",
      "graph",
      1000,
      "",
    ]);
  });
});

describe("NetworkGraph in vault mode", () => {
  it("calls the vault endpoint and shows the vault-specific empty state", async () => {
    httpMocks.get.mockResolvedValue({
      data: { success: true, data: { nodes: [], edges: [] } },
    });

    renderWithProviders(
      <NetworkGraph
        vaultId="vault-1"
        emptyDescription="Nothing related in here"
      />,
    );

    await waitFor(() =>
      expect(httpMocks.get).toHaveBeenCalledWith(
        "/vaults/vault-1/relationships/graph",
      ),
    );
    expect(
      await screen.findByText("Nothing related in here"),
    ).toBeInTheDocument();
  });

  it("still calls the per-contact endpoint when given a contact", async () => {
    httpMocks.get.mockResolvedValue({
      data: { success: true, data: { nodes: [], edges: [] } },
    });

    renderWithProviders(
      <NetworkGraph vaultId="vault-1" contactId="contact-9" />,
    );

    await waitFor(() =>
      expect(httpMocks.get).toHaveBeenCalledWith(
        "/vaults/vault-1/contacts/contact-9/relationships/graph",
      ),
    );
  });

  it("clears selected nodes and kinship when the graph query changes", async () => {
    httpMocks.get.mockImplementation((url: string) => {
      if (url.includes("/kinship/")) {
        return Promise.resolve({
          data: { success: true, data: { degree: 2, path: ["a", "b"] } },
        });
      }
      return Promise.resolve(graphResponse());
    });

    function Harness() {
      const [filters, setFilters] = useState<VaultGraphFilters>({});
      return (
        <>
          <button onClick={() => setFilters({ label: ["3"] })}>
            change graph
          </button>
          <NetworkGraph vaultId="vault-1" limit={1000} filters={filters} />
        </>
      );
    }

    const { container } = renderWithProviders(<Harness />);
    await screen.findByText("Click two nodes to calculate kinship");
    await waitFor(() =>
      expect(container.querySelectorAll("svg circle")).toHaveLength(2),
    );

    const circles = container.querySelectorAll("svg circle");
    fireEvent.click(circles[0]);
    fireEvent.click(circles[1]);
    expect(await screen.findByText("Kinship Degree: 2")).toBeInTheDocument();

    fireEvent.click(screen.getByText("change graph"));

    await waitFor(() =>
      expect(httpMocks.get).toHaveBeenCalledWith(
        "/vaults/vault-1/relationships/graph?limit=1000&label=3",
      ),
    );
    expect(screen.queryByText("Kinship Degree: 2")).not.toBeInTheDocument();
    expect(
      await screen.findByText("Click two nodes to calculate kinship"),
    ).toBeInTheDocument();
  });
});

// The server omits facets nothing in the vault carries, so a vault where
// nobody has a gender set must not be given a gender control to poke at.
describe("VaultGraph filtering", () => {
  const withFacets = () =>
    graphResponse({
      facets: [
        {
          key: "label",
          values: [
            { value: "3", label: "school", count: 12 },
            { value: "7", label: "family", count: 4 },
          ],
        },
      ],
    });

  it("offers a control only for the facets the vault carries", async () => {
    httpMocks.get.mockResolvedValue(withFacets());

    renderWithProviders(<VaultGraph />);

    expect(await screen.findByLabelText("Labels")).toBeInTheDocument();
    expect(screen.queryByLabelText("Gender")).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Groups")).not.toBeInTheDocument();
  });

  it("asks the server for the narrowed graph when a value is picked", async () => {
    httpMocks.get.mockResolvedValue(withFacets());

    renderWithProviders(<VaultGraph />);
    await screen.findByLabelText("Labels");

    fireEvent.mouseDown(screen.getByLabelText("Labels"));
    fireEvent.click(await screen.findByTitle("school (12)"));

    await waitFor(() =>
      expect(httpMocks.get).toHaveBeenCalledWith(
        "/vaults/vault-1/relationships/graph?limit=1000&label=3",
      ),
    );
  });

  it("accounts for the contacts the filter took off the canvas", async () => {
    httpMocks.get.mockResolvedValue(
      graphResponse({ facets: [], filtered_out: 9 }),
    );

    renderWithProviders(<VaultGraph />);

    expect(await screen.findByText("9 filtered out")).toBeInTheDocument();
  });

  it("stays quiet about a filter that excluded nobody", async () => {
    httpMocks.get.mockResolvedValue(graphResponse());

    renderWithProviders(<VaultGraph />);

    await screen.findByText("2 contacts drawn");
    expect(screen.queryByText(/filtered out/)).not.toBeInTheDocument();
  });
});

// Two selections made in a different order are the same graph, so they must be
// the same cache entry and the same request.
describe("vaultGraphQueryKey", () => {
  it("keys a selection the same however it was ordered", () => {
    expect(vaultGraphQueryKey("vault-1", 400, { label: ["7", "3"] })).toEqual(
      vaultGraphQueryKey("vault-1", 400, { label: ["3", "7"] }),
    );
  });

  it("keys different selections differently", () => {
    expect(vaultGraphQueryKey("vault-1", 400, { label: ["3"] })).not.toEqual(
      vaultGraphQueryKey("vault-1", 400, { group: ["3"] }),
    );
  });

  it("drops empty selections rather than sending them", () => {
    expect(vaultGraphURL("vault-1", 400, { label: [], group: [""] })).toBe(
      "/vaults/vault-1/relationships/graph?limit=400",
    );
  });
});

// The Fullscreen API is not in jsdom. These helpers stand in for a browser that
// supports it, and remove the stand-in after each test.
function installFullscreenSupport(
  request: (element: HTMLElement) => Promise<void>,
) {
  let fullscreenElement: Element | null = null;
  Object.defineProperty(document, "fullscreenEnabled", {
    configurable: true,
    get: () => true,
  });
  Object.defineProperty(document, "fullscreenElement", {
    configurable: true,
    get: () => fullscreenElement,
  });
  const enterFullscreen = (element: HTMLElement) => {
    fullscreenElement = element;
    document.dispatchEvent(new Event("fullscreenchange"));
  };
  const requestFullscreen = vi.fn(function (this: HTMLElement) {
    return request(this).then(enterFullscreen.bind(null, this));
  });
  Object.defineProperty(HTMLElement.prototype, "requestFullscreen", {
    configurable: true,
    value: requestFullscreen,
  });
  Object.defineProperty(document, "exitFullscreen", {
    configurable: true,
    value: vi.fn(() => {
      fullscreenElement = null;
      document.dispatchEvent(new Event("fullscreenchange"));
      return Promise.resolve();
    }),
  });
  return requestFullscreen;
}

function removeFullscreenSupport() {
  for (const key of [
    "fullscreenEnabled",
    "fullscreenElement",
    "exitFullscreen",
  ]) {
    Reflect.deleteProperty(document, key);
  }
  Reflect.deleteProperty(HTMLElement.prototype, "requestFullscreen");
}

describe("VaultGraph full screen", () => {
  afterEach(removeFullscreenSupport);

  // iPhone Safari has no Element.requestFullscreen; a button there would throw.
  it("offers no full screen button where the browser cannot go full screen", async () => {
    httpMocks.get.mockResolvedValue(graphResponse());

    renderWithProviders(<VaultGraph />);

    await screen.findByText("2 contacts drawn");
    expect(
      screen.queryByRole("button", { name: "Full screen" }),
    ).not.toBeInTheDocument();
  });

  // Only the full screen element and its descendants are painted. Dropdowns
  // portalled to document.body were invisible there.
  it("keeps dropdowns inside the full screen element", async () => {
    httpMocks.get.mockResolvedValue(graphResponse());
    const requestFullscreen = installFullscreenSupport(() => Promise.resolve());

    renderWithProviders(<VaultGraph />);
    await screen.findByText("2 contacts drawn");

    fireEvent.click(screen.getByRole("button", { name: "Full screen" }));
    expect(
      await screen.findByRole("button", { name: "Exit full screen" }),
    ).toBeInTheDocument();
    expect(requestFullscreen).toHaveBeenCalledTimes(1);

    const fullscreenElement = document.fullscreenElement;
    expect(fullscreenElement).not.toBeNull();
    fireEvent.mouseDown(screen.getByRole("combobox"));
    const option = await screen.findByTitle("2500 contacts");
    expect(fullscreenElement!.contains(option)).toBe(true);

    fireEvent.click(screen.getByRole("button", { name: "Exit full screen" }));
    expect(
      await screen.findByRole("button", { name: "Full screen" }),
    ).toBeInTheDocument();
    expect(document.exitFullscreen).toHaveBeenCalledTimes(1);
  });

  it("stays on the page when the browser refuses full screen", async () => {
    httpMocks.get.mockResolvedValue(graphResponse());
    installFullscreenSupport(() => Promise.resolve());
    // Records whether the page attached a rejection handler: an unhandled
    // refusal surfaces as an uncaught error in the browser console.
    class RefusedRequest extends Promise<void> {
      static handled = false;
      then<TResult1 = void, TResult2 = never>(
        onFulfilled?:
          ((value: void) => TResult1 | PromiseLike<TResult1>) | null,
        onRejected?:
          ((reason: unknown) => TResult2 | PromiseLike<TResult2>) | null,
      ): Promise<TResult1 | TResult2> {
        if (onRejected) RefusedRequest.handled = true;
        return super.then(onFulfilled, onRejected);
      }
    }
    // A plain function: vi.fn would attach its own handler to the result.
    let requests = 0;
    Object.defineProperty(HTMLElement.prototype, "requestFullscreen", {
      configurable: true,
      value: () => {
        requests += 1;
        return new RefusedRequest((_resolve, reject) =>
          reject(new TypeError("Permissions check failed")),
        );
      },
    });

    renderWithProviders(<VaultGraph />);
    await screen.findByText("2 contacts drawn");

    fireEvent.click(screen.getByRole("button", { name: "Full screen" }));
    await waitFor(() => expect(requests).toBe(1));

    expect(RefusedRequest.handled).toBe(true);
    expect(document.fullscreenElement).toBeNull();
    expect(
      screen.getByRole("button", { name: "Full screen" }),
    ).toBeInTheDocument();
  });
});

describe("NetworkGraph sizing", () => {
  // Every drawing clears the SVG and appends a fresh top-level <g> to it.
  function countDrawings() {
    let drawings = 0;
    const observer = new MutationObserver((records) => {
      for (const record of records) {
        if ((record.target as Element).tagName !== "svg") continue;
        for (const added of Array.from(record.addedNodes)) {
          if ((added as Element).tagName === "g") drawings += 1;
        }
      }
    });
    observer.observe(document.body, { childList: true, subtree: true });
    return {
      get count() {
        return drawings;
      },
      stop: () => observer.disconnect(),
    };
  }

  // A redraw restarts the force layout and drops the reader's zoom, pan and
  // dragged nodes, so a new canvas size must only move the viewport.
  it("keeps the drawing when the canvas is resized", async () => {
    httpMocks.get.mockResolvedValue(graphResponse());

    function Harness() {
      const [height, setHeight] = useState(400);
      return (
        <>
          <button onClick={() => setHeight(600)}>grow</button>
          <NetworkGraph vaultId="vault-1" limit={1000} height={height} />
        </>
      );
    }

    const { container } = renderWithProviders(<Harness />);
    await screen.findByText("Click two nodes to calculate kinship");
    const svg = container.querySelector("svg") as SVGSVGElement;
    await waitFor(() => expect(svg.querySelector(":scope > g")).not.toBeNull());
    const drawing = svg.querySelector(":scope > g");

    fireEvent.click(screen.getByText("grow"));

    await waitFor(() => expect(svg.getAttribute("viewBox")).toMatch(/ 600$/));
    expect(svg.querySelector(":scope > g")).toBe(drawing);
    expect(svg.style.height).toBe("600px");
  });

  // In a browser the canvas has a width from its first render; jsdom reports 0.
  // A width that only arrives in a later render used to trigger a second draw.
  it("draws the vault graph once when the page first sizes its canvas", async () => {
    httpMocks.get.mockResolvedValue(graphResponse());
    const clientWidth = vi
      .spyOn(HTMLElement.prototype, "clientWidth", "get")
      .mockReturnValue(800);
    const drawings = countDrawings();

    try {
      const { container } = renderWithProviders(<VaultGraph />);
      await screen.findByText("Click two nodes to calculate kinship");
      await waitFor(() =>
        expect(container.querySelector("svg[viewBox] > g")).not.toBeNull(),
      );
      // Give the page time to finish measuring; nothing may draw again.
      await new Promise((resolve) => setTimeout(resolve, 300));

      expect(drawings.count).toBe(1);
    } finally {
      drawings.stop();
      clientWidth.mockRestore();
    }
  });
});
