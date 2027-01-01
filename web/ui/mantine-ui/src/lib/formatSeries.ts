import {
  maybeQuoteLabelName,
  metricContainsExtendedCharset,
} from "../promql/utils";
import { escapeString } from "./escapeString";

// TODO: Maybe replace this with the new PromLens-derived serialization code in src/promql/serialize.ts?
export const formatSeries = (labels: { [key: string]: string }): string => {
  if (labels === null) {
    return "scalar";
  }

  const formattedLabels = Object.entries(labels)
    .filter(([k]) => k !== "__name__")
    .map(([k, v]) => `${maybeQuoteLabelName(k)}="${escapeString(v)}"`)
    .join(", ");

  if (metricContainsExtendedCharset(labels.__name__ || "")) {
    const metricPart = `"${escapeString(labels.__name__)}"`;
    return `{${formattedLabels ? `${metricPart}, ${formattedLabels}` : metricPart}}`;
  }

  return `${labels.__name__ || ""}{${formattedLabels}}`;
};
