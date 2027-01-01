import { describe, it, expect } from "vitest";
import { formatContactName, formatContactInitials } from "@/utils/nameFormat";
import type { ContactNameFields } from "@/utils/nameFormat";

const fullContact: ContactNameFields = {
  first_name: "James",
  last_name: "Bond",
  middle_name: "Herbert",
  nickname: "007",
  maiden_name: "Muller",
  prefix: "Dr.",
  suffix: "III",
};

const minimalContact: ContactNameFields = {
  first_name: "Alice",
  last_name: "Smith",
};

describe("formatContactName", () => {
  it("formats first_name last_name", () => {
    expect(formatContactName("%first_name% %last_name%", fullContact)).toBe("Dr. James Bond III");
  });

  it("formats last_name first_name", () => {
    expect(formatContactName("%last_name% %first_name%", fullContact)).toBe("Dr. Bond James III");
  });

  it("formats with nickname in parentheses", () => {
    expect(formatContactName("%first_name% %last_name% (%nickname%)", fullContact)).toBe("Dr. James Bond (007) III");
  });

  it("formats nickname only", () => {
    expect(formatContactName("%nickname%", fullContact)).toBe("Dr. 007 III");
  });

  it("formats with maiden_name in parentheses", () => {
    expect(formatContactName("%first_name% (%maiden_name%) %last_name%", fullContact)).toBe("Dr. James (Muller) Bond III");
  });

  it("formats all fields", () => {
    expect(formatContactName("%first_name% %middle_name% %last_name%", fullContact)).toBe("Dr. James Herbert Bond III");
  });

  it("strips empty parentheses when nickname is empty", () => {
    const contact = { first_name: "Jane", last_name: "Doe", nickname: "" };
    expect(formatContactName("%first_name% %last_name% (%nickname%)", contact)).toBe("Jane Doe");
  });

  it("strips empty parentheses when nickname is null", () => {
    const contact = { first_name: "Jane", last_name: "Doe", nickname: null };
    expect(formatContactName("%first_name% %last_name% (%nickname%)", contact)).toBe("Jane Doe");
  });

  it("handles minimal contact without prefix/suffix", () => {
    expect(formatContactName("%first_name% %last_name%", minimalContact)).toBe("Alice Smith");
  });

  it("handles contact with only first_name", () => {
    expect(formatContactName("%first_name% %last_name%", { first_name: "Solo" })).toBe("Solo");
  });

  it("returns Unknown when all fields empty", () => {
    expect(formatContactName("%first_name% %last_name%", {})).toBe("Unknown");
  });

  it("returns Unknown for completely null contact", () => {
    expect(formatContactName("%first_name%", { first_name: null, last_name: null })).toBe("Unknown");
  });

  it("collapses extra whitespace", () => {
    expect(formatContactName("%first_name%  %middle_name%  %last_name%", { first_name: "A", last_name: "B" })).toBe("A B");
  });

  it("prefix only adds if present", () => {
    const noPrefixContact = { ...fullContact, prefix: null };
    expect(formatContactName("%first_name%", noPrefixContact)).toBe("James III");
  });

  it("suffix only adds if present", () => {
    const noSuffixContact = { ...fullContact, suffix: null };
    expect(formatContactName("%first_name%", noSuffixContact)).toBe("Dr. James");
  });

  it("handles conditional block with truthy field", () => {
    expect(formatContactName("%first_name% %last_name% {nickname? (%nickname%)}", fullContact)).toBe("Dr. James Bond (007) III");
  });

  it("omits conditional block content if field is falsy", () => {
    const noNickname = { ...fullContact, nickname: "" };
    expect(formatContactName("%first_name% %last_name% {nickname? (%nickname%)}", noNickname)).toBe("Dr. James Bond III");
  });

  it("omits conditional block content if field is null", () => {
    const noNickname = { ...fullContact, nickname: null };
    expect(formatContactName("%first_name% %last_name% {nickname? (%nickname%)}", noNickname)).toBe("Dr. James Bond III");
  });

  it("omits conditional block content if field is whitespace", () => {
    const noNickname = { ...fullContact, nickname: "   " };
    expect(formatContactName("%first_name% %last_name% {nickname? (%nickname%)}", noNickname)).toBe("Dr. James Bond III");
  });
});

