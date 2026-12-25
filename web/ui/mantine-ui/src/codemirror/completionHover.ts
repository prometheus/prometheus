import {
  selectedCompletionIndex,
  setSelectedCompletion,
} from "@codemirror/autocomplete";
import { EditorView, ViewPlugin } from "@codemirror/view";

export const selectCompletionOnHover = ViewPlugin.define((view: EditorView) => {
  const onMouseMove = (event: MouseEvent) => {
    // Browsers also fire mousemove when the list opens or scrolls under a
    // resting pointer, which must not override the keyboard selection.
    if (event.movementX === 0 && event.movementY === 0) {
      return;
    }

    const option = (event.target as Element).closest(
      ".cm-tooltip-autocomplete > ul > li[role=option]",
    );
    const index = option?.id.match(/-(\d+)$/)?.[1];
    if (
      index !== undefined &&
      Number(index) !== selectedCompletionIndex(view.state)
    ) {
      view.dispatch({ effects: setSelectedCompletion(Number(index)) });
    }
  };

  view.dom.addEventListener("mousemove", onMouseMove);
  return {
    destroy: () => view.dom.removeEventListener("mousemove", onMouseMove),
  };
});
