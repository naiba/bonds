import { describe, expect, it } from "vitest";
import { markdownSourceOffset } from "@/components/markdown/markdownCaret";

describe("markdownSourceOffset", () => {
  it("maps plain text one-to-one", () => {
    expect(markdownSourceOffset("Has a dog", "Has a dog", 4)).toBe(4);
  });

  it("skips Markdown syntax that is not rendered", () => {
    const source = "Works at **Acme** since 2021";
    const rendered = "Works at Acme since 2021";
    expect(markdownSourceOffset(source, rendered, 9)).toBe(9);
    expect(markdownSourceOffset(source, rendered, 15)).toBe(19);
    expect(markdownSourceOffset(source, rendered, 0)).toBe(0);
  });

  it("skips escape characters of legacy plain-text notes", () => {
    expect(markdownSourceOffset("Line \\*two\\*", "Line *two*", 7)).toBe(8);
  });

  it("falls back to the end when the rendered text does not match", () => {
    expect(markdownSourceOffset("abc", "xyz", 2)).toBe(3);
  });
});
