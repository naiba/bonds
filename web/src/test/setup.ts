import "@testing-library/jest-dom/vitest";
import { afterAll } from "vitest";
import "../i18n";

// Ant Design Form ErrorList debounces error/warning updates with a 10ms
// setTimeout (useDelayState). When a file's last test finishes right after a
// submit, those timers can fire after jsdom is torn down on slow CI runners and
// React throws "window is not defined" as an unhandled error, failing the run
// even though every test passed. Let queued short timers run while the DOM
// still exists.
afterAll(async () => {
  await new Promise((resolve) => setTimeout(resolve, 50));
});

// Ant Design Collapse (rc-resize-observer) needs ResizeObserver
class ResizeObserverStub {
  observe() {}
  unobserve() {}
  disconnect() {}
}
window.ResizeObserver = window.ResizeObserver || ResizeObserverStub;

class MutationObserverStub {
  constructor() {}
  observe() {}
  disconnect() {}
  takeRecords(): MutationRecord[] {
    return [];
  }
}
window.MutationObserver = window.MutationObserver || MutationObserverStub;

Object.defineProperty(window, "matchMedia", {
  writable: true,
  value: (query: string) => ({
    matches: false,
    media: query,
    onchange: null,
    addListener: () => {},
    removeListener: () => {},
    addEventListener: () => {},
    removeEventListener: () => {},
    dispatchEvent: () => false,
  }),
});

Element.prototype.scrollIntoView = () => {};