describe("formatContactInitials", () => {
  it("keeps the first grapheme of a nickname absent from the name template", () => {
    for (const initial of ["𠮷", "👩🏽‍🚀", "E\u0301"]) {
      expect(formatContactInitials("%last_name%, %first_name%", {
        nickname: `  ${initial}garden`,
      })).toBe(initial);
    }
  });

  it("keeps graphemes in template order and takes only two populated fields", () => {
    expect(formatContactInitials("%last_name% {nickname? %nickname%} %first_name%", {
      last_name: "𠮷田", nickname: "👩🏽‍🚀 pilot", first_name: "Alice",
    })).toBe("𠮷👩🏽‍🚀");
    expect(formatContactInitials("%nickname%", { first_name: "e\u0301lan", last_name: "brook" })).toBe("E\u0301B");
    expect(formatContactInitials("%nickname%", { nickname: "  " })).toBe("?");
  });

  it("extracts initials from first_name last_name", () => {
    expect(formatContactInitials("%first_name% %last_name%", fullContact)).toBe("JB");
  });

  it("extracts initials from last_name first_name", () => {
    expect(formatContactInitials("%last_name% %first_name%", fullContact)).toBe("BJ");
  });

  it("limits to 2 characters", () => {
    expect(formatContactInitials("%first_name% %middle_name% %last_name%", fullContact)).toBe("JH");
  });

  it("extracts single initial for nickname only", () => {
    expect(formatContactInitials("%nickname%", fullContact)).toBe("0");
  });

  it("skips empty fields", () => {
    expect(formatContactInitials("%first_name% %last_name%", { first_name: "Alice" })).toBe("A");
  });

  it("returns ? for empty contact", () => {
    expect(formatContactInitials("%first_name% %last_name%", {})).toBe("?");
  });

  it("uppercases initials", () => {
    expect(formatContactInitials("%first_name% %last_name%", { first_name: "alice", last_name: "bob" })).toBe("AB");
  });

  it("handles initials with conditional blocks when truthy", () => {
    expect(formatContactInitials("%first_name% {nickname? (%nickname%)} %last_name%", fullContact)).toBe("J0");
  });

  it("handles initials with conditional blocks when falsy", () => {
    const noNickname = { ...fullContact, nickname: "" };
    expect(formatContactInitials("%first_name% {nickname? (%nickname%)} %last_name%", noNickname)).toBe("JB");
  });
});

it("uses the sole middle name for the display and initials", () => {
  const name = { middle_name: "Rose", prefix: "Dr", suffix: "II" };
  for (const order of ["%first_name% %last_name%", "%first_name% %middle_name%"]) {
    expect(formatContactName(order, name)).toBe("Dr Rose II");
    expect(formatContactInitials(order, name)).toBe("R");
  }
});

describe("templates without a populated name field", () => {
  const order = "%last_name%, %first_name% {nickname? (%nickname%)}";

  it("uses real components instead of leftover delimiters", () => {
    expect(formatContactName(order, { middle_name: "Rose" })).toBe("Rose");
    expect(formatContactName(order, { prefix: "Dr", middle_name: "Rose", suffix: "II" })).toBe("Dr Rose II");
    expect(formatContactName(order, { prefix: "Dr" })).toBe("Dr");
    expect(formatContactName(order, {})).toBe("Unknown");
    expect(formatContactName("%nickname%", minimalContact)).toBe("Alice Smith");
    expect(formatContactInitials("%nickname%", minimalContact)).toBe("AS");
    expect(formatContactName("%first_name%", { nickname: "Leaf" })).toBe("Leaf");
    expect(formatContactName("%first_name%", { maiden_name: "Grove" })).toBe("Grove");
  });

  it("keeps the user's populated template and literal separators", () => {
    expect(formatContactName(order, fullContact)).toBe("Dr. Bond, James (007) III");
    expect(formatContactName("[%middle_name%]", fullContact)).toBe("Dr. [Herbert] III");
  });
});
