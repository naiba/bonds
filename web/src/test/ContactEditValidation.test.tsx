import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, Routes, Route } from "react-router-dom";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { App, ConfigProvider } from "antd";
import { describe, it, expect, vi, beforeEach } from "vitest";

import ContactDetail from "@/pages/contact/ContactDetail";
import { api } from "@/api";

const CONTACT_EDIT_VALIDATION_TIMEOUT_MS = 15000;

vi.mock("@/pages/contact/modules/NotesModule", () => ({
  default: ({ readOnly }: { readOnly?: boolean }) => (
    <div>NotesModule:{readOnly ? "read" : "edit"}</div>
  ),
}));
vi.mock("@/pages/contact/modules/RemindersModule", () => ({
  default: () => <div>RemindersModule</div>,
}));
vi.mock("@/pages/contact/modules/ImportantDatesModule", () => ({
  default: () => <div>ImportantDatesModule</div>,
}));
vi.mock("@/pages/contact/modules/TasksModule", () => ({
  default: () => <div>TasksModule</div>,
}));
vi.mock("@/pages/contact/modules/CallsModule", () => ({
  default: () => <div>CallsModule</div>,
}));
vi.mock("@/pages/contact/modules/AddressesModule", () => ({
  default: () => <div>AddressesModule</div>,
}));
vi.mock("@/pages/contact/modules/ContactInfoModule", () => ({
  default: () => <div>ContactInfoModule</div>,
}));
vi.mock("@/pages/contact/modules/GiftsModule", () => ({
  default: () => <div>GiftsModule</div>,
}));
vi.mock("@/pages/contact/modules/LoansModule", () => ({
  default: () => <div>LoansModule</div>,
}));
vi.mock("@/pages/contact/modules/PetsModule", () => ({
  default: () => <div>PetsModule</div>,
}));
vi.mock("@/pages/contact/modules/RelationshipsModule", () => ({
  default: () => <div>RelationshipsModule</div>,
}));
vi.mock("@/pages/contact/modules/GoalsModule", () => ({
  default: () => <div>GoalsModule</div>,
}));
vi.mock("@/pages/contact/modules/ActivitiesModule", () => ({
  default: () => <div>ActivitiesModule</div>,
}));
vi.mock("@/pages/contact/modules/QuickFactsModule", () => ({
  default: ({ readOnly }: { readOnly?: boolean }) => (
    <div>QuickFactsModule:{readOnly ? "read" : "edit"}</div>
  ),
}));
vi.mock("@/pages/contact/modules/PhotosModule", () => ({
  default: () => <div>PhotosModule</div>,
}));
vi.mock("@/pages/contact/modules/DocumentsModule", () => ({
  default: () => <div>DocumentsModule</div>,
}));
vi.mock("@/pages/contact/modules/LabelsModule", () => ({
  default: () => <div>LabelsModule</div>,
}));
vi.mock("@/pages/contact/modules/FeedModule", () => ({
  default: () => <div>FeedModule</div>,
}));
vi.mock("@/pages/contact/modules/ExtraInfoModule", () => ({
  default: () => <div>ExtraInfoModule</div>,
}));
vi.mock("@/pages/contact/modules/GroupsModule", () => ({
  default: () => <div>GroupsModule</div>,
}));
vi.mock("@/pages/contact/modules/ContactSummaryCard", () => ({
  default: ({ readOnly }: { readOnly?: boolean }) => (
    <div>ContactSummaryCard:{readOnly ? "read" : "edit"}</div>
  ),
}));

// Setup mocks
vi.mock("@/api", () => ({
  api: {
    contacts: {
      contactsDetail: vi.fn(),
      contactsEditSnapshotList: vi.fn(),
      contactsProfileSubmissionsCreate: vi.fn().mockResolvedValue({
        data: { submission_id: "calendar-profile-submission" },
      }),
      contactsUpdate: vi.fn(),
      contactsTabsList: vi.fn(),
      contactsList: vi.fn(),
    },
    vaults: {
      vaultsList: vi.fn(),
      vaultsDetail: vi.fn(),
    },
    importantDates: { contactsDatesList: vi.fn() },
    contactLabels: {
      contactsLabelsList: vi.fn(),
      contactsLabelsCreate: vi.fn(),
      contactsLabelsDelete: vi.fn(),
    },
    vaultSettings: {
      settingsLabelsList: vi.fn(),
      settingsDateTypesList: vi.fn(),
    },
    preferences: {
      preferencesList: vi.fn(),
    },
    personalize: {
      personalizeDetail2: vi.fn(),
    },
  },
  httpClient: {
    instance: {
      get: vi.fn().mockRejectedValue(new Error("avatar missing")),
    },
  },
}));

