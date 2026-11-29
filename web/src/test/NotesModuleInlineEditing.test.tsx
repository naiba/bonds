import { App as AntApp, ConfigProvider } from "antd";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { api } from "@/api";
import type { Note } from "@/api";
import NotesModule from "@/pages/contact/modules/NotesModule";

const appMessageMock = vi.hoisted(() => ({
  success: vi.fn(),
  error: vi.fn(),
  warning: vi.fn(),
}));

vi.mock("antd", async () => {
  const actual = await vi.importActual<typeof import("antd")>("antd");
  return {
    ...actual,
    App: Object.assign(actual.App, {
      useApp: () => ({ message: appMessageMock }),
    }),
  };
});

vi.mock("@/api", () => ({
  api: {
    notes: {
      contactsNotesList: vi.fn(),
      contactsNotesCreate: vi.fn(),
      contactsNotesUpdate: vi.fn(),
      contactsNotesDelete: vi.fn(),
    },
  },
  httpClient: { instance: { get: vi.fn() } },
}));

vi.mock("@/components/markdown/MarkdownEditor", () => ({
  default: (props: {
    readonly value: string;
    readonly onChange: (value: string) => void;
    readonly ariaLabel: string;
  }) => (
    <textarea
      aria-label={props.ariaLabel}
      value={props.value}
      onChange={(event) => props.onChange(event.target.value)}
    />
  ),
}));

const markdownNote: Note = {
  id: 7,
  title: "Work",
  body: "Works at **Acme** since 2021",
  body_format: "markdown",
  rendered_body: "<p>Works at <strong>Acme</strong> since 2021</p>",
  created_at: "2026-01-01T00:00:00Z",
};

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

async function startInlineEdit(user: ReturnType<typeof userEvent.setup>) {
  await user.click(await screen.findByText("Acme"));
  return screen.getByRole("textbox", { name: "Edit note text" });
}

