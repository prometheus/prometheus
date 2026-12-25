// Copyright The Prometheus Authors

import {
  autocompletion,
  currentCompletions,
  moveCompletionSelection,
  selectedCompletion,
  startCompletion,
} from "@codemirror/autocomplete";
import { EditorView } from "@codemirror/view";
import { fireEvent, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { selectCompletionOnHover } from "./completionHover";

let view: EditorView;

const option = (label: string) =>
  [...view.dom.querySelectorAll("li[role=option]")].find(
    (li) => li.textContent === label,
  )!;

const moveMouse = (target: Element, movementX: number, movementY: number) => {
  const event = new MouseEvent("mousemove", { bubbles: true });
  Object.defineProperties(event, {
    movementX: { value: movementX },
    movementY: { value: movementY },
  });
  fireEvent(target, event);
};

beforeEach(async () => {
  view = new EditorView({
    parent: document.body,
    extensions: [
      autocompletion({
        interactionDelay: 0,
        override: [
          () => ({
            from: 0,
            options: ["metric_a", "metric_b", "metric_c"].map((label) => ({
              label,
              info: `Help for ${label}`,
            })),
          }),
        ],
      }),
      selectCompletionOnHover,
    ],
  });
  startCompletion(view);
  await waitFor(() => expect(currentCompletions(view.state)).toHaveLength(3));
  await waitFor(() => expect(option("metric_c")).toBeInTheDocument());
});

afterEach(() => view.destroy());

describe("selectCompletionOnHover", () => {
  it("selects the hovered suggestion and shows its info", () => {
    expect(selectedCompletion(view.state)?.label).toBe("metric_a");

    moveMouse(option("metric_c").firstElementChild!, 0, 1);

    expect(selectedCompletion(view.state)?.label).toBe("metric_c");
    expect(option("metric_c")).toHaveAttribute("aria-selected", "true");
    expect(view.dom.querySelector(".cm-completionInfo")).toHaveTextContent(
      "Help for metric_c",
    );
  });

  it("keeps the keyboard selection when the pointer is resting", () => {
    moveCompletionSelection(true)(view);
    moveMouse(option("metric_c"), 0, 0);

    expect(selectedCompletion(view.state)?.label).toBe("metric_b");
  });

  it("continues keyboard navigation from the hovered suggestion", () => {
    moveMouse(option("metric_b"), 1, 0);
    moveCompletionSelection(true)(view);

    expect(selectedCompletion(view.state)?.label).toBe("metric_c");
  });

  it("ignores mouse movement outside the suggestions", () => {
    moveMouse(view.contentDOM, 1, 1);

    expect(selectedCompletion(view.state)?.label).toBe("metric_a");
  });
});
