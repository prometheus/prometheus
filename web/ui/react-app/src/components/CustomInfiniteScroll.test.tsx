import React from 'react';
import { act, cleanup, render, screen } from '@testing-library/react';
import CustomInfiniteScroll, { InfiniteScrollItemsProps } from './CustomInfiniteScroll';

const Items = ({ items }: InfiniteScrollItemsProps<string>) => (
  <ul>
    {items.map((item) => (
      <li key={item}>{item}</li>
    ))}
  </ul>
);

const dataset = (prefix: string, count = 130) => Array.from({ length: count }, (_, i) => `${prefix}-${i}`);

// react-infinite-scroll-component v7 loads the next page when an IntersectionObserver
// reports that its sentinel is visible. jsdom does not implement IntersectionObserver,
// so record active observers and trigger them to simulate scrolling to the end.
let observers: Set<IntersectionObserverCallback>;
const originalIntersectionObserver = globalThis.IntersectionObserver;

beforeEach(() => {
  observers = new Set();
  globalThis.IntersectionObserver = class {
    private callback: IntersectionObserverCallback;
    readonly root = null;
    readonly rootMargin = '';
    readonly thresholds: ReadonlyArray<number> = [];

    constructor(callback: IntersectionObserverCallback) {
      this.callback = callback;
    }
    observe() {
      observers.add(this.callback);
    }
    unobserve() {
      observers.delete(this.callback);
    }
    disconnect() {
      observers.delete(this.callback);
    }
    takeRecords(): IntersectionObserverEntry[] {
      return [];
    }
  };
});

afterEach(() => {
  cleanup();
  globalThis.IntersectionObserver = originalIntersectionObserver;
});

function showSentinel() {
  for (const callback of Array.from(observers)) {
    callback([{ isIntersecting: true } as IntersectionObserverEntry], {} as IntersectionObserver);
  }
}

const scrollToEnd = () => act(showSentinel);

describe('CustomInfiniteScroll', () => {
  it('hides the loader immediately when the final page finishes loading', () => {
    render(<CustomInfiniteScroll allItems={dataset('item', 52)} child={Items} />);
    expect(screen.getAllByRole('listitem')).toHaveLength(50);
    expect(screen.getByText('loading...')).toBeTruthy();

    scrollToEnd();

    expect(screen.getAllByRole('listitem')).toHaveLength(52);
    expect(screen.queryByText('loading...')).toBeNull();
  });

  it('resets paging and the widget loading latch when a new source replaces a pending page', () => {
    const first = dataset('first');
    const second = dataset('second');
    const { rerender } = render(<CustomInfiniteScroll allItems={first} child={Items} />);
    expect(screen.getAllByRole('listitem')).toHaveLength(50);

    act(() => {
      showSentinel();
      rerender(<CustomInfiniteScroll allItems={second} child={Items} />);
    });

    expect(screen.getAllByRole('listitem')).toHaveLength(50);
    expect(screen.getByText('second-0')).toBeTruthy();

    scrollToEnd();
    expect(screen.getAllByRole('listitem')).toHaveLength(100);
    expect(screen.getByText('second-99')).toBeTruthy();
  });

  it.each([0, 12, 50, 51])('resets an expanded list to a %i-item source', (count) => {
    const { rerender } = render(<CustomInfiniteScroll allItems={dataset('old')} child={Items} />);
    scrollToEnd();
    expect(screen.getAllByRole('listitem')).toHaveLength(100);

    rerender(<CustomInfiniteScroll allItems={dataset('new', count)} child={Items} />);
    expect(screen.queryAllByRole('listitem')).toHaveLength(Math.min(count, 50));
    expect(screen.queryByText('loading...') !== null).toBe(count > 50);

    scrollToEnd();
    expect(screen.queryAllByRole('listitem')).toHaveLength(count);
    expect(screen.queryByText('loading...')).toBeNull();
  });
});
