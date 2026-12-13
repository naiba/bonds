import { describe, expect, it } from "vitest";
import {
  applyMarkdownTextReplacement,
  continueMarkdownList,
} from "@/components/markdown/markdownListContinuation";

// "|" marks the caret (or both ends of a selection) in the test text.
function pressEnter(textWithCaret: string): string | null {
  const start = textWithCaret.indexOf("|");
  const secondBar = textWithCaret.indexOf("|", start + 1);
  const end = secondBar === -1 ? start : secondBar - 1;
  const text = textWithCaret.replaceAll("|", "");
  const replacement = continueMarkdownList(text, start, end);
  if (!replacement) return null;
  const result = applyMarkdownTextReplacement(text, replacement);
  return `${result.slice(0, replacement.caret)}|${result.slice(replacement.caret)}`;
}

describe("continueMarkdownList", () => {
  it("continues bullets with the same marker", () => {
    expect(pressEnter("- one|")).toBe("- one\n- |");
    expect(pressEnter("* one|")).toBe("* one\n* |");
    expect(pressEnter("+ one|")).toBe("+ one\n+ |");
  });

  it("keeps the indentation of nested bullets", () => {
    expect(pressEnter("- one\n    - two|")).toBe("- one\n    - two\n    - |");
    expect(pressEnter("- one\n    * two|\n- three")).toBe(
      "- one\n    * two\n    * |\n- three",
    );
    expect(pressEnter("- one\n\t- two|")).toBe("- one\n\t- two\n\t- |");
  });

  it("numbers ordered items one higher", () => {
    expect(pressEnter("1. one|")).toBe("1. one\n2. |");
    expect(pressEnter("9) nine|")).toBe("9) nine\n10) |");
    expect(pressEnter("  3.  three|")).toBe("  3.  three\n  4.  |");
  });

  it("starts an unchecked task after a task item", () => {
    expect(pressEnter("- [ ] todo|")).toBe("- [ ] todo\n- [ ] |");
    expect(pressEnter("- [x] done|")).toBe("- [x] done\n- [ ] |");
    expect(pressEnter("1. [X] done|")).toBe("1. [X] done\n2. [ ] |");
  });

  it("moves the text after the caret into the new item", () => {
    expect(pressEnter("- buy |milk\n- tea")).toBe("- buy \n- |milk\n- tea");
    expect(pressEnter("- buy| milk")).toBe("- buy\n- |milk");
    expect(pressEnter("1. a|b|c")).toBe("1. a\n2. |c");
  });

  it("ends the list on an empty top-level item", () => {
    expect(pressEnter("- one\n- |")).toBe("- one\n|");
    expect(pressEnter("- one\n-|")).toBe("- one\n|");
    expect(pressEnter("1. one\n2. |\ntext")).toBe("1. one\n|\ntext");
    expect(pressEnter("- [ ] one\n- [ ] |")).toBe("- [ ] one\n|");
  });

  it("moves an empty nested item up to its parent's level", () => {
    expect(pressEnter("- one\n    - two\n    - |")).toBe(
      "- one\n    - two\n- |",
    );
    expect(pressEnter("1. one\n    - two\n    - |")).toBe(
      "1. one\n    - two\n2. |",
    );
    expect(pressEnter("- one\n    - two\n        - three\n        - |")).toBe(
      "- one\n    - two\n        - three\n    - |",
    );
    expect(pressEnter("text\n    - |")).toBe("text\n|");
  });

  it("keeps the normal Enter outside list items", () => {
    expect(pressEnter("plain text|")).toBeNull();
    expect(pressEnter("-not a list|")).toBeNull();
    expect(pressEnter("---|")).toBeNull();
    expect(pressEnter("* * *|")).toBeNull();
    expect(pressEnter("1.5 kg|")).toBeNull();
    expect(pressEnter("|")).toBeNull();
  });

  it("keeps the normal Enter with the caret inside the marker", () => {
    expect(pressEnter("|- one")).toBeNull();
    expect(pressEnter("  |  - one")).toBeNull();
    expect(pressEnter("1|0. ten")).toBeNull();
  });

  it("keeps the normal Enter for a selection over several lines", () => {
    expect(pressEnter("- o|ne\n- tw|o")).toBeNull();
  });

  it("keeps the normal Enter inside fenced code blocks", () => {
    expect(pressEnter("```\n- one|\n```")).toBeNull();
    expect(pressEnter("```\ncode\n```\n- one|")).toBe(
      "```\ncode\n```\n- one\n- |",
    );
  });
});
