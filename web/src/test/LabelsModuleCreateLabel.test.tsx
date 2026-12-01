import { App as AntApp, ConfigProvider } from "antd";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { beforeEach, describe, expect, it, vi } from "vitest";
import LabelsModule from "@/pages/contact/modules/LabelsModule";

const apiMocks = vi.hoisted(() => ({
  contactLabelsList: vi.fn(),
  contactLabelsCreate: vi.fn(),
  contactLabelsByNameCreate: vi.fn(),
  vaultLabelsList: vi.fn(),
  vaultDetail: vi.fn(),
}));

vi.mock("@/api", () => ({
  api: {
    contactLabels: {
      contactsLabelsList: apiMocks.contactLabelsList,
      contactsLabelsCreate: apiMocks.contactLabelsCreate,
      contactsLabelsByNameCreate: apiMocks.contactLabelsByNameCreate,
      contactsLabelsUpdate: vi.fn(),
      contactsLabelsDelete: vi.fn(),
    },
    vaultSettings: { settingsLabelsList: apiMocks.vaultLabelsList },
    vaults: { vaultsDetail: apiMocks.vaultDetail },
  },
}));

function renderModule() {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  return render(
    <QueryClientProvider client={queryClient}>
      <ConfigProvider>
        <AntApp>
          <MemoryRouter>
            <LabelsModule vaultId="vault-1" contactId="contact-1" />
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>
    </QueryClientProvider>,
  );
}

async function openAddModal(user: ReturnType<typeof userEvent.setup>) {
  await user.click((await screen.findByText("Add")).closest("button")!);
  await screen.findByText("Add Label");
}

describe("LabelsModule create label from dropdown", () => {
  beforeEach(() => {
    Object.values(apiMocks).forEach((mock) => mock.mockReset());
    apiMocks.contactLabelsList.mockResolvedValue({ data: [] });
    apiMocks.vaultLabelsList.mockResolvedValue({
      data: [{ id: 7, name: "Family", slug: "family" }],
    });
    apiMocks.contactLabelsByNameCreate.mockResolvedValue({ data: { id: 1 } });
    apiMocks.contactLabelsCreate.mockResolvedValue({ data: { id: 1 } });
  });

  it("lets a manager create and assign a new label by its typed name", async () => {
    apiMocks.vaultDetail.mockResolvedValue({ data: { id: "vault-1", current_user_permission: 100 } });
    const user = userEvent.setup();
    renderModule();
    await openAddModal(user);

    await user.type(screen.getByRole("combobox"), "Book club");
    await user.click(await screen.findByText('Create "Book club"'));
    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() =>
      expect(apiMocks.contactLabelsByNameCreate).toHaveBeenCalledWith("vault-1", "contact-1", {
        name: "Book club",
      }),
    );
    expect(apiMocks.contactLabelsCreate).not.toHaveBeenCalled();
  });

  it("does not offer creation when the typed name matches an existing label", async () => {
    apiMocks.vaultDetail.mockResolvedValue({ data: { id: "vault-1", current_user_permission: 100 } });
    const user = userEvent.setup();
    renderModule();
    await openAddModal(user);

    await user.type(screen.getByRole("combobox"), "family");
    expect(await screen.findByTitle("Family")).toBeInTheDocument();
    expect(screen.queryByText('Create "family"')).not.toBeInTheDocument();
  });

  // The server deduplicates labels by slug (lowercase, spaces -> "-"), so a
  // name like "book-club" resolves to the existing "Book club". The dropdown
  // must offer that label instead of a misleading "Create" option.
  it("offers the existing label when the typed name has the same slug", async () => {
    apiMocks.vaultDetail.mockResolvedValue({ data: { id: "vault-1", current_user_permission: 100 } });
    apiMocks.vaultLabelsList.mockResolvedValue({
      data: [{ id: 8, name: "Book club", slug: "book-club" }],
    });
    const user = userEvent.setup();
    renderModule();
    await openAddModal(user);

    await user.type(screen.getByRole("combobox"), "book-club");
    expect(await screen.findByTitle("Book club")).toBeInTheDocument();
    expect(screen.queryByText('Create "book-club"')).not.toBeInTheDocument();
  });

  it("does not offer creation for a slug match that is already assigned", async () => {
    apiMocks.vaultDetail.mockResolvedValue({ data: { id: "vault-1", current_user_permission: 100 } });
    apiMocks.vaultLabelsList.mockResolvedValue({
      data: [{ id: 8, name: "Book club", slug: "book-club" }],
    });
    apiMocks.contactLabelsList.mockResolvedValue({
      data: [{ id: 3, label_id: 8, name: "Book club" }],
    });
    const user = userEvent.setup();
    renderModule();
    await openAddModal(user);
    await waitFor(() => expect(apiMocks.vaultLabelsList).toHaveBeenCalled());

    await user.type(screen.getByRole("combobox"), "BOOK-club");
    expect(screen.queryByText('Create "BOOK-club"')).not.toBeInTheDocument();
    expect(screen.queryByTitle("Book club")).not.toBeInTheDocument();
  });

  it("keeps editors limited to existing labels", async () => {
    apiMocks.vaultDetail.mockResolvedValue({ data: { id: "vault-1", current_user_permission: 200 } });
    const user = userEvent.setup();
    renderModule();
    await openAddModal(user);
    await waitFor(() => expect(apiMocks.vaultDetail).toHaveBeenCalled());

    await user.type(screen.getByRole("combobox"), "Book club");
    expect(screen.queryByText('Create "Book club"')).not.toBeInTheDocument();
    expect(apiMocks.contactLabelsByNameCreate).not.toHaveBeenCalled();
  });
});

