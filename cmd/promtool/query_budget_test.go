package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestValidateRangePoints(t *testing.T) {
	start := time.Unix(0, 0)
	end := start.Add(time.Minute)
	require.NoError(t, validateRangePoints(start, end, time.Second, 61))
	require.ErrorContains(t, validateRangePoints(start, end, time.Second, 60), "61 evaluation points")
	require.NoError(t, validateRangePoints(start, end, 7*time.Second, 9))
	require.Error(t, validateRangePoints(start, end, 0, 0))
	require.Error(t, validateRangePoints(start, end, -time.Second, 10))
	require.Error(t, validateRangePoints(end, start, time.Second, 10))
	require.NoError(t, validateRangePoints(start, end, time.Nanosecond, 0))
	require.ErrorContains(t, validateRangePoints(start, start.AddDate(500, 0, 0), time.Hour, 100), "duration exceeds")
}
