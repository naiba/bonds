type CaretPoint = { readonly node: Node; readonly offset: number };

type CaretLookupDocument = Document & {
  caretPositionFromPoint?: (
    x: number,
    y: number,
  ) => { readonly offsetNode: Node; readonly offset: number } | null;
  caretRangeFromPoint?: (x: number, y: number) => Range | null;
};

function caretPointAt(x: number, y: number): CaretPoint | null {
  const lookupDocument = document as CaretLookupDocument;
  const position = lookupDocument.caretPositionFromPoint?.(x, y);
  if (position) return { node: position.offsetNode, offset: position.offset };
  const range = lookupDocument.caretRangeFromPoint?.(x, y);
  if (range) return { node: range.startContainer, offset: range.startOffset };
  return null;
}

/**
 * 返回点击位置在 container 渲染文本中的字符偏移；浏览器不支持或点击落在容器外时返回 null。
 */
export function renderedTextOffsetAtPoint(
  container: HTMLElement,
  x: number,
  y: number,
): number | null {
  const caret = caretPointAt(x, y);
  if (!caret || !container.contains(caret.node)) return null;
  const range = document.createRange();
  range.setStart(container, 0);
  range.setEnd(caret.node, caret.offset);
  return range.toString().length;
}

/**
 * 把渲染文本中的偏移映射回 Markdown 源码位置：按顺序匹配两边相同的字符，
 * 跳过只存在于源码中的语法字符（如 **、\\、#）。纯文本与简单 Markdown 可精确定位；
 * 无法完整匹配时返回源码末尾。
 */
export function markdownSourceOffset(
  source: string,
  renderedText: string,
  renderedOffset: number,
): number {
  let sourceIndex = 0;
  let renderedIndex = 0;
  while (renderedIndex < renderedOffset && sourceIndex < source.length) {
    if (source[sourceIndex] === renderedText[renderedIndex]) {
      renderedIndex += 1;
    }
    sourceIndex += 1;
  }
  return renderedIndex === renderedOffset ? sourceIndex : source.length;
}
