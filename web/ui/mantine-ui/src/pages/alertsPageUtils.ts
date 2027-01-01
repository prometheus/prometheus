import type { AlertingRule } from "../api/responseTypes/rules";

export type AlertRuleViewData = {
  rule: AlertingRule;
  groupName: string;
  file: string;
  // How many alerts are in each state for this rule.
  counts: {
    firing: number;
    pending: number;
  };
};

export const getUngroupedRules = (
  groups: readonly { rules: AlertRuleViewData[] }[],
): AlertRuleViewData[] =>
  groups
    .flatMap((group) => group.rules)
    .sort(
      (a, b) =>
        a.rule.name.localeCompare(b.rule.name, undefined, {
          sensitivity: "base",
        }) ||
        a.groupName.localeCompare(b.groupName, undefined, {
          sensitivity: "base",
        }),
    );
