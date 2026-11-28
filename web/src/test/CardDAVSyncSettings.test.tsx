import { describe, it, expect, vi, beforeAll, beforeEach } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { App as AntApp, ConfigProvider } from "antd";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import CardDAVSyncSettings from "@/pages/settings/CardDAVSyncSettings";
import { api } from "@/api";

beforeAll(() => {
  globalThis.ResizeObserver = class {
    observe() {}
    unobserve() {}
    disconnect() {}
  };
});

vi.mock("@/api", () => ({
  api: {
    vaults: { vaultsList: vi.fn() },
    carddavSync: { carddavSyncGet: vi.fn(), carddavSyncUpdate: vi.fn() },
  },
}));

const syncConfig = {
  label_id: null,
  sync_fields: [],
  labels: [{ id: 7, name: "Phone Sync" }],
};

function renderSettings() {
  return render(
    <QueryClientProvider
      client={
        new QueryClient({ defaultOptions: { queries: { retry: false } } })
      }
    >
      <ConfigProvider>
        <AntApp>
          <CardDAVSyncSettings />
        </AntApp>
      </ConfigProvider>
    </QueryClientProvider>,
  );
}

describe("CardDAVSyncSettings", () => {
  beforeEach(() => {
    vi.mocked(api.vaults.vaultsList).mockResolvedValue({
      success: true,
      data: [{ id: "vault-1", name: "Family" }],
    } as never);
    vi.mocked(api.carddavSync.carddavSyncGet).mockResolvedValue({
      success: true,
      data: syncConfig,
    } as never);
    vi.mocked(api.carddavSync.carddavSyncUpdate).mockReset();
    vi.mocked(api.carddavSync.carddavSyncUpdate).mockResolvedValue({
      success: true,
      data: syncConfig,
    } as never);
  });

  it("explains the setting is personal and warns before enabling a label filter", async () => {
    const user = userEvent.setup();
    renderSettings();
    expect(
      await screen.findByText(
        /only change what your own phones and computers receive/,
      ),
    ).toBeInTheDocument();
    const form = await screen.findByTestId("carddav-sync-form-vault-1");
    await user.click(within(form).getAllByRole("combobox")[0]);
    await user.click(await screen.findByTitle("Phone Sync"));
    await user.click(within(form).getByRole("button", { name: /Save/ }));

    const dialog = await screen.findByRole("dialog");
    expect(dialog).toHaveTextContent("Limit your devices to one label?");
    expect(
      screen.getByText(
        /Contacts without the label "Phone Sync" will disappear from your devices/,
      ),
    ).toBeInTheDocument();
    expect(api.carddavSync.carddavSyncUpdate).not.toHaveBeenCalled();

    await user.click(within(dialog).getByRole("button", { name: /Save/ }));
    await waitFor(() =>
      expect(api.carddavSync.carddavSyncUpdate).toHaveBeenCalledWith(
        "vault-1",
        {
          label_id: 7,
          sync_fields: [],
        },
      ),
    );
  }, 15000);

  it("saves field selection without a label warning", async () => {
    const user = userEvent.setup();
    renderSettings();
    const form = await screen.findByTestId("carddav-sync-form-vault-1");
    await user.click(within(form).getAllByRole("combobox")[1]);
    await user.click(await screen.findByTitle("Phone numbers"));
    await user.click(within(form).getByRole("button", { name: /Save/ }));
    await waitFor(() =>
      expect(api.carddavSync.carddavSyncUpdate).toHaveBeenCalledWith(
        "vault-1",
        {
          label_id: undefined,
          sync_fields: ["phone"],
        },
      ),
    );
    expect(
      screen.queryByText("Limit your devices to one label?"),
    ).not.toBeInTheDocument();
  }, 15000);
});
