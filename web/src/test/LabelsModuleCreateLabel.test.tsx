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
    apiMocks.contactLabelsByNameCreate.mockResolvedValue({
      data: { id: 1, label_id: 12, name: "Book club", label_created: true, already_assigned: false },
    });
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
    expect(await screen.findByText("Label added")).toBeInTheDocument();
  });

  it("does not offer creation when the typed name matches an existing label exactly", async () => {
    apiMocks.vaultDetail.mockResolvedValue({ data: { id: "vault-1", current_user_permission: 100 } });
    const user = userEvent.setup();
    renderModule();
    await openAddModal(user);

    await user.type(screen.getByRole("combobox"), "Family");
    expect(await screen.findByTitle("Family")).toBeInTheDocument();
    expect(screen.queryByText('Create "Family"')).not.toBeInTheDocument();
  });

  // Only the server decides whether a typed name matches an existing label
  // (by slug, with Go's Unicode case mapping). The result message must follow
  // the server's flags, so "Create" never ends in a misleading "Label added".
  it.each([
    {
      typed: "İstanbul",
      existing: { id: 8, name: "istanbul", slug: "istanbul" },
      outcome: { id: 2, label_id: 8, name: "istanbul", label_created: false, already_assigned: false },
      expectedMessage: 'Added existing label "istanbul"',
    },
    {
      typed: "book-club",
      existing: { id: 9, name: "Book club", slug: "book-club" },
      outcome: { id: 3, label_id: 9, name: "Book club", label_created: false, already_assigned: true },
      expectedMessage: 'Contact already has label "Book club"',
    },
    {
      typed: "ΟΔΟΣ",
      existing: { id: 10, name: "οδος", slug: "οδος" },
      outcome: { id: 4, label_id: 11, name: "ΟΔΟΣ", label_created: true, already_assigned: false },
      expectedMessage: "Label added",
    },
  ])("reports the server outcome for $typed", async ({ typed, existing, outcome, expectedMessage }) => {
    apiMocks.vaultDetail.mockResolvedValue({ data: { id: "vault-1", current_user_permission: 100 } });
    apiMocks.vaultLabelsList.mockResolvedValue({ data: [existing] });
    apiMocks.contactLabelsByNameCreate.mockResolvedValue({ data: outcome });
    const user = userEvent.setup();
    renderModule();
    await openAddModal(user);

    await user.type(screen.getByRole("combobox"), typed);
    await user.click(await screen.findByText(`Create "${typed}"`));
    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() =>
      expect(apiMocks.contactLabelsByNameCreate).toHaveBeenCalledWith("vault-1", "contact-1", { name: typed }),
    );
    expect(await screen.findByText(expectedMessage)).toBeInTheDocument();
    for (const other of ["Label added", 'Added existing label', "Contact already has label"]) {
      if (!expectedMessage.startsWith(other)) {
        expect(screen.queryByText(new RegExp("^" + other))).not.toBeInTheDocument();
      }
    }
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

