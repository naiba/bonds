import { useRef, useState } from "react";
import { flushSync } from "react-dom";
import type { KeyboardEvent, MouseEvent } from "react";
import type { TextAreaRef } from "antd/es/input/TextArea";
import {
  Card,
  List,
  Button,
  Dropdown,
  Input,
  Modal,
  App,
  Empty,
  theme,
  Pagination,
} from "antd";
import {
  PlusOutlined,
  EditOutlined,
  DeleteOutlined,
  MoreOutlined,
  ArrowUpOutlined,
  ArrowDownOutlined,
} from "@ant-design/icons";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "@/api";
import type { Note, PaginationMeta, APIError } from "@/api";
import { useTranslation } from "react-i18next";
import { useDateFormat, formatDate } from "@/utils/dateFormat";
import MarkdownEditor from "@/components/markdown/MarkdownEditor";
import type { MarkdownEditorHandle } from "@/components/markdown/MarkdownEditor";
import MarkdownContent from "@/components/markdown/MarkdownContent";
import {
  markdownSourceOffset,
  renderedTextOffsetAtPoint,
} from "@/components/markdown/markdownCaret";
import {
  plainTextToMarkdown,
  plainTextToSafeHTML,
} from "@/components/markdown/markdownFormat";
import {
  applyMarkdownTextReplacement,
  continueMarkdownList,
} from "@/components/markdown/markdownListContinuation";
import type { MarkdownTextReplacement } from "@/components/markdown/markdownListContinuation";
import type { NormalizedFeedSource } from "@/utils/feedSourceLink";
import { invalidateFeedQueries } from "@/utils/queryInvalidation";
import {
  findTargetRecordPage,
  sourceRecordKey,
  useSourceRecordReveal,
  useTargetRecordPageSelection,
} from "../contactSourceRecord";
import { CONTACT_MODULE_TITLE_KEYS } from "./contactModuleTitleKeys";

type NotesQueryKey = readonly [
  "vaults",
  string | number,
  "contacts",
  string | number,
  "notes",
];

type NoteFormValues = {
  readonly title: string;
  readonly body: string;
  readonly body_format: "markdown";
};

type NoteMutationScope = {
  readonly vaultId: string;
  readonly contactId: string;
  readonly queryKey: NotesQueryKey;
};

type CreateNoteMutationOperation = NoteMutationScope & {
  readonly values: NoteFormValues;
};

type UpdateNoteMutationOperation = CreateNoteMutationOperation & {
  readonly noteId: number;
  readonly source: "inline" | "editor";
};

type DeleteNoteMutationOperation = NoteMutationScope & {
  readonly noteId: number;
};

type MoveNoteMutationOperation = NoteMutationScope & {
  readonly noteId: number;
  readonly direction: "up" | "down";
  // 移到相邻页时跟过去，让用户仍能看到这条笔记；null 表示留在当前页。
  readonly followToPage: number | null;
};

type InlineNoteDraft = {
  readonly noteId: number;
  readonly originalBody: string;
  readonly body: string;
};

function noteBodyAsMarkdown(note: Note): string {
  return note.body_format === "markdown"
    ? (note.body ?? "")
    : plainTextToMarkdown(note.body ?? "");
}

function isSaveShortcut(event: KeyboardEvent): boolean {
  return event.key === "Enter" && (event.ctrlKey || event.metaKey);
}

// 只有不带修饰键的 Enter 续写列表；Shift+Enter 保持普通换行，输入法组字时的 Enter 属于输入法。
function isListContinuationKey(event: KeyboardEvent): boolean {
  return (
    event.key === "Enter" &&
    !event.shiftKey &&
    !event.ctrlKey &&
    !event.metaKey &&
    !event.altKey &&
    !event.nativeEvent.isComposing &&
    event.keyCode !== 229
  );
}

