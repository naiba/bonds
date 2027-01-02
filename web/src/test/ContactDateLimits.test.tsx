import ContactFirstMetPicker from "@/pages/contact/ContactFirstMetPicker";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { App, ConfigProvider, Form } from "antd";
import { expect, it, vi } from "vitest";
import ContactImportantDatesEditor from "@/pages/contact/ContactImportantDatesEditor";
import { importantDatesToDrafts } from "@/pages/contact/contactImportantDates";

it.each([
  ["America/Los_Angeles", "Asia/Tokyo", 15],
  ["Asia/Tokyo", "America/Los_Angeles", 14],
] as const)(
  "limits birth and death dates in browser %s to the day in %s",
  async (browser, timezone, lastDay) => {
    vi.stubEnv("TZ", browser);
    vi.setSystemTime(new Date("2026-06-14T16:00:00Z"));
    const client = new QueryClient({
      defaultOptions: { queries: { staleTime: Infinity } },
    });
    const types = [
      { id: 1, label: "Birthdate", internal_type: "birthdate" },
      { id: 2, label: "Deceased", internal_type: "deceased_date" },
      { id: 3, label: "Anniversary", internal_type: "" },
    ];
    client.setQueryData(["settings", "preferences"], { timezone });
    client.setQueryData(["vaults", "garden", "settings", "date-types"], types);
    const dates = importantDatesToDrafts(
      types.map(({ id, label }) => ({
        id,
        label,
        contact_important_date_type_id: id,
        year: 2026,
        month: 6,
        day: 1,
        date_precision: "full",
        calendar_type: "gregorian",
      })),
    );
    try {
      const user = userEvent.setup();
      const { container } = render(
        <QueryClientProvider client={client}>
          <ConfigProvider>
            <App>
              <Form>
                <ContactImportantDatesEditor vaultId="garden" value={dates} />
              </Form>
            </App>
          </ConfigProvider>
        </QueryClientProvider>,
      );
      await user.click(screen.getByText("Other important dates (2)"));
      const limits = [];
      for (const row of container.querySelectorAll(".ant-space-compact")) {
        await user.click(row.querySelectorAll(".ant-select")[2]);
        const options = screen.getAllByRole("option");
        limits.push(options.at(-1)?.textContent);
        await user.keyboard("{Escape}");
      }
      expect(limits).toEqual([String(lastDay), String(lastDay), "30"]);
    } finally {
      vi.useRealTimers();
      vi.unstubAllEnvs();
      client.clear();
    }
  },
);

it("does not offer UTC defaults when the first preference read fails", async () => {
  const client = new QueryClient({
    defaultOptions: {
      queries: { retry: false, retryOnMount: false, staleTime: Infinity },
    },
  });
  const key = ["settings", "preferences"];
  await client.prefetchQuery({
    queryKey: key,
    queryFn: async () => {
      throw new Error("Preferences unavailable");
    },
  });
  client.setQueryData(
    ["vaults", "garden", "settings", "date-types"],
    [{ id: 1, label: "Birthdate", internal_type: "birthdate" }],
  );
  try {
    vi.setSystemTime(new Date("2026-06-14T16:00:00Z"));
    const { container } = render(
      <QueryClientProvider client={client}>
        <ConfigProvider>
          <App>
            <Form>
              <ContactImportantDatesEditor vaultId="garden" />
              <Form.Item name="first_met">
                <ContactFirstMetPicker />
              </Form.Item>
            </Form>
          </App>
        </ConfigProvider>
      </QueryClientProvider>,
    );
    expect(client.getQueryState(key)?.status).toBe("error");
    expect
      .soft(container.querySelectorAll(".ant-space-compact"))
      .toHaveLength(0);
    expect
      .soft(screen.queryByRole("button", { name: "Today" }))
      .not.toBeInTheDocument();
    client.setQueryData(key, { timezone: "Asia/Tokyo" });
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "Today" }));
    expect(container.querySelectorAll(".ant-space-compact")).toHaveLength(2);
    expect(
      container.querySelectorAll(".ant-space-compact")[1],
    ).toHaveTextContent("2026June15");
  } finally {
    vi.useRealTimers();
    client.clear();
  }
});
