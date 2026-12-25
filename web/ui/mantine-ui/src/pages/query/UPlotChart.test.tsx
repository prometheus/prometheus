// Copyright The Prometheus Authors

import { StrictMode } from "react";
import { act, cleanup, render } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import uPlot from "uplot";
import { computePosition } from "@floating-ui/dom";
import UPlotChart, { UPlotChartProps } from "./UPlotChart";
import { getUPlotOptions } from "./uPlotChartHelpers";
import { setStackedOpts } from "./uPlotStackHelpers";
import { GraphDisplayMode } from "../../state/queryPageSlice";

const { charts, settings } = vi.hoisted(() => ({
  charts: [] as {
    options: uPlot.Options;
    data: uPlot.AlignedData;
    destroy: ReturnType<typeof vi.fn>;
  }[],
  settings: { theme: "light", useLocalTime: false },
}));
vi.mock("../../state/settingsSlice", () => ({ useSettings: () => settings }));
vi.mock("@mantine/core", async (original) => ({
  ...(await original<typeof import("@mantine/core")>()),
  useComputedColorScheme: () => settings.theme,
  Text: ({ children }: { children: React.ReactNode }) => (
    <span>{children}</span>
  ),
}));
vi.mock("uplot", () => ({
  default: vi.fn(function (options: uPlot.Options, data: uPlot.AlignedData) {
    expect(options.series).toHaveLength(data.length);
    const chart = { options, data, destroy: vi.fn() };
    charts.push(chart);
    return chart;
  }),
}));
vi.mock("@floating-ui/dom", async (original) => ({
  ...(await original<typeof import("@floating-ui/dom")>()),
  computePosition: vi.fn(),
}));

afterEach(() => {
  cleanup();
  charts.length = 0;
  settings.theme = "light";
  settings.useLocalTime = false;
  vi.clearAllMocks();
});

const props: UPlotChartProps = {
  data: [
    {
      metric: { __name__: "up" },
      values: [
        [0, "1"],
        [10, "2"],
      ],
    },
  ],
  range: { startTime: 0, endTime: 10, resolution: 10 },
  width: 800,
  showExemplars: false,
  displayMode: GraphDisplayMode.Lines,
  yAxisMin: null,
  onSelectRange: vi.fn(),
};

function runHook<A extends unknown[]>(
  hook:
    ((...args: A) => void) | (((...args: A) => void) | undefined)[] | undefined,
  ...args: A
) {
  for (const callback of Array.isArray(hook) ? hook : [hook])
    callback?.(...args);
}