// 优先用浏览器的编辑命令替换文本，这样 Ctrl+Z 还能撤销自动补出的列表符号（它触发的
// input 事件会经 onChange 更新草稿）。浏览器不支持或结果不符时，直接写入草稿。
function replaceTextareaRange(
  textarea: HTMLTextAreaElement,
  replacement: MarkdownTextReplacement,
  writeDraft: (value: string) => void,
): void {
  const expected = applyMarkdownTextReplacement(textarea.value, replacement);
  textarea.setSelectionRange(replacement.from, replacement.to);
  const applied =
    typeof document.execCommand === "function" &&
    (replacement.insert === ""
      ? document.execCommand("delete")
      : document.execCommand("insertText", false, replacement.insert)) &&
    textarea.value === expected;
  if (!applied) flushSync(() => writeDraft(expected));
  textarea.setSelectionRange(replacement.caret, replacement.caret);
}

// 鼠标点击时把渲染文本中的点击位置映射到 Markdown 源码；键盘进入或无法定位时放在末尾。
function caretInMarkdownSource(
  markdownBody: string,
  event: MouseEvent | KeyboardEvent,
): number {
  if (!("clientX" in event)) return markdownBody.length;
  const container = event.currentTarget as HTMLElement;
  const renderedOffset = renderedTextOffsetAtPoint(
    container,
    event.clientX,
    event.clientY,
  );
  if (renderedOffset === null) return markdownBody.length;
  return markdownSourceOffset(
    markdownBody,
    container.textContent ?? "",
    renderedOffset,
  );
}