describe("NotesModule inline editing", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(api.notes.contactsNotesList).mockResolvedValue({
      data: [markdownNote],
      meta: { page: 1, per_page: 15, total: 1, total_pages: 1 },
    });
    vi.mocked(api.notes.contactsNotesUpdate).mockResolvedValue({ data: {} });
    vi.mocked(api.notes.contactsNotesCreate).mockResolvedValue({ data: {} });
    vi.mocked(api.notes.contactsNotesDelete).mockResolvedValue({ data: {} });
  });

  it("edits the raw Markdown in place and saves on blur without a dialog", async () => {
    const user = userEvent.setup();
    renderNotes();

    const editor = await startInlineEdit(user);
    expect(editor).toHaveFocus();
    expect(editor).toHaveValue("Works at **Acme** since 2021");
    // jsdom 没有 caretPositionFromPoint，无法定位时光标落在末尾。
    expect((editor as HTMLTextAreaElement).selectionStart).toBe(28);
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

    await user.type(editor, " as CTO");
    await user.click(document.body);

    await waitFor(() =>
      expect(appMessageMock.success).toHaveBeenCalledWith("Note updated"),
    );
    expect(api.notes.contactsNotesUpdate).toHaveBeenCalledTimes(1);
    expect(api.notes.contactsNotesUpdate).toHaveBeenCalledWith(
      "101",
      "202",
      7,
      {
        title: "Work",
        body: "Works at **Acme** since 2021 as CTO",
        body_format: "markdown",
      },
    );
    expect(
      screen.queryByRole("textbox", { name: "Edit note text" }),
    ).not.toBeInTheDocument();
  });

  it("saves once with Ctrl+Enter even though the editor then loses focus", async () => {
    const user = userEvent.setup();
    renderNotes();

    const editor = await startInlineEdit(user);
    await user.type(editor, "!");
    await user.keyboard("{Control>}{Enter}{/Control}");
    await waitFor(() =>
      expect(appMessageMock.success).toHaveBeenCalledWith("Note updated"),
    );
    await user.click(document.body);

    expect(api.notes.contactsNotesUpdate).toHaveBeenCalledTimes(1);
    expect(vi.mocked(api.notes.contactsNotesUpdate).mock.calls[0][3]).toEqual({
      title: "Work",
      body: "Works at **Acme** since 2021!",
      body_format: "markdown",
    });
  });

  it("restores the previous text on Escape without saving on the following blur", async () => {
    const user = userEvent.setup();
    renderNotes();

    const editor = await startInlineEdit(user);
    await user.type(editor, " discarded");
    await user.keyboard("{Escape}");
    await user.click(document.body);

    expect(await screen.findByText("Acme")).toBeInTheDocument();
    expect(
      screen.queryByRole("textbox", { name: "Edit note text" }),
    ).not.toBeInTheDocument();
    expect(api.notes.contactsNotesUpdate).not.toHaveBeenCalled();
  });

  it("does not save an unchanged note", async () => {
    const user = userEvent.setup();
    renderNotes();

    await startInlineEdit(user);
    await user.click(document.body);

    expect(await screen.findByText("Acme")).toBeInTheDocument();
    expect(api.notes.contactsNotesUpdate).not.toHaveBeenCalled();
  });

  it("restores an emptied note instead of saving or deleting it", async () => {
    const user = userEvent.setup();
    renderNotes();

    const editor = await startInlineEdit(user);
    await user.clear(editor);
    await user.type(editor, "   ");
    await user.click(document.body);

    expect(appMessageMock.warning).toHaveBeenCalledWith(
      "A note cannot be empty. The previous text was restored.",
    );
    expect(await screen.findByText("Acme")).toBeInTheDocument();
    expect(api.notes.contactsNotesUpdate).not.toHaveBeenCalled();
    expect(api.notes.contactsNotesDelete).not.toHaveBeenCalled();
  });

  it("keeps the unsaved draft in the editor when saving fails", async () => {
    vi.mocked(api.notes.contactsNotesUpdate).mockRejectedValue({
      message: "save failed",
    });
    const user = userEvent.setup();
    renderNotes();

    const editor = await startInlineEdit(user);
    await user.type(editor, " draft");
    await user.click(document.body);

    await waitFor(() =>
      expect(appMessageMock.error).toHaveBeenCalledWith("save failed"),
    );
    const retainedEditor = screen.getByRole("textbox", {
      name: "Edit note text",
    });
    expect(retainedEditor).toHaveValue("Works at **Acme** since 2021 draft");
    expect(retainedEditor).toBeEnabled();
  });

  it("edits a legacy plain-text note as Markdown source", async () => {
    vi.mocked(api.notes.contactsNotesList).mockResolvedValue({
      data: [
        {
          id: 8,
          title: "",
          body: "Line one\nLine *two*",
          body_format: "plain" as const,
          created_at: "2026-01-01T00:00:00Z",
        },
      ],
      meta: { page: 1, per_page: 15, total: 1, total_pages: 1 },
    });
    const user = userEvent.setup();
    renderNotes();

    await user.click(await screen.findByText(/Line one/));
    const editor = screen.getByRole("textbox", { name: "Edit note text" });
    // 纯文本笔记的 Markdown 特殊字符被转义，保存后不会被渲染成强调。
    expect(editor).toHaveValue("Line one\nLine \\*two\\*");
    await user.click(document.body);
    expect(api.notes.contactsNotesUpdate).not.toHaveBeenCalled();
  });

  it("keeps delete behind the more-actions menu and a confirmation", async () => {
    const user = userEvent.setup();
    renderNotes();
    await screen.findByText("Acme");

    expect(
      screen.queryByRole("button", { name: "delete" }),
    ).not.toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: "edit" }),
    ).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "More actions" }));
    await user.click(await screen.findByRole("menuitem", { name: /Delete$/ }));
    const dialog = await screen.findByRole("dialog");
    expect(dialog).toHaveTextContent("Delete this note?");
    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));

    expect(api.notes.contactsNotesDelete).not.toHaveBeenCalled();
    expect(screen.getByText("Acme")).toBeInTheDocument();
  });

  it("places the caret at the clicked word inside the Markdown source", async () => {
    const user = userEvent.setup();
    renderNotes();
    const sinceText = (await screen.findByText(/since 2021/)).lastChild;
    if (sinceText === null) throw new Error("rendered text node missing");
    // 点击渲染文本 " since 2021" 中 "s" 之后的位置。
    // jsdom 未实现该 API，这里按浏览器的返回结构临时定义。
    Object.defineProperty(document, "caretPositionFromPoint", {
      configurable: true,
      value: vi.fn(() => ({ offsetNode: sinceText, offset: 2 })),
    });
    try {
      await user.click(screen.getByText("Acme"));
    } finally {
      Reflect.deleteProperty(document, "caretPositionFromPoint");
    }

    const editor = screen.getByRole("textbox", { name: "Edit note text" });
    expect(editor).toHaveFocus();
    // 源码 "Works at **Acme** s|ince 2021"：跳过两组 ** 后落在第 19 位。
    expect((editor as HTMLTextAreaElement).selectionStart).toBe(19);
    expect((editor as HTMLTextAreaElement).selectionEnd).toBe(19);
  });

  it("keeps the first note's draft when it fails to save while switching to another note", async () => {
    vi.mocked(api.notes.contactsNotesList).mockResolvedValue({
      data: [
        markdownNote,
        {
          id: 9,
          title: "",
          body: "Has a dog named Rex",
          body_format: "markdown",
          rendered_body: "<p>Has a dog named Rex</p>",
          created_at: "2026-01-02T00:00:00Z",
        },
      ],
      meta: { page: 1, per_page: 15, total: 2, total_pages: 1 },
    });
    let rejectFirstSave: ((reason: unknown) => void) | undefined;
    vi.mocked(api.notes.contactsNotesUpdate)
      .mockImplementationOnce(
        () =>
          new Promise((_resolve, reject) => {
            rejectFirstSave = reject;
          }),
      )
      .mockResolvedValue({ data: {} });
    const user = userEvent.setup();
    renderNotes();

    const editor = await startInlineEdit(user);
    await user.type(editor, " as CTO");
    await user.click(screen.getByText("Has a dog named Rex"));

    expect(api.notes.contactsNotesUpdate).toHaveBeenCalledTimes(1);
    const editors = screen.getAllByRole("textbox", { name: "Edit note text" });
    expect(editors).toHaveLength(1);
    expect(editors[0]).toHaveValue("Works at **Acme** since 2021 as CTO");

    rejectFirstSave?.({ message: "save failed" });
    await waitFor(() =>
      expect(appMessageMock.error).toHaveBeenCalledWith("save failed"),
    );
    const retained = screen.getByRole("textbox", { name: "Edit note text" });
    expect(retained).toHaveValue("Works at **Acme** since 2021 as CTO");
    await waitFor(() => expect(retained).toBeEnabled());

    // 保存失败后再次点击 B：不能用 B 替换仍未保存的 A 草稿。
    await user.click(screen.getByText("Has a dog named Rex"));
    expect(appMessageMock.warning).toHaveBeenCalledWith(
      "Save or cancel (Esc) the note you are editing first.",
    );
    const stillEditing = screen.getAllByRole("textbox", {
      name: "Edit note text",
    });
    expect(stillEditing).toHaveLength(1);
    expect(stillEditing[0]).toHaveValue("Works at **Acme** since 2021 as CTO");
    expect(stillEditing[0]).toHaveFocus();
    expect(api.notes.contactsNotesUpdate).toHaveBeenCalledTimes(1);

    await user.click(document.body);
    await waitFor(() =>
      expect(api.notes.contactsNotesUpdate).toHaveBeenCalledTimes(2),
    );
    expect(vi.mocked(api.notes.contactsNotesUpdate).mock.calls[1]).toEqual([
      "101",
      "202",
      7,
      {
        title: "Work",
        body: "Works at **Acme** since 2021 as CTO",
        body_format: "markdown",
      },
    ]);
    await waitFor(() =>
      expect(appMessageMock.success).toHaveBeenCalledWith("Note updated"),
    );
  });

  it("does not open the full editor of another note over a failed draft", async () => {
    vi.mocked(api.notes.contactsNotesList).mockResolvedValue({
      data: [
        markdownNote,
        {
          id: 9,
          title: "Pets",
          body: "Has a dog named Rex",
          body_format: "markdown",
          rendered_body: "<p>Has a dog named Rex</p>",
          created_at: "2026-01-02T00:00:00Z",
        },
      ],
      meta: { page: 1, per_page: 15, total: 2, total_pages: 1 },
    });
    vi.mocked(api.notes.contactsNotesUpdate).mockRejectedValue({
      message: "save failed",
    });
    const user = userEvent.setup();
    renderNotes();

    const editor = await startInlineEdit(user);
    await user.type(editor, " as CTO");
    await user.keyboard("{Control>}{Enter}{/Control}");
    await waitFor(() =>
      expect(appMessageMock.error).toHaveBeenCalledWith("save failed"),
    );

    const moreButtons = screen.getAllByRole("button", { name: "More actions" });
    await user.click(moreButtons[1]);
    await user.click(
      await screen.findByRole("menuitem", { name: /Open full editor$/ }),
    );

    expect(appMessageMock.warning).toHaveBeenCalledWith(
      "Save or cancel (Esc) the note you are editing first.",
    );
    expect(screen.queryByDisplayValue("Pets")).not.toBeInTheDocument();
    expect(screen.getByRole("textbox", { name: "Edit note text" })).toHaveValue(
      "Works at **Acme** since 2021 as CTO",
    );
  });

  it("switches to another note after the unsaved draft is cancelled with Escape", async () => {
    vi.mocked(api.notes.contactsNotesList).mockResolvedValue({
      data: [
        markdownNote,
        {
          id: 9,
          title: "",
          body: "Has a dog named Rex",
          body_format: "markdown",
          rendered_body: "<p>Has a dog named Rex</p>",
          created_at: "2026-01-02T00:00:00Z",
        },
      ],
      meta: { page: 1, per_page: 15, total: 2, total_pages: 1 },
    });
    const user = userEvent.setup();
    renderNotes();

    const editor = await startInlineEdit(user);
    await user.type(editor, " discarded");
    await user.keyboard("{Escape}");
    await user.click(screen.getByText("Has a dog named Rex"));

    expect(screen.getByRole("textbox", { name: "Edit note text" })).toHaveValue(
      "Has a dog named Rex",
    );
    expect(appMessageMock.warning).not.toHaveBeenCalled();
    expect(api.notes.contactsNotesUpdate).not.toHaveBeenCalled();
  });

  it("does not offer inline editing or actions in read-only mode", async () => {
    const user = userEvent.setup();
    renderNotes(true);

    await user.click(await screen.findByText("Acme"));

    expect(
      screen.queryByRole("textbox", { name: "Edit note text" }),
    ).not.toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: "More actions" }),
    ).not.toBeInTheDocument();
  });

  it("creates a note from the add dialog with Ctrl+Enter", async () => {
    const user = userEvent.setup();
    renderNotes();
    await screen.findByText("Acme");

    await user.click(screen.getByRole("button", { name: /add/i }));
    await user.type(
      screen.getByRole("textbox", { name: "Write your note…" }),
      "Has a dog named Rex",
    );
    await user.keyboard("{Control>}{Enter}{/Control}");

    await waitFor(() =>
      expect(api.notes.contactsNotesCreate).toHaveBeenCalledWith("101", "202", {
        title: "",
        body: "Has a dog named Rex",
        body_format: "markdown",
      }),
    );
    expect(api.notes.contactsNotesCreate).toHaveBeenCalledTimes(1);
  });
});
