// Copyright The Prometheus Authors

import { act, cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import CustomInfiniteScroll, {
  InfiniteScrollItemsProps,
} from "./CustomInfiniteScroll";

const Items = ({ items }: InfiniteScrollItemsProps<string>) => (
  <ul>
    {items.map((item) => (
      <li key={item}>{item}</li>
    ))}
  </ul>
);
const dataset = (prefix: string, count = 130) =>
  Array.from({ length: count }, (_, i) => `${prefix}-${i}`);

// The widget loads the next page when an IntersectionObserver reports that its
// sentinel is visible. jsdom has no IntersectionObserver, so the tests record
// the connected observers and report the sentinel as visible to simulate
// scrolling to the end of the list.
let observers: Set<IntersectionObserverCallback>;

beforeEach(() => {
  observers = new Set();
  vi.stubGlobal(
    "IntersectionObserver",
    class {
      constructor(private callback: IntersectionObserverCallback) {}
      observe() {
        observers.add(this.callback);
      }
      disconnect() {
        observers.delete(this.callback);
      }
    },
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function showSentinel() {
  for (const callback of [...observers]) {
    callback(
      [{ isIntersecting: true } as IntersectionObserverEntry],
      {} as IntersectionObserver,
    );
  }
}

const scrollToEnd = () => act(showSentinel);

describe("infinite scroll dataset changes", () => {
  it("resets paging and the widget loading latch when a new source replaces a pending page", () => {
    const first = dataset("first");
    const second = dataset("second");
    const { rerender } = render(
      <CustomInfiniteScroll allItems={first} child={Items} />,
    );
    expect(screen.getAllByRole("listitem")).toHaveLength(50);
    act(() => {
      showSentinel();
      rerender(<CustomInfiniteScroll allItems={second} child={Items} />);
    });
    expect(screen.getAllByRole("listitem")).toHaveLength(50);
    expect(screen.getByText("second-0")).toBeInTheDocument();
    scrollToEnd();
    expect(screen.getAllByRole("listitem")).toHaveLength(100);
    expect(screen.getByText("second-99")).toBeInTheDocument();
  });

  it.each([0, 12, 50, 51])(
    "resets an expanded list to a %i-item source",
    (count) => {
      const { rerender } = render(
        <CustomInfiniteScroll allItems={dataset("old")} child={Items} />,
      );
      scrollToEnd();
      expect(screen.getAllByRole("listitem")).toHaveLength(100);
      rerender(
        <CustomInfiniteScroll allItems={dataset("new", count)} child={Items} />,
      );
      expect(screen.queryAllByRole("listitem")).toHaveLength(
        Math.min(count, 50),
      );
      scrollToEnd();
      expect(screen.queryAllByRole("listitem")).toHaveLength(count);
    },
  );
});