export default function NotesModule({
  vaultId,
  contactId,
  readOnly = false,
  target,
}: {
  vaultId: string | number;
  contactId: string | number;
  readOnly?: boolean;
  target?: Extract<NormalizedFeedSource, { readonly module: "notes" }>;
}) {
  const [adding, setAdding] = useState(false);
  const [editingId, setEditingId] = useState<number | null>(null);
  const [title, setTitle] = useState("");
  const [body, setBody] = useState("");
  const editorRef = useRef<MarkdownEditorHandle>(null);
  const [inlineDraft, setInlineDraft] = useState<InlineNoteDraft | null>(null);
  // Escape 会先取消再让文本框失焦；没有这个标记，随后的 blur 会把刚被取消的草稿又保存出去。
  const inlineCancelledRef = useRef(false);
  // 失焦保存与点击另一条笔记发生在同一次交互里，isPending 状态还没刷新；
  // 用 ref 同步标记保存中，阻止切换到下一条笔记覆盖草稿（保存失败时草稿会丢失）。
  const inlineSavingRef = useRef(false);
  // 首次聚焦时把光标放到点击位置对应的源码处；之后的聚焦交给浏览器。
  const inlineInitialCaretRef = useRef<number | null>(null);
  const inlineEditorRef = useRef<TextAreaRef>(null);
  const [modalApi, modalContextHolder] = Modal.useModal();
  const [currentPage, setCurrentPage] = useState(1);
  const [pageSize] = useState(15);
  const queryClient = useQueryClient();
  const { message } = App.useApp();
  const { t } = useTranslation();
  const { token } = theme.useToken();
  const dateFormats = useDateFormat();
  const qk = [
    "vaults",
    vaultId,
    "contacts",
    contactId,
    "notes",
  ] as const satisfies NotesQueryKey;

  const { data: notesResponse, isLoading } = useQuery({
    queryKey: [...qk, currentPage, pageSize],
    queryFn: async (): Promise<{
      readonly items: Note[];
      readonly meta: PaginationMeta | undefined;
    }> => {
      const res = await api.notes.contactsNotesList(
        String(vaultId),
        String(contactId),
        { page: currentPage, per_page: pageSize },
      );
      return {
        items: res.data ?? [],
        meta: res.meta as PaginationMeta | undefined,
      };
    },
  });
  const notes: Note[] = notesResponse?.items ?? [];
  const total = notesResponse?.meta?.total ?? notes.length;
  const listPage = notesResponse?.meta?.page ?? currentPage;
  const listPageSize = notesResponse?.meta?.per_page ?? pageSize;
  const targetAvailable =
    target !== undefined && notes.some((note: Note) => note.id === target.id);

  useSourceRecordReveal(target, targetAvailable);

  const { data: targetPage } = useQuery({
    queryKey: [...qk, "source-target", target?.id],
    enabled: target !== undefined && notesResponse !== undefined,
    queryFn: async () => {
      if (!target || !notesResponse) return null;
      const targetPage = await findTargetRecordPage({
        targetId: target.id,
        initialPage: {
          page: notesResponse.meta?.page ?? currentPage,
          items: notesResponse.items,
          totalPages: notesResponse.meta?.total_pages ?? currentPage,
        },
        loadPage: async (page) => {
          const response = await api.notes.contactsNotesList(
            String(vaultId),
            String(contactId),
            {
              page,
              per_page: pageSize,
            },
          );
          return {
            page,
            items: response.data ?? [],
            totalPages: response.meta?.total_pages ?? page,
          };
        },
        getRecordId: (note: Note) => note.id,
      });
      return targetPage?.page ?? null;
    },
  });
  useTargetRecordPageSelection(
    target ? sourceRecordKey(target.kind, target.id) : null,
    targetPage,
    setCurrentPage,
  );

  const createMutation = useMutation({
    mutationFn: (operation: CreateNoteMutationOperation) =>
      api.notes.contactsNotesCreate(
        operation.vaultId,
        operation.contactId,
        operation.values,
      ),
    onSuccess: async (_data, operation) => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: operation.queryKey }),
        invalidateFeedQueries(queryClient, {
          vaultIds: [operation.vaultId],
          contacts: [
            { vaultId: operation.vaultId, contactId: operation.contactId },
          ],
        }),
      ]);
      // 新笔记在第一页；有未保存的内联草稿时留在当前页，避免把草稿藏起来。
      if (!inlineSavingRef.current && !hasVisibleUnsavedDraft()) {
        setCurrentPage(1);
      }
      resetForm();
      message.success(t("modules.notes.added"));
    },
    onError: (e: APIError) => message.error(e.message),
  });

  const updateMutation = useMutation({
    mutationFn: (operation: UpdateNoteMutationOperation) =>
      api.notes.contactsNotesUpdate(
        operation.vaultId,
        operation.contactId,
        operation.noteId,
        operation.values,
      ),
    onSuccess: async (_data, operation) => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: operation.queryKey }),
        invalidateFeedQueries(queryClient, {
          vaultIds: [operation.vaultId],
          contacts: [
            { vaultId: operation.vaultId, contactId: operation.contactId },
          ],
        }),
      ]);
      // 内联保存只关闭对应笔记的草稿；失焦保存期间用户可能已打开新增弹窗，不能顺带重置弹窗表单。
      if (operation.source === "inline") {
        setInlineDraft((draft) =>
          draft?.noteId === operation.noteId ? null : draft,
        );
      } else {
        resetForm();
      }
      message.success(t("modules.notes.updated"));
    },
    onError: (e: APIError) => message.error(e.message),
  });

  const deleteMutation = useMutation({
    mutationFn: (operation: DeleteNoteMutationOperation) =>
      api.notes.contactsNotesDelete(
        operation.vaultId,
        operation.contactId,
        operation.noteId,
      ),
    onSuccess: async (_data, operation) => {
      // 笔记已删除，它的内联草稿无处保存也无处显示，随之丢弃。
      setInlineDraft((draft) =>
        draft?.noteId === operation.noteId ? null : draft,
      );
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: operation.queryKey }),
        invalidateFeedQueries(queryClient, {
          vaultIds: [operation.vaultId],
          contacts: [
            { vaultId: operation.vaultId, contactId: operation.contactId },
          ],
        }),
      ]);
      message.success(t("modules.notes.deleted"));
    },
    onError: (e: APIError) => message.error(e.message),
  });

  const moveMutation = useMutation({
    mutationFn: (operation: MoveNoteMutationOperation) =>
      api.notes.contactsNotesMoveCreate(
        operation.vaultId,
        operation.contactId,
        operation.noteId,
        { direction: operation.direction },
      ),
    onSuccess: async (_data, operation) => {
      await queryClient.invalidateQueries({ queryKey: operation.queryKey });
      if (
        operation.followToPage !== null &&
        !inlineSavingRef.current &&
        !hasVisibleUnsavedDraft()
      ) {
        setCurrentPage(operation.followToPage);
      }
    },
    onError: (e: APIError) => message.error(e.message),
  });

  function resetForm() {
    setAdding(false);
    setEditingId(null);
    setTitle("");
    setBody("");
  }

  function startEdit(note: Note) {
    if (inlineDraftBlocksSwitch()) return;
    setEditingId(note.id ?? null);
    setTitle(note.title ?? "");
    setBody(noteBodyAsMarkdown(note));
    setAdding(false);
    setInlineDraft(null);
  }

  function mutationScope(): NoteMutationScope {
    return {
      vaultId: String(vaultId),
      contactId: String(contactId),
      queryKey: qk,
    };
  }

  // 未保存的草稿只有在它的编辑框显示在当前列表中时才算有效：用户能看到它，能重试或按 Esc。
  // 草稿所属笔记已不在列表中（例如被别处删除）时不能再拦截，否则当前页的笔记都无法编辑。
  function hasVisibleUnsavedDraft(): boolean {
    if (inlineDraft === null || inlineDraft.body === inlineDraft.originalBody) {
      return false;
    }
    return notes.some((note) => note.id === inlineDraft.noteId);
  }

  // 任何会替换或隐藏内联草稿的入口（切换笔记、完整编辑器、翻页）都必须先经过这里：
  // 保存进行中或仍有可见的未保存改动时拒绝，否则失败的草稿会被静默丢弃或藏到别的页。
  function inlineDraftBlocksSwitch(): boolean {
    if (inlineSavingRef.current) return true;
    if (!hasVisibleUnsavedDraft()) return false;
    message.warning(t("modules.notes.unsaved_inline_draft"));
    inlineEditorRef.current?.focus();
    return true;
  }

  function startInlineEdit(note: Note, event: MouseEvent | KeyboardEvent) {
    if (readOnly || note.id === undefined) return;
    // 点击正文中的链接应正常跳转，不进入编辑。
    if ((event.target as HTMLElement).closest("a")) return;
    if (inlineDraft?.noteId === note.id) return;
    if (inlineDraftBlocksSwitch()) return;
    const markdownBody = noteBodyAsMarkdown(note);
    inlineInitialCaretRef.current = caretInMarkdownSource(markdownBody, event);
    inlineCancelledRef.current = false;
    setInlineDraft({
      noteId: note.id,
      originalBody: markdownBody,
      body: markdownBody,
    });
  }

  function cancelInlineEdit() {
    inlineCancelledRef.current = true;
    setInlineDraft(null);
  }

  function commitInlineEdit(note: Note) {
    if (inlineCancelledRef.current || inlineDraft === null) return;
    if (inlineSavingRef.current) return;
    if (inlineDraft.body === inlineDraft.originalBody) {
      setInlineDraft(null);
      return;
    }
    // 清空正文不会触发删除：恢复原文，删除只能通过带确认的“更多”菜单。
    if (!inlineDraft.body.trim()) {
      setInlineDraft(null);
      message.warning(t("modules.notes.empty_body_restored"));
      return;
    }
    inlineSavingRef.current = true;
    updateMutation.mutate(
      {
        ...mutationScope(),
        noteId: inlineDraft.noteId,
        source: "inline",
        values: {
          title: note.title ?? "",
          body: inlineDraft.body,
          body_format: "markdown",
        },
      },
      {
        onSettled: () => {
          inlineSavingRef.current = false;
        },
      },
    );
  }

  // 顺序在服务端按整个联系人的笔记列表保存，所以首尾按全局位置判断，跨页同样适用。
  function noteCanMoveUp(indexOnPage: number): boolean {
    return (listPage - 1) * listPageSize + indexOnPage > 0;
  }

  function noteCanMoveDown(indexOnPage: number): boolean {
    return (listPage - 1) * listPageSize + indexOnPage < total - 1;
  }

  function moveNote(note: Note, indexOnPage: number, direction: "up" | "down") {
    if (note.id === undefined || moveMutation.isPending) return;
    const lastIndexOnPage = notes.length - 1;
    let followToPage: number | null = null;
    if (direction === "up" && indexOnPage === 0 && listPage > 1) {
      followToPage = listPage - 1;
    } else if (
      direction === "down" &&
      indexOnPage === lastIndexOnPage &&
      listPage * listPageSize < total
    ) {
      followToPage = listPage + 1;
    }
    moveMutation.mutate({
      ...mutationScope(),
      noteId: note.id,
      direction,
      followToPage,
    });
  }

  function confirmDelete(note: Note) {
    if (note.id === undefined) return;
    const noteId = note.id;
    modalApi.confirm({
      title: t("modules.notes.delete_confirm"),
      okText: t("common.delete"),
      okButtonProps: { danger: true },
      cancelText: t("common.cancel"),
      onOk: () => deleteMutation.mutate({ ...mutationScope(), noteId }),
    });
  }

  function handleSave() {
    if (createMutation.isPending || updateMutation.isPending) return;
    const currentBody = editorRef.current?.getValue() ?? body;
    if (!currentBody.trim()) return;
    if (editingId) {
      updateMutation.mutate({
        ...mutationScope(),
        noteId: editingId,
        source: "editor",
        values: { title, body: currentBody, body_format: "markdown" },
      });
    } else {
      createMutation.mutate({
        ...mutationScope(),
        values: { title, body: currentBody, body_format: "markdown" },
      });
    }
  }

  const showForm = !readOnly && (adding || editingId !== null);

  if (readOnly && !isLoading && notes.length === 0) return null;

  return (
    <Card
      title={
        <span style={{ fontWeight: 500 }}>{t(CONTACT_MODULE_TITLE_KEYS.notes)}</span>
      }
      styles={{
        header: { borderBottom: `1px solid ${token.colorBorderSecondary}` },
        body: { padding: "16px 24px" },
      }}
      extra={
        !readOnly &&
        !showForm && (
          <Button
            type="link"
            icon={<PlusOutlined />}
            onClick={() => setAdding(true)}
          >
            {t("modules.notes.add")}
          </Button>
        )
      }
    >
      <List
        loading={isLoading}
        dataSource={notes as Note[]}
        locale={{
          emptyText: <Empty description={t("modules.notes.no_notes")} />,
        }}
        split={false}
        renderItem={(note: Note, indexOnPage: number) => (
          <List.Item
            data-source-record={
              note.id ? sourceRecordKey("Note", note.id) : undefined
            }
            style={{
              borderRadius: token.borderRadius,
              padding: "10px 12px",
              marginBottom: 4,
              transition: "background 0.2s",
              cursor: "default",
            }}
            onMouseEnter={(e) => {
              e.currentTarget.style.background = token.colorFillQuaternary;
            }}
            onMouseLeave={(e) => {
              e.currentTarget.style.background = "transparent";
            }}
            actions={
              readOnly
                ? undefined
                : [
                    <Dropdown
                      key="more"
                      trigger={["click"]}
                      menu={{
                        items: [
                          {
                            key: "full-editor",
                            icon: <EditOutlined />,
                            label: t("modules.notes.open_full_editor"),
                            onClick: () => startEdit(note),
                          },
                          ...(noteCanMoveUp(indexOnPage)
                            ? [
                                {
                                  key: "move-up",
                                  icon: <ArrowUpOutlined />,
                                  label: t("modules.notes.move_up"),
                                  disabled: moveMutation.isPending,
                                  onClick: () =>
                                    moveNote(note, indexOnPage, "up"),
                                },
                              ]
                            : []),
                          ...(noteCanMoveDown(indexOnPage)
                            ? [
                                {
                                  key: "move-down",
                                  icon: <ArrowDownOutlined />,
                                  label: t("modules.notes.move_down"),
                                  disabled: moveMutation.isPending,
                                  onClick: () =>
                                    moveNote(note, indexOnPage, "down"),
                                },
                              ]
                            : []),
                          { type: "divider" },
                          {
                            key: "delete",
                            icon: <DeleteOutlined />,
                            danger: true,
                            label: t("common.delete"),
                            onClick: () => confirmDelete(note),
                          },
                        ],
                      }}
                    >
                      <Button
                        type="text"
                        size="small"
                        aria-label={t("modules.notes.more_actions")}
                        icon={<MoreOutlined />}
                      />
                    </Dropdown>,
                  ]
            }
          >
            <List.Item.Meta
              title={
                note.title?.trim() ? (
                  <span style={{ fontWeight: 500 }}>{note.title}</span>
                ) : undefined
              }
              description={
                <>
                  {inlineDraft !== null && inlineDraft.noteId === note.id ? (
                    <Input.TextArea
                      ref={inlineEditorRef}
                      autoFocus
                      autoSize={{ minRows: 2 }}
                      aria-label={t("modules.notes.inline_editor_label")}
                      value={inlineDraft.body}
                      disabled={updateMutation.isPending}
                      onFocus={(event) => {
                        const caret = inlineInitialCaretRef.current;
                        if (caret === null) return;
                        inlineInitialCaretRef.current = null;
                        event.currentTarget.setSelectionRange(caret, caret);
                      }}
                      onChange={(event) =>
                        setInlineDraft({
                          ...inlineDraft,
                          body: event.target.value,
                        })
                      }
                      onBlur={() => commitInlineEdit(note)}
                      onKeyDown={(event) => {
                        if (event.key === "Escape") {
                          event.preventDefault();
                          cancelInlineEdit();
                        } else if (isSaveShortcut(event)) {
                          event.preventDefault();
                          commitInlineEdit(note);
                        } else if (isListContinuationKey(event)) {
                          const textarea = event.currentTarget;
                          const replacement = continueMarkdownList(
                            textarea.value,
                            textarea.selectionStart,
                            textarea.selectionEnd,
                          );
                          if (!replacement) return;
                          event.preventDefault();
                          replaceTextareaRange(textarea, replacement, (value) =>
                            setInlineDraft({ ...inlineDraft, body: value }),
                          );
                        }
                      }}
                    />
                  ) : (
                    <div
                      role={readOnly ? undefined : "button"}
                      tabIndex={readOnly ? undefined : 0}
                      title={
                        readOnly
                          ? undefined
                          : t("modules.notes.inline_edit_hint")
                      }
                      style={{ cursor: readOnly ? undefined : "text" }}
                      onClick={(event) => startInlineEdit(note, event)}
                      onKeyDown={(event) => {
                        if (
                          event.key === "Enter" &&
                          event.target === event.currentTarget
                        ) {
                          event.preventDefault();
                          startInlineEdit(note, event);
                        }
                      }}
                    >
                      <MarkdownContent
                        vaultId={String(vaultId)}
                        html={
                          note.rendered_body ??
                          plainTextToSafeHTML(note.body ?? "")
                        }
                      />
                    </div>
                  )}
                  <div
                    style={{
                      fontSize: 12,
                      marginTop: 4,
                      color: token.colorTextQuaternary,
                    }}
                  >
                    {formatDate(note.created_at, dateFormats)}
                  </div>
                </>
              }
            />
          </List.Item>
        )}
      />
      <Pagination
        current={currentPage}
        pageSize={pageSize}
        total={total}
        onChange={(page) => {
          if (inlineDraftBlocksSwitch()) return;
          setCurrentPage(page);
        }}
        size="small"
        style={{ marginTop: 12, textAlign: "center" }}
        hideOnSinglePage
      />
      {modalContextHolder}
      <Modal
        title={
          editingId
            ? t("modules.notes.modal_edit")
            : t("modules.notes.modal_add")
        }
        open={showForm}
        onCancel={resetForm}
        onOk={handleSave}
        okText={editingId ? t("common.update") : t("common.save")}
        cancelText={t("common.cancel")}
        confirmLoading={createMutation.isPending || updateMutation.isPending}
        okButtonProps={{ disabled: !body.trim() }}
        width={760}
        destroyOnHidden
      >
        <Input
          placeholder={t("modules.notes.title_placeholder")}
          value={title}
          onChange={(e) => setTitle(e.target.value)}
          style={{ marginBottom: 12 }}
        />
        <div
          onKeyDownCapture={(event) => {
            if (isSaveShortcut(event)) {
              event.preventDefault();
              handleSave();
            }
          }}
        >
          <MarkdownEditor
            ref={editorRef}
            vaultId={String(vaultId)}
            contactId={String(contactId)}
            ariaLabel={t("modules.notes.body_placeholder")}
            placeholder={t("modules.notes.body_placeholder")}
            value={body}
            onChange={setBody}
            variant="compact"
          />
        </div>
      </Modal>
    </Card>
  );
}
