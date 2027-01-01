import { FC } from "react";
import { Box, Text, Tooltip, Table } from "@mantine/core";
import { QueryStats } from "../../api/responseTypes/query";
import { formatPrometheusDuration } from "../../lib/formatTime";

const statsTable = (stats: Record<string, number>) => {
  return (
    <Table withRowBorders={false}>
      <Table.Tbody>
        {Object.entries(stats).map(([k, v]) => (
          <Table.Tr key={k}>
            <Table.Td pl={0} py={3} c="dimmed">
              {k}
            </Table.Td>
            <Table.Td pr={0} py={3} ta="right">
              {v}
            </Table.Td>
          </Table.Tr>
        ))}
      </Table.Tbody>
    </Table>
  );
};

const QueryStatsDisplay: FC<{
  numResults: number;
  responseTime: number;
  resolution?: number;
  stats: QueryStats;
}> = ({ numResults, responseTime, resolution, stats }) => {
  return (
    <Tooltip
      label={
        <Box p="xs">
          <Text mb="xs">Timing stats (s):</Text>
          {statsTable(stats.timings)}
          <Text mt="sm" mb="xs">
            Sample stats:
          </Text>
          {statsTable(stats.samples)}
        </Box>
      }
    >
      <Text size="xs" c="gray">
        Load time: {responseTime}ms &ensp;
        {resolution !== undefined && (
          <>Resolution: {formatPrometheusDuration(resolution)} &ensp;</>
        )}
        Result series: {numResults}
      </Text>
    </Tooltip>
  );
};

export default QueryStatsDisplay;
