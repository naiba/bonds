// Enter inside a Markdown list item of a plain textarea continues the list,
// like most Markdown editors. The result is a single text replacement so the
// caller can apply it through the browser's editing commands and keep undo.

export interface MarkdownTextReplacement {
  /** Start of the replaced range in the original text. */
  readonly from: number;
  /** End (exclusive) of the replaced range in the original text. */
  readonly to: number;
  readonly insert: string;
  /** Caret position in the text after the replacement. */
  readonly caret: number;
}

interface ListItemPrefix {
  readonly indent: string;
  readonly bullet: string | null;
  readonly number: number | null;
  readonly delimiter: string;
  readonly spacing: string;
  readonly hasCheckbox: boolean;
  /** Length of indent, marker, spacing and checkbox together. */
  readonly length: number;
}

// Marker followed by whitespace or the end of the line; an optional task
// checkbox follows the marker.
const LIST_ITEM_PATTERN =
  /^([ \t]*)(?:([-*+])|(\d{1,9})([.)]))(?:([ \t]+)(?:(\[[ xX]\])(?:[ \t]+|$))?|$)/;
const THEMATIC_BREAK_PATTERN = /^[ \t]*([-*_])(?:[ \t]*\1){2,}[ \t]*$/;
const CODE_FENCE_PATTERN = /^[ \t]*(```|~~~)/;

function parseListItem(line: string): ListItemPrefix | null {
  if (THEMATIC_BREAK_PATTERN.test(line)) return null;
  const match = LIST_ITEM_PATTERN.exec(line);
  if (!match) return null;
  const [prefix, indent, bullet, digits, delimiter, spacing, checkbox] = match;
  return {
    indent,
    bullet: bullet ?? null,
    number: digits === undefined ? null : Number(digits),
    delimiter: delimiter ?? "",
    spacing: spacing ?? " ",
    hasCheckbox: checkbox !== undefined,
    length: prefix.length,
  };
}

function nextItemPrefix(item: ListItemPrefix): string {
  const marker =
    item.number === null
      ? (item.bullet ?? "-")
      : `${item.number + 1}${item.delimiter}`;
  return `${item.indent}${marker}${item.spacing}${item.hasCheckbox ? "[ ] " : ""}`;
}

function indentWidth(indent: string): number {
  let width = 0;
  for (const character of indent) width += character === "\t" ? 4 : 1;
  return width;
}

function insideCodeFence(textBeforeLine: string): boolean {
  let open = false;
  for (const line of textBeforeLine.split("\n")) {
    if (CODE_FENCE_PATTERN.test(line)) open = !open;
  }
  return open;
}

// The item one level up: the nearest earlier list line with a smaller indent,
// as long as only list items and their indented continuation lines lie between.
function findParentItem(
  linesBefore: readonly string[],
  childIndent: number,
): ListItemPrefix | null {
  for (let index = linesBefore.length - 1; index >= 0; index -= 1) {
    const line = linesBefore[index];
    const item = parseListItem(line);
    if (item) {
      if (indentWidth(item.indent) < childIndent) return item;
      continue;
    }
    if (line.trim() === "") continue;
    const continuationIndent = indentWidth(/^[ \t]*/.exec(line)?.[0] ?? "");
    if (continuationIndent === 0) return null;
  }
  return null;
}

/**
 * Returns the replacement that Enter should make at the given selection, or
 * null when Enter should keep its normal behaviour (not in a list item, caret
 * inside the marker, selection over several lines, inside a code block).
 */
export function continueMarkdownList(
  text: string,
  selectionStart: number,
  selectionEnd: number,
): MarkdownTextReplacement | null {
  const lineStart = text.lastIndexOf("\n", selectionStart - 1) + 1;
  const nextNewline = text.indexOf("\n", selectionStart);
  const lineEnd = nextNewline === -1 ? text.length : nextNewline;
  if (selectionEnd > lineEnd) return null;

  const line = text.slice(lineStart, lineEnd);
  const item = parseListItem(line);
  if (!item) return null;
  if (selectionStart - lineStart < item.length) return null;
  if (insideCodeFence(text.slice(0, lineStart))) return null;

  if (line.slice(item.length).trim() === "") {
    // Enter on an empty item ends it: a nested item moves up to its parent's
    // level, a top-level item loses its marker and the list ends.
    const parent =
      item.indent === ""
        ? null
        : findParentItem(
            text.slice(0, Math.max(0, lineStart - 1)).split("\n"),
            indentWidth(item.indent),
          );
    const replacement = parent ? nextItemPrefix(parent) : "";
    return {
      from: lineStart,
      to: lineEnd,
      insert: replacement,
      caret: lineStart + replacement.length,
    };
  }

  // The text after the caret moves into the new item without the spaces that
  // separated it from the text before the caret.
  const movedText = text.slice(selectionEnd, lineEnd);
  const insert = `\n${nextItemPrefix(item)}${movedText.replace(/^[ \t]+/, "")}`;
  return {
    from: selectionStart,
    to: lineEnd,
    insert,
    caret:
      selectionStart + insert.length - movedText.replace(/^[ \t]+/, "").length,
  };
}

export function applyMarkdownTextReplacement(
  text: string,
  replacement: MarkdownTextReplacement,
): string {
  return (
    text.slice(0, replacement.from) +
    replacement.insert +
    text.slice(replacement.to)
  );
}
