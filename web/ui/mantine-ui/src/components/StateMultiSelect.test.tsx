// Copyright The Prometheus Authors

import { MantineProvider } from "@mantine/core";
import { fireEvent, render, screen } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { StateMultiSelect, StatePill } from "./StateMultiSelect";

const renderWithMantine = (ui: React.ReactElement) =>
  render(<MantineProvider>{ui}</MantineProvider>);

beforeEach(() => {
  Object.defineProperty(window, "matchMedia", {
    writable: true,
    value: vi.fn().mockImplementation((query: string) => ({
      matches: false,
      media: query,
      onchange: null,
      addListener: vi.fn(),
      removeListener: vi.fn(),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      dispatchEvent: vi.fn(),
    })),
  });
  Element.prototype.scrollIntoView = vi.fn();
});

describe("StatePill", () => {
  it("renders uppercase text and shows a remove button only when onRemove is provided", () => {
    const onRemove = vi.fn();
    const { rerender } = renderWithMantine(<StatePill value="up" />);

    const pillText = screen.getByText("up");
    expect(
      pillText.closest('[style*="text-transform: uppercase"]'),
    ).toBeTruthy();
    expect(
      screen.queryByRole("button", { hidden: true }),
    ).not.toBeInTheDocument();

    rerender(
      <MantineProvider>
        <StatePill value="up" onRemove={onRemove} />
      </MantineProvider>,
    );

    const removeButton = screen.getByRole("button", { hidden: true });
    fireEvent.click(removeButton);
    expect(onRemove).toHaveBeenCalledTimes(1);
  });
});

describe("StateMultiSelect", () => {
  const baseProps = {
    options: ["up", "down", "unknown"],
    optionClass: (opt: string) => `state-${opt}`,
    placeholder: "Select states",
  };

  it("shows placeholder when empty and formatted pills with counts when selected", () => {
    const { rerender } = renderWithMantine(
      <StateMultiSelect {...baseProps} values={[]} onChange={vi.fn()} />,
    );

    expect(screen.getByPlaceholderText("Select states")).toBeInTheDocument();

    rerender(
      <MantineProvider>
        <StateMultiSelect
          {...baseProps}
          values={["up", "down"]}
          optionCount={(opt) => (opt === "up" ? 4 : 1)}
          onChange={vi.fn()}
        />
      </MantineProvider>,
    );

    expect(
      screen.queryByPlaceholderText("Select states"),
    ).not.toBeInTheDocument();
    expect(screen.getAllByText("up (4)").length).toBeGreaterThanOrEqual(1);
    expect(screen.getAllByText("down (1)").length).toBeGreaterThanOrEqual(1);
  });

  it("toggles options on click, removes individual pills, and clears all selections", () => {
    const onChange = vi.fn();
    const { container } = renderWithMantine(
      <StateMultiSelect {...baseProps} values={["up"]} onChange={onChange} />,
    );

    // Open dropdown by clicking the pills input
    fireEvent.click(screen.getAllByText("up")[0]);

    // Checkmark renders only on the active option
    const activeOption = screen.getByRole("option", { name: "up" });
    const inactiveOption = screen.getByRole("option", { name: "down" });
    expect(activeOption).toHaveAttribute("data-combobox-active", "true");
    expect(activeOption.querySelector("svg")).toBeInTheDocument();
    expect(inactiveOption).not.toHaveAttribute("data-combobox-active", "true");
    expect(inactiveOption.querySelector("svg")).not.toBeInTheDocument();

    // Select an unselected option -> adds to values
    fireEvent.click(inactiveOption);
    expect(onChange).toHaveBeenLastCalledWith(["up", "down"]);

    // Click an already-selected option -> removes from values
    fireEvent.click(activeOption);
    expect(onChange).toHaveBeenLastCalledWith([]);

    // Remove button inside selected pill removes just that item
    const pillRemoveButtons = container.querySelectorAll(
      ".mantine-Pill-remove",
    );
    expect(pillRemoveButtons).toHaveLength(1);
    fireEvent.click(pillRemoveButtons[0]);
    expect(onChange).toHaveBeenLastCalledWith([]);

    // Clear button resets all selections
    const clearButton = container.querySelector(
      ".mantine-ComboboxClearButton-root, .mantine-InputClearButton-root",
    );
    expect(clearButton).toBeTruthy();
    fireEvent.click(clearButton!);
    expect(onChange).toHaveBeenLastCalledWith([]);
  });

  it("removes the last selected value on Backspace and does nothing when values is empty", () => {
    const onChange = vi.fn();
    const { container, rerender } = renderWithMantine(
      <StateMultiSelect
        {...baseProps}
        values={["up", "down"]}
        onChange={onChange}
      />,
    );

    const inputs = container.querySelectorAll("input");
    const targetInput = inputs[inputs.length - 1];
    const populatedBackspace = new KeyboardEvent("keydown", {
      key: "Backspace",
      bubbles: true,
      cancelable: true,
    });
    targetInput.dispatchEvent(populatedBackspace);
    expect(populatedBackspace.defaultPrevented).toBe(true);
    expect(onChange).toHaveBeenCalledTimes(1);
    expect(onChange).toHaveBeenCalledWith(["up"]);

    onChange.mockClear();
    rerender(
      <MantineProvider>
        <StateMultiSelect {...baseProps} values={[]} onChange={onChange} />
      </MantineProvider>,
    );

    const emptyInputs = container.querySelectorAll("input");
    const emptyTargetInput = emptyInputs[emptyInputs.length - 1];
    const emptyBackspace = new KeyboardEvent("keydown", {
      key: "Backspace",
      bubbles: true,
      cancelable: true,
    });
    emptyTargetInput.dispatchEvent(emptyBackspace);
    expect(emptyBackspace.defaultPrevented).toBe(false);
    expect(onChange).not.toHaveBeenCalled();
  });
});
