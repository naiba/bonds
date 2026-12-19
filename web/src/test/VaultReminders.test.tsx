import { describe, it, expect, vi, beforeAll } from "vitest";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { App as AntApp, ConfigProvider } from "antd";
import VaultReminders from "@/pages/vault/VaultReminders";

beforeAll(() => {
  globalThis.ResizeObserver = class {
    observe() {}
    unobserve() {}
    disconnect() {}
  };
});

vi.mock("@/api/calendar", () => ({
  calendarApi: {
    getReminders: vi.fn(),
  },
}));

const mockUseQuery = vi.fn();
vi.mock("@tanstack/react-query", () => ({
  useQuery: (...args: unknown[]) => mockUseQuery(...args),
}));

vi.mock("react-router-dom", async () => {
  const actual = await vi.importActual("react-router-dom");
  return {
    ...actual,
    useParams: () => ({ id: "1" }),
    useNavigate: () => vi.fn(),
  };
});

function renderVaultReminders() {
  return render(
    <ConfigProvider>
      <AntApp>
        <MemoryRouter>
          <VaultReminders />
        </MemoryRouter>
      </AntApp>
    </ConfigProvider>,
  );
}

describe("VaultReminders", () => {
  it("shows original lunar dates alongside Gregorian dates only when the year is known", () => {
    mockUseQuery.mockReturnValue({
      data: [
        {
          id: 1,
          label: "Lunar birthday",
          calendar_type: "lunar",
          month: 10,
          day: 6,
          original_month: 8,
          original_day: 15,
        },
        { id: 2, label: "Leap day", month: 2, day: 29 },
        {
          id: 4,
          label: "Lunar leap month",
          calendar_type: "lunar",
          original_month: -6,
          original_day: 15,
        },
        {
          id: 3,
          label: "Lantern Festival",
          calendar_type: "lunar",
          year: 2025,
          month: 2,
          day: 12,
          original_year: 2025,
          original_month: 1,
          original_day: 15,
        },
      ],
      isLoading: false,
    });
    renderVaultReminders();
    expect(screen.getByText("八月十五")).toBeVisible();
    expect(screen.getByText("闰六月十五")).toBeVisible();
    expect(screen.getByText("Feb 29")).toBeVisible();
    expect(screen.getByText("正月十五 (Feb 12, 2025)")).toBeVisible();
    expect(screen.queryByText("Oct 6")).not.toBeInTheDocument();
  });

  it("displays and sorts consecutive saved dates even when the browser skipped a day", async ({
    onTestFinished,
  }) => {
    vi.stubEnv("TZ", "Pacific/Apia");
    onTestFinished(() => {
      vi.unstubAllEnvs();
    });
    const user = userEvent.setup();
    mockUseQuery.mockReturnValue({
      data: [
        { id: 1, label: "Last day", year: 2011, month: 12, day: 31 },
        { id: 2, label: "Day before", year: 2011, month: 12, day: 30 },
      ],
      isLoading: false,
    });
    renderVaultReminders();
    await user.click(screen.getByText("Date"));
    const rows = screen.getAllByRole("row");
    expect(rows[1]).toHaveTextContent("Day before");
    expect(rows[1]).toHaveTextContent("Dec 30, 2011");
    expect(rows[2]).toHaveTextContent("Last day");
    expect(rows[2]).toHaveTextContent("Dec 31, 2011");
  });

  it("renders loading state", () => {
    mockUseQuery.mockReturnValue({ data: [], isLoading: true });
    renderVaultReminders();
    expect(document.querySelector(".ant-spin")).toBeInTheDocument();
  }, 15000);

  it("renders back button", () => {
    mockUseQuery.mockReturnValue({ data: [], isLoading: false });
    renderVaultReminders();
    expect(screen.getByRole("button")).toBeInTheDocument();
  });

  it("renders page title", () => {
    mockUseQuery.mockReturnValue({ data: [], isLoading: false });
    renderVaultReminders();
    // Page heading and empty hero title may both contain the text
    expect(screen.getAllByText("All Reminders").length).toBeGreaterThanOrEqual(
      1,
    );
  });
});
