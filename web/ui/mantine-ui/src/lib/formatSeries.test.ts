import { describe, it, expect } from "vitest";
import { formatSeries } from "./formatSeries";

describe("formatSeries", () => {
  it("formats standard metric names and labels", () => {
    expect(formatSeries({ __name__: "up", job: "prometheus", instance: "localhost:9090" })).toBe(
      'up{job="prometheus", instance="localhost:9090"}'
    );
    expect(formatSeries({ __name__: "up" })).toBe("up{}");
    expect(formatSeries({ job: "prometheus" })).toBe('{job="prometheus"}');
  });

  it("formats UTF-8 metric names without a trailing comma when no other labels exist", () => {
    expect(formatSeries({ __name__: "http.requests.total" })).toBe('{"http.requests.total"}');
    expect(formatSeries({ __name__: "http.requests.total", method: "GET" })).toBe(
      '{"http.requests.total", method="GET"}'
    );
  });

  it("handles scalar null labels", () => {
    expect(formatSeries(null as unknown as { [key: string]: string })).toBe("scalar");
  });
});
