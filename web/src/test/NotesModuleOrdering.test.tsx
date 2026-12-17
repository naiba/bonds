import { App as AntApp, ConfigProvider } from "antd";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { api } from "@/api";
import type { Note } from "@/api";
import NotesModule from "@/pages/contact/modules/NotesModule";

vi.mock("@/api", () => ({
  api: {
    notes: {
      contactsNotesList: vi.fn(),
      contactsNotesCreate: vi.fn(),
      contactsNotesUpdate: vi.fn(),
      contactsNotesDelete: vi.fn(),
      contactsNotesMoveCreate: vi.fn(),
    },
  },
  httpClient: { instance: { get: vi.fn() } },
}));

vi.mock("@/components/markdown/MarkdownEditor", () => ({
  default: () => null,
}));

function makeNote(id: number): Note {
  return {
    id,
    title: `Note ${id}`,
    body: `Body ${id}`,
    body_format: "markdown",
    rendered_body: `<p>Body ${id}</p>`,
    created_at: "2026-01-01T00:00:00Z",
  };
}

function mockNotePages(total: number) {
  vi.mocked(api.notes.contactsNotesList).mockImplementation(
    async (_vaultId, _contactId, query) => {
      const page = query?.page ?? 1;
      const perPage = query?.per_page ?? 15;
      const start = (page - 1) * perPage;
      const ids = Array.from(
        { length: Math.max(0, Math.min(perPage, total - start)) },
        (_, index) => start + index + 1,
      );
      return {
        data: ids.map(makeNote),
        meta: {
          page,
          per_page: perPage,
          total,
          total_pages: Math.ceil(total / perPage),
        },
      };
    },
  );
}

function renderNotes(readOnly = false) {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false, gcTime: 0 },
      mutations: { retry: false },
    },
  });
  return render(
    <QueryClientProvider client={queryClient}>
      <ConfigProvider>
        <AntApp>
          <MemoryRouter>
            <NotesModule vaultId={101} contactId={202} readOnly={readOnly} />
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>
    </QueryClientProvider>,
  );
}

// antd keeps closed dropdowns in the DOM; return the menu that is open now.
async function openActionsOf(
  user: ReturnType<typeof userEvent.setup>,
  noteTitle: string,
): Promise<HTMLElement> {
  const item = (await screen.findByText(noteTitle)).closest(".ant-list-item");
  expect(item).not.toBeNull();
  await user.click(
    within(item as HTMLElement).getByRole("button", { name: "More actions" }),
  );
  let menu: HTMLElement | undefined;
  await waitFor(() => {
    const open = document.querySelectorAll<HTMLElement>(
      ".ant-dropdown:not(.ant-dropdown-hidden) [role='menu']",
    );
    menu = open[open.length - 1];
    expect(menu).toBeDefined();
  });
  return menu as HTMLElement;
}

function lastListedPage(): number | undefined {
  const calls = vi.mocked(api.notes.contactsNotesList).mock.calls;
  return calls[calls.length - 1]?.[2]?.page;
}

// Issue #331: notes are reordered with "Move up" / "Move down" in the menu.
describe("NotesModule ordering", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(api.notes.contactsNotesMoveCreate).mockResolvedValue({
      data: {},
    });
  });

  it("offers only the moves that exist at the ends of the list", async () => {
    mockNotePages(3);
    const user = userEvent.setup();
    renderNotes();

    const firstMenu = await openActionsOf(user, "Note 1");
    expect(within(firstMenu).queryByText("Move up")).not.toBeInTheDocument();
    expect(within(firstMenu).getByText("Move down")).toBeInTheDocument();
    await user.keyboard("{Escape}");

    const lastMenu = await openActionsOf(user, "Note 3");
    expect(within(lastMenu).getByText("Move up")).toBeInTheDocument();
    expect(within(lastMenu).queryByText("Move down")).not.toBeInTheDocument();
  });

  it("moves a note and reloads the list", async () => {
    mockNotePages(3);
    const user = userEvent.setup();
    renderNotes();

    const menu = await openActionsOf(user, "Note 2");
    const listCallsBefore = vi.mocked(api.notes.contactsNotesList).mock.calls
      .length;
    await user.click(within(menu).getByText("Move up"));

    await waitFor(() =>
      expect(api.notes.contactsNotesMoveCreate).toHaveBeenCalledWith(
        "101",
        "202",
        2,
        { direction: "up" },
      ),
    );
    await waitFor(() =>
      expect(
        vi.mocked(api.notes.contactsNotesList).mock.calls.length,
      ).toBeGreaterThan(listCallsBefore),
    );
    expect(lastListedPage()).toBe(1);
  });

  it("follows a note moved up from the top of page 2 to page 1", async () => {
    mockNotePages(16);
    const user = userEvent.setup();
    renderNotes();

    await screen.findByText("Note 1");
    // Ant Design 6.7 handles clicks on the page button, not its titled list item.
    await user.click(screen.getByRole("button", { name: "Page 2" }));
    const menu = await openActionsOf(user, "Note 16");
    // Note 16 is the last note overall, but not the first: only "Move up".
    expect(within(menu).queryByText("Move down")).not.toBeInTheDocument();
    await user.click(within(menu).getByText("Move up"));

    await waitFor(() =>
      expect(api.notes.contactsNotesMoveCreate).toHaveBeenCalledWith(
        "101",
        "202",
        16,
        { direction: "up" },
      ),
    );
    expect(await screen.findByText("Note 1")).toBeInTheDocument();
    expect(lastListedPage()).toBe(1);
  });

  it("follows a note moved down from the bottom of page 1 to page 2", async () => {
    mockNotePages(16);
    const user = userEvent.setup();
    renderNotes();

    const menu = await openActionsOf(user, "Note 15");
    await user.click(within(menu).getByText("Move down"));

    await waitFor(() =>
      expect(api.notes.contactsNotesMoveCreate).toHaveBeenCalledWith(
        "101",
        "202",
        15,
        { direction: "down" },
      ),
    );
    expect(await screen.findByText("Note 16")).toBeInTheDocument();
    expect(lastListedPage()).toBe(2);
  });

  it("shows no move actions in read-only mode", async () => {
    mockNotePages(3);
    renderNotes(true);

    await screen.findByText("Note 2");
    expect(
      screen.queryByRole("button", { name: "More actions" }),
    ).not.toBeInTheDocument();
    expect(screen.queryByText("Move up")).not.toBeInTheDocument();
  });
});
