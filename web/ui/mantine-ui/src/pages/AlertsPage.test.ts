import { describe, expect, it } from "vitest";
import { AlertingRule } from "../api/responseTypes/rules";
import { AlertRuleViewData, getUngroupedRules } from "./alertsPageUtils";

const rule = (name: string, groupName: string): AlertRuleViewData => ({
  rule: { name } as AlertingRule,
  groupName,
  file: `${groupName}.yml`,
  counts: { firing: 0, pending: 0 },
});

describe("getUngroupedRules", () => {
  it("flattens alert groups and sorts rules alphabetically without mutating them", () => {
    const zulu = rule("ZuluAlert", "first");
    const alphaSecond = rule("alphaAlert", "second");
    const alphaFirst = rule("AlphaAlert", "first");
    const groups = [
      {
        name: "first",
        file: "first.yml",
        counts: {
          total: 2,
          inactive: 2,
          pending: 0,
          firing: 0,
          unknown: 0,
        },
        rules: [zulu, alphaFirst],
      },
      {
        name: "second",
        file: "second.yml",
        counts: {
          total: 1,
          inactive: 1,
          pending: 0,
          firing: 0,
          unknown: 0,
        },
        rules: [alphaSecond],
      },
    ];

    expect(getUngroupedRules(groups)).toEqual([alphaFirst, alphaSecond, zulu]);
    expect(groups[0].rules).toEqual([zulu, alphaFirst]);
  });
});
