import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, Routes, Route } from "react-router-dom";
import {
  QueryClient,
  QueryClientProvider,
  QueryObserver,
} from "@tanstack/react-query";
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
      contactsProfileSubmissionsCreate: vi.fn(),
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

function pendingRead() {
  let resolve!: () => void;
  const promise = new Promise<void>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

function createTestQueryClient() {
  return new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
}

function renderWithProviders(client = createTestQueryClient()) {
  return render(
    <QueryClientProvider client={client}>
      <ConfigProvider theme={{ token: { motion: false } }}>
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
    vi.mocked(api.contacts.contactsProfileSubmissionsCreate).mockImplementation(
      async (_vault, _contact, request) => {
        if (request.kind !== "label") {
          return { data: { submission_id: "calendar-profile-submission" } };
        }
        return {
          data: {
            submission_id: request.previous_submission_id
              ? "friends-label-retry"
              : "friends-label-add",
            previous_committed: false,
          },
        };
      },
    );
    vi.mocked(api.contacts.contactsEditSnapshotList).mockReset();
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

  const detailKey = ["vaults", "v1", "contacts", "c1"];
  const linkedKeys = [
    [...detailKey, "important-dates"],
    [...detailKey, "reminders"],
    ["vaults", "v1", "reminders", "upcoming"],
    ["vaults", "v1", "calendar", "2025"],
  ];
  const original = {
    id: "c1",
    first_name: "John",
    nickname: "Johnny",
    is_favorite: true,
  };

  it.each([
    { changed: false, confirmed: true },
    { changed: false, confirmed: false },
    { changed: true, confirmed: true },
  ])(
    "finishes a background detail read before opening, changed=$changed, confirmed=$confirmed",
    async ({ changed, confirmed }) => {
      const client = createTestQueryClient();
      vi.mocked(api.contacts.contactsDetail).mockResolvedValueOnce({
        data: original,
      });
      renderWithProviders(client);
      await screen.findByRole("heading", { name: "John" });
      const refresh = pendingRead();
      const refreshed = client.fetchQuery({
        queryKey: detailKey,
        queryFn: async () => {
          await refresh.promise;
          return { ...original, first_name: changed ? "Cedar" : "John" };
        },
      });
      const snapshot = pendingRead();
      // A refresh and a snapshot can disagree in either direction. The
      // second snapshot reads after both, without recording another visit.
      vi.mocked(api.contacts.contactsEditSnapshotList)
        .mockImplementationOnce(async () => {
          await snapshot.promise;
          return { data: { ...original, is_favorite: false } };
        })
        .mockResolvedValueOnce({
          data: { ...original, is_favorite: confirmed },
        });
      fireEvent.click(await screen.findByRole("button", { name: /edit/i }));
      await waitFor(() =>
        expect(api.contacts.contactsEditSnapshotList).toHaveBeenCalledTimes(1),
      );
      refresh.resolve();
      await refreshed;
      snapshot.resolve();
      if (changed) {
        await screen.findByText("Error");
        expect(screen.queryByLabelText("First name")).toBeNull();
        expect(client.getQueryData(linkedKeys[0])).toBeUndefined();
      } else {
        expect(await screen.findByLabelText("First name")).toHaveValue("John");
      }
      expect(client.getQueryData(detailKey)).toEqual({
        ...original,
        first_name: changed ? "Cedar" : "John",
        is_favorite: confirmed,
      });
      expect(api.contacts.contactsEditSnapshotList).toHaveBeenCalledTimes(
        changed ? 1 : 2,
      );
      expect(api.contacts.contactsDetail).toHaveBeenCalledTimes(1);
      expect(api.contacts.contactsUpdate).not.toHaveBeenCalled();
    },
  );

  it.each(
    ["committed", "not delivered", "later write", "read failed"].flatMap(
      (result) => [false, true].map((favorite) => ({ result, favorite })),
    ),
  )(
    "recovers a lost profile response without resubmission: $result, favorite=$favorite",
    async ({ result, favorite }) => {
      const client = createTestQueryClient();
      vi.mocked(api.contacts.contactsDetail).mockResolvedValueOnce({
        data: original,
      });
      vi.mocked(api.contacts.contactsUpdate).mockRejectedValueOnce({
        code: "NETWORK_ERROR",
        message: "Lost response",
      });
      const read = pendingRead();
      vi.mocked(api.contacts.contactsEditSnapshotList)
        .mockResolvedValueOnce({ data: { ...original, is_favorite: false } })
        .mockImplementationOnce(async () => {
          await read.promise;
          if (result === "read failed") throw new Error("No snapshot");
          return {
            data: {
              ...original,
              first_name: result === "not delivered" ? "John" : "Maple",
              is_favorite: favorite,
            },
          };
        });
      renderWithProviders(client);
      await screen.findByRole("heading", { name: "John" });
      fireEvent.click(await screen.findByRole("button", { name: /edit/i }));
      fireEvent.change(await screen.findByLabelText("First name"), {
        target: { value: "Maple" },
      });
      expect(client.getQueryData(detailKey)).toEqual({
        ...original,
        is_favorite: false,
      });
      const otherKey = ["vaults", "v2", "calendar"];
      for (const key of [...linkedKeys, otherKey]) client.setQueryData(key, []);
      fireEvent.click(screen.getByRole("button", { name: /save/i }));
      await waitFor(() =>
        expect(api.contacts.contactsUpdate).toHaveBeenCalledTimes(1),
      );
      if (result === "later write") {
        await waitFor(() =>
          expect(api.contacts.contactsEditSnapshotList).toHaveBeenCalledTimes(
            2,
          ),
        );
        client.setQueryData(detailKey, { ...original, first_name: "Pine" });
      }
      read.resolve();
      await screen.findByText("Lost response");
      expect(screen.getByLabelText("First name")).toHaveValue("Maple");
      fireEvent.click(screen.getByRole("button", { name: /cancel/i }));
      const expected =
        result === "later write"
          ? "Pine"
          : result === "committed"
            ? "Maple"
            : "John";
      await screen.findByRole("heading", { name: expected });
      expect(client.getQueryData(detailKey)).toEqual({
        ...original,
        first_name: expected,
        // The opening snapshot cleared the favorite. A failed read keeps
        // that choice, and a later local write supersedes the recovery.
        is_favorite:
          result === "later write" || (result !== "read failed" && favorite),
      });
      expect(client.getQueryState(detailKey)?.isInvalidated).toBe(
        result === "read failed",
      );
      for (const key of linkedKeys)
        expect(client.getQueryState(key)?.isInvalidated).toBe(true);
      expect(client.getQueryState(otherKey)?.isInvalidated).toBe(false);
      expect(api.contacts.contactsDetail).toHaveBeenCalledTimes(1);
      expect(api.contacts.contactsEditSnapshotList).toHaveBeenCalledTimes(2);
      expect(api.contacts.contactsUpdate).toHaveBeenCalledTimes(1);
    },
  );

  it("replaces a pending initial reminder read after losing the profile reply", async () => {
    const client = createTestQueryClient();
    renderWithProviders(client);
    await screen.findByRole("heading", { name: "John" });
    fireEvent.click(await screen.findByRole("button", { name: /edit/i }));
    fireEvent.change(await screen.findByLabelText("First name"), {
      target: { value: "Maple" },
    });
    const old = pendingRead();
    const load = vi
      .fn()
      .mockImplementationOnce(async () => {
        await old.promise;
        return [{ day: 1 }];
      })
      .mockResolvedValue([{ day: 2 }]);
    const observer = new QueryObserver(client, {
      queryKey: linkedKeys[1],
      queryFn: load,
    });
    const unsubscribe = observer.subscribe(() => {});
    try {
      expect(load).toHaveBeenCalledOnce();
      vi.mocked(api.contacts.contactsUpdate).mockRejectedValueOnce({
        code: "INTERNAL_ERROR",
        message: "Unknown result",
      });
      fireEvent.click(screen.getByRole("button", { name: /save/i }));
      await waitFor(() => expect(load).toHaveBeenCalledTimes(2));
      await screen.findByText("Unknown result");
      old.resolve();
      await load.mock.results[0].value;
      expect(client.getQueryData(linkedKeys[1])).toEqual([{ day: 2 }]);
      expect(api.contacts.contactsUpdate).toHaveBeenCalledOnce();
    } finally {
      old.resolve();
      unsubscribe();
    }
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

  it("keeps a structured name editable without inventing a given name", async () => {
    const data = { id: "c1", prefix: "Dr", middle_name: "Rose", suffix: "II" };
    vi.mocked(api.contacts.contactsDetail).mockResolvedValue({ data });
    vi.mocked(api.contacts.contactsEditSnapshotList).mockResolvedValue({ data });
    renderWithProviders();
    await screen.findByRole("heading", { name: "Dr Rose II", level: 2 });
    fireEvent.click(await screen.findByRole("button", { name: /edit/i }));
    fireEvent.change(await screen.findByDisplayValue("II"), {
      target: { value: "III" },
    });
    fireEvent.click(await screen.findByRole("button", { name: /save/i }));
    await waitFor(() =>
      expect(api.contacts.contactsUpdate).toHaveBeenCalledWith(
        "v1",
        "c1",
        expect.objectContaining({ suffix: "III", changed_fields: ["suffix"] }),
      ),
    );
  }, CONTACT_EDIT_VALIDATION_TIMEOUT_MS);

  it.each(["labels", "in flight", "given name"])(
    "validates the last accepted structured profile when retrying %s",
    async (mode) => {
      const data = { id: "c1", last_name: "Hill", suffix: "II" };
      vi.mocked(api.contacts.contactsDetail).mockResolvedValue({ data });
      vi.mocked(api.contacts.contactsEditSnapshotList).mockResolvedValue({
        data,
      });
      const labels = vi.mocked(api.contactLabels.contactsLabelsCreate);
      const update = vi.mocked(api.contacts.contactsUpdate);
      const pending = pendingRead();
      update.mockImplementationOnce(async () => {
        await pending.promise;
        return { data };
      });
      labels.mockRejectedValueOnce(new Error("Label unavailable"));
      renderWithProviders();
      await screen.findByRole("heading", { name: /Hill/, level: 2 });
      fireEvent.click(await screen.findByRole("button", { name: /edit/i }));
      const suffix = await screen.findByDisplayValue("II");
      const first = await screen.findByLabelText("First name");
      if (mode === "given name") {
        fireEvent.change(first, { target: { value: "June" } });
      }
      fireEvent.change(suffix, { target: { value: "III" } });
      fireEvent.mouseDown(
        await screen.findByRole("combobox", { name: "Labels" }),
      );
      fireEvent.click(await screen.findByText("Friends"));
      const save = await screen.findByRole("button", { name: /save/i });
      fireEvent.click(save);
      await waitFor(() => expect(update).toHaveBeenCalledTimes(1));
      if (mode === "in flight") {
        fireEvent.change(suffix, { target: { value: "IV" } });
      }
      pending.resolve();
      await screen.findByText("Label unavailable");
      expect(labels).toHaveBeenNthCalledWith(
        1,
        "v1",
        "c1",
        { label_id: 8 },
        { headers: { "Idempotency-Key": "friends-label-add" } },
      );
      expect(suffix).toHaveValue(mode === "in flight" ? "IV" : "III");
      if (mode === "given name") {
        // The imported exception ends once the user commits a given name.
        fireEvent.change(first, { target: { value: "" } });
        fireEvent.click(save);
        await screen.findAllByText(/First name or nickname is required/i);
        expect(update).toHaveBeenCalledTimes(1);
        expect(labels).toHaveBeenCalledTimes(1);
        return;
      }
      fireEvent.click(save);
      await waitFor(() => expect(labels).toHaveBeenCalledTimes(2));
      expect(api.contacts.contactsProfileSubmissionsCreate).toHaveBeenCalledWith(
        "v1",
        "c1",
        {
          kind: "label",
          target_id: 8,
          previous_submission_id: "friends-label-add",
        },
      );
      expect(labels).toHaveBeenLastCalledWith(
        "v1",
        "c1",
        { label_id: 8 },
        { headers: { "Idempotency-Key": "friends-label-retry" } },
      );
      expect(update).toHaveBeenCalledTimes(mode === "in flight" ? 2 : 1);
      if (mode === "in flight") {
        expect(update).toHaveBeenLastCalledWith(
          "v1",
          "c1",
          expect.objectContaining({ suffix: "IV", changed_fields: ["suffix"] }),
        );
      }
      await screen.findByText("Contact updated");
      await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
      expect(screen.queryByLabelText("First name")).toBeNull();
    },
    CONTACT_EDIT_VALIDATION_TIMEOUT_MS,
  );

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
          { headers: { "Idempotency-Key": "friends-label-add" } },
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