function createTestQueryClient() {
  return new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
}

function renderWithProviders() {
  return render(
    <QueryClientProvider client={createTestQueryClient()}>
      <ConfigProvider>
        <App>
          <MemoryRouter initialEntries={["/vaults/v1/contacts/c1"]}>
            <Routes>
              <Route
                path="/vaults/:id/contacts/:contactId"
                element={<ContactDetail />}
              />
            </Routes>
          </MemoryRouter>
        </App>
      </ConfigProvider>
    </QueryClientProvider>,
  );
}

describe("ContactEdit Validation", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(api.contacts.contactsDetail).mockResolvedValue({
      data: { id: "c1", first_name: "John", nickname: "Johnny" },
    });
    vi.mocked(api.contacts.contactsTabsList).mockResolvedValue({
      data: { pages: [] },
    });
    vi.mocked(api.contacts.contactsEditSnapshotList).mockResolvedValue({
      data: { id: "c1", first_name: "John", nickname: "Johnny" },
    });
    vi.mocked(api.contacts.contactsList).mockResolvedValue({ data: [] });
    vi.mocked(api.contacts.contactsUpdate).mockResolvedValue({
      data: { id: "c1" },
    });
    vi.mocked(api.personalize.personalizeDetail2).mockResolvedValue({
      data: [],
    });
    vi.mocked(api.vaults.vaultsList).mockResolvedValue({ data: [] });
    vi.mocked(api.vaults.vaultsDetail).mockResolvedValue({
      data: { id: "v1", current_user_permission: 100 },
    });
    vi.mocked(api.contactLabels.contactsLabelsList).mockResolvedValue({
      data: [{ id: 101, label_id: 7, name: "Family" }],
    });
    vi.mocked(api.vaultSettings.settingsLabelsList).mockResolvedValue({
      data: [
        { id: 7, name: "Family" },
        { id: 8, name: "Friends" },
      ],
    });
    vi.mocked(api.vaultSettings.settingsDateTypesList).mockResolvedValue({
      data: [{ id: 1, label: "Birthdate", internal_type: "birthdate" }],
    });
    vi.mocked(api.preferences.preferencesList).mockResolvedValue({
      data: { enable_alternative_calendar: false },
    });
    vi.mocked(api.contactLabels.contactsLabelsCreate).mockResolvedValue({
      data: { id: 102, label_id: 8, name: "Friends" },
    });
    vi.mocked(api.contactLabels.contactsLabelsDelete).mockResolvedValue({});
  });

  it("never submits a reopened profile from the previous form validation", async () => {
    renderWithProviders();
    await screen.findByRole("heading", { name: "John" });
    const edit = await screen.findByRole("button", { name: /edit/i });
    fireEvent.click(edit);
    const name = await screen.findByLabelText("First name");
    fireEvent.change(name, { target: { value: "Cancelled" } });
    vi.mocked(api.contacts.contactsEditSnapshotList).mockResolvedValueOnce({
      data: { id: "c1", first_name: "New profile" },
    });
    fireEvent.click(screen.getByRole("button", { name: /save/i }));
    fireEvent.click(screen.getByRole("button", { name: /cancel/i }));
    fireEvent.click(edit);
    const reopened = await screen.findByDisplayValue("New profile");
    expect(
      api.contacts.contactsProfileSubmissionsCreate,
    ).not.toHaveBeenCalled();
    expect(api.contacts.contactsUpdate).not.toHaveBeenCalled();
    fireEvent.change(reopened, { target: { value: "Approved" } });
    fireEvent.click(screen.getByRole("button", { name: /save/i }));
    await waitFor(() =>
      expect(api.contacts.contactsUpdate).toHaveBeenCalledTimes(1),
    );
    expect(api.contacts.contactsUpdate).toHaveBeenCalledWith(
      "v1",
      "c1",
      expect.objectContaining({ first_name: "Approved" }),
    );
  });

  it.each([0, 10000])(
    "echoes first meeting year %i on rename and leaves current dates untouched",
    async (year) => {
      vi.mocked(api.contacts.contactsDetail).mockResolvedValue({
        data: {
          id: "c1",
          first_name: "John",
          first_met_date_precision: "year",
          first_met_year: year,
          important_dates: [
            { id: 1, label: "Removed anniversary", year: 2020 },
          ],
        },
      });
      vi.mocked(api.contacts.contactsEditSnapshotList).mockResolvedValue({
        data: {
          id: "c1",
          first_name: "John",
          first_met_date_precision: "year",
          first_met_year: year,
          important_dates: [
            { id: 2, label: "New anniversary", year: 2024, month: 1, day: 2 },
          ],
        },
      });
      renderWithProviders();
      await screen.findByRole("heading", { name: "John", level: 2 });
      fireEvent.click(await screen.findByRole("button", { name: /edit/i }));
      fireEvent.click(await screen.findByText("Other important dates (1)"));
      await screen.findByDisplayValue("New anniversary");
      expect(screen.queryByDisplayValue("Removed anniversary")).toBeNull();
      fireEvent.change(await screen.findByLabelText("First name"), {
        target: { value: "Renamed" },
      });
      fireEvent.click(await screen.findByRole("button", { name: /save/i }));
      await waitFor(() =>
        expect(api.contacts.contactsUpdate).toHaveBeenCalledWith(
          "v1",
          "c1",
          expect.objectContaining({
            first_name: "Renamed",
            first_met_date_precision: "year",
            first_met_year: year,
            important_date_changes: { create: [], update: [], delete: [] },
          }),
        ),
      );
    },
    CONTACT_EDIT_VALIDATION_TIMEOUT_MS,
  );

  it("keeps the editor closed if the current dates cannot be read", async () => {
    vi.mocked(api.contacts.contactsEditSnapshotList).mockRejectedValueOnce(
      new Error("Dates unavailable"),
    );
    renderWithProviders();
    await screen.findByRole("heading", { name: "John", level: 2 });
    fireEvent.click(await screen.findByRole("button", { name: /edit/i }));
    await screen.findByText("Dates unavailable");
    expect(screen.queryByLabelText("First name")).toBeNull();
    expect(api.contacts.contactsUpdate).not.toHaveBeenCalled();
    fireEvent.click(await screen.findByRole("button", { name: /edit/i }));
    expect(await screen.findByLabelText("First name")).toHaveValue("John");
  });

  it(
    "blocks submission if both first_name and nickname are emptied out",
    async () => {
      renderWithProviders();

      // The name also appears in summary fields; wait for the unique profile heading.
      await screen.findByRole("heading", { name: "John", level: 2 });

      fireEvent.click(await screen.findByRole("button", { name: /edit/i }));

      const firstNameInput = await screen.findByLabelText("First name");
      fireEvent.change(firstNameInput, { target: { value: "" } });

      const nicknameInput = await screen.findByLabelText("Nickname");
      fireEvent.change(nicknameInput, { target: { value: "" } });

      fireEvent.click(await screen.findByRole("button", { name: /save/i }));

      // Wait for validation errors
      await waitFor(() => {
        const errors = screen.getAllByText(
          /First name or nickname is required/i,
        );
        expect(errors.length).toBeGreaterThan(0);
      });

      expect(api.contacts.contactsUpdate).not.toHaveBeenCalled();
    },
    CONTACT_EDIT_VALIDATION_TIMEOUT_MS,
  );

  it(
    "allows submission if first_name is emptied out but nickname remains",
    async () => {
      renderWithProviders();

      // The name also appears in summary fields; wait for the unique profile heading.
      await screen.findByRole("heading", { name: "John", level: 2 });

      fireEvent.click(await screen.findByRole("button", { name: /edit/i }));

      const firstNameInput = await screen.findByLabelText("First name");
      fireEvent.change(firstNameInput, { target: { value: "" } });

      fireEvent.click(await screen.findByRole("button", { name: /save/i }));

      await waitFor(() => {
        expect(api.contacts.contactsUpdate).toHaveBeenCalledWith(
          "v1",
          "c1",
          expect.objectContaining({
            first_name: "",
            nickname: "Johnny",
          }),
        );
      });
    },
    CONTACT_EDIT_VALIDATION_TIMEOUT_MS,
  );

  it(
    "adds selected labels while keeping label IDs out of the contact request",
    async () => {
      renderWithProviders();

      // The name also appears in summary fields; wait for the unique profile heading.
      await screen.findByRole("heading", { name: "John", level: 2 });
      fireEvent.click(await screen.findByRole("button", { name: /edit/i }));

      const labelSelect = await screen.findByRole("combobox", {
        name: "Labels",
      });
      fireEvent.mouseDown(labelSelect);
      fireEvent.click(await screen.findByText("Friends"));
      fireEvent.click(await screen.findByRole("button", { name: /save/i }));

      await waitFor(() => {
        expect(api.contactLabels.contactsLabelsCreate).toHaveBeenCalledWith(
          "v1",
          "c1",
          { label_id: 8 },
        );
      });
      expect(api.contactLabels.contactsLabelsDelete).not.toHaveBeenCalled();
      expect(api.contacts.contactsUpdate).toHaveBeenCalledWith(
        "v1",
        "c1",
        expect.not.objectContaining({ label_ids: expect.anything() }),
      );
    },
    CONTACT_EDIT_VALIDATION_TIMEOUT_MS,
  );
});