describe("uPlot lifecycle", () => {
  it.each([GraphDisplayMode.Lines, GraphDisplayMode.Stacked])(
    "emphasizes only the focused series and restores widths in %s mode",
    (displayMode) => {
      const data: uPlot.AlignedData = [
        [0, 10],
        [1, 2],
        [3, 4],
      ];
      const options = getUPlotOptions(
        data,
        800,
        [
          ...props.data,
          {
            metric: { job: "second" },
            values: [
              [0, "3"],
              [10, "4"],
            ],
          },
        ],
        false,
        null,
        true,
        vi.fn(),
      );
      if (displayMode === GraphDisplayMode.Stacked) {
        setStackedOpts(options, data);
      }
      const chart = {
        series: options.series.map((series) => ({ ...series, show: true })),
        redraw: vi.fn(),
        delBand: vi.fn(),
        addBand: vi.fn(),
        setData: vi.fn(),
      };
      const focusOptions: Parameters<uPlot["setSeries"]>[1] = { focus: true };
      const focus = (seriesIdx: number | null) =>
        runHook(
          options.hooks!.setSeries,
          chart as unknown as uPlot,
          seriesIdx,
          focusOptions,
        );
      const widths = () => chart.series.map((series) => series.width);

      // With focus.promote enabled, uPlot redraws the chart itself on focus
      // changes, so the hook must only mutate the series widths and never
      // trigger a manual redraw.
      expect(options.focus).toEqual({ alpha: 1, promote: true });
      expect(widths()).toEqual([undefined, 1.5, 1.5]);
      focus(1);
      expect(widths()).toEqual([undefined, 3, 1.5]);
      focus(2);
      expect(widths()).toEqual([undefined, 1.5, 3]);
      expect(chart.setData).not.toHaveBeenCalled();
      expect(chart.delBand).not.toHaveBeenCalled();
      focus(null);
      expect(widths()).toEqual([undefined, 1.5, 1.5]);
      expect(chart.redraw).not.toHaveBeenCalled();

      runHook(options.hooks!.setSeries, chart as unknown as uPlot, 1, {
        show: false,
      });
      expect(widths()).toEqual([undefined, 1.5, 1.5]);
      expect(chart.redraw).not.toHaveBeenCalled();

      if (displayMode === GraphDisplayMode.Stacked) {
        // Restacking on a visibility toggle must never add a band whose
        // upper edge is the -1 that findIndex returns for the topmost
        // series: uPlot throws while drawing such a band, blanking the
        // whole chart.
        expect(chart.addBand).toHaveBeenCalledTimes(1);
        expect(chart.addBand).toHaveBeenCalledWith({ series: [2, 1] });
      }
    },
  );

  it("constructs matching data and options through series, range, width, and theme changes", () => {
    const { rerender, unmount } = render(
      <StrictMode>
        <UPlotChart {...props} />
      </StrictMode>,
    );
    expect(charts).toHaveLength(2);
    expect(charts[0].destroy).toHaveBeenCalledTimes(1);
    const data = [
      ...props.data,
      {
        metric: { job: "second" },
        values: [
          [0, "3"],
          [10, "4"],
        ] as [number, string][],
      },
    ];
    rerender(
      <StrictMode>
        <UPlotChart {...props} data={data} />
      </StrictMode>,
    );
    expect(charts[charts.length - 1].data).toEqual([
      [0, 10],
      [1, 2],
      [3, 4],
    ]);
    rerender(
      <StrictMode>
        <UPlotChart
          {...props}
          data={data}
          range={{ startTime: 10, endTime: 20, resolution: 10 }}
        />
      </StrictMode>,
    );
    expect(charts[charts.length - 1].data[0]).toEqual([10, 20]);
    settings.theme = "dark";
    settings.useLocalTime = true;
    rerender(
      <StrictMode>
        <UPlotChart {...props} width={600} />
      </StrictMode>,
    );
    expect(charts[charts.length - 1].options.width).toBe(570);
    expect(charts[charts.length - 1].options.axes![0].stroke).toBe("#eee");
    expect(charts[charts.length - 1].options.tzDate).toBeUndefined();
    rerender(
      <StrictMode>
        <UPlotChart {...props} width={0} />
      </StrictMode>,
    );
    expect(charts.every((chart) => chart.destroy.mock.calls.length === 1)).toBe(
      true,
    );
    rerender(
      <StrictMode>
        <UPlotChart {...props} />
      </StrictMode>,
    );
    unmount();
    expect(charts.every((chart) => chart.destroy.mock.calls.length === 1)).toBe(
      true,
    );
  });

  it("stacks fresh data without modifying input samples and preserves zoom callbacks", () => {
    const data = [
      ...props.data,
      {
        metric: {},
        values: [
          [0, "3"],
          [10, "4"],
        ] as [number, string][],
      },
    ];
    const before = structuredClone(data);
    render(
      <UPlotChart
        {...props}
        data={data}
        displayMode={GraphDisplayMode.Stacked}
      />,
    );
    const chart = charts[0];
    expect(chart.data).toEqual([
      [0, 10],
      [1, 2],
      [4, 6],
    ]);
    // Only one band between the two series; the topmost series gets no band
    // (a band with a -1 edge would make uPlot blank the chart).
    expect(chart.options.bands).toEqual([{ series: [2, 1] }]);
    expect(data).toEqual(before);
    const selection = {
      select: { left: 10, width: 30 },
      posToVal: (pos: number) => pos * 2,
    } as unknown as uPlot;
    runHook(chart.options.hooks!.setSelect, selection);
    expect(props.onSelectRange).toHaveBeenCalledWith(20, 80);
  });

  it("allocates tooltips only on init and cleans up each instance and pending positioning", async () => {
    const data: uPlot.AlignedData = [[0], [1]];
    const options = getUPlotOptions(
      data,
      800,
      props.data,
      false,
      null,
      true,
      vi.fn(),
    );
    expect(document.querySelectorAll(".u-tooltip")).toHaveLength(0);
    const hooks = options.plugins![0].hooks!;
    const makeChart = () =>
      ({
        over: document.createElement("div"),
        cursor: { left: 1, top: 2, idx: 0 },
        data,
        series: [{}, { labels: { __name__: "up" }, stroke: () => "red" }],
      }) as unknown as uPlot;
    const first = makeChart();
    const second = makeChart();
    runHook(hooks.init, first, options, data);
    runHook(hooks.init, second, options, data);
    const overlays = document.querySelectorAll<HTMLDivElement>(".u-tooltip");
    expect(overlays).toHaveLength(2);
    first.over!.dispatchEvent(new Event("mouseenter"));
    expect(overlays[0].style.display).toBe("block");
    expect(overlays[1].style.display).toBe("none");
    let finish!: (result: Awaited<ReturnType<typeof computePosition>>) => void;
    vi.mocked(computePosition).mockImplementation(
      () =>
        new Promise((resolve) => {
          finish = resolve;
        }),
    );
    runHook(hooks.setSeries, first, 1, {});
    runHook(hooks.setCursor, first);
    expect(overlays[0].textContent).toContain("up");
    runHook(hooks.destroy, first);
    first.over!.dispatchEvent(new Event("mouseleave"));
    expect(overlays[0].style.display).toBe("block");
    await act(async () =>
      finish({
        x: 99,
        y: 99,
        placement: "right-start",
        strategy: "absolute",
        middlewareData: {},
      }),
    );
    expect(overlays[0].style.left).toBe("");
    expect(document.querySelectorAll(".u-tooltip")).toHaveLength(1);
    runHook(hooks.destroy, second);
    expect(document.querySelectorAll(".u-tooltip")).toHaveLength(0);
  });
});
