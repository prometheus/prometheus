// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package wlog

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/tsdb/chunks"
)

func TestMinOOOMmapRefRoundTripAndValidation(t *testing.T) {
	dir := t.TempDir()

	ref, ok, err := ReadMinOOOMmapRef(dir)
	require.NoError(t, err)
	require.False(t, ok)
	require.Zero(t, ref)

	want := chunks.ChunkDiskMapperRef((3 << 32) | 4096)
	require.NoError(t, WriteMinOOOMmapRef(dir, want))

	// Non-numeric metadata file must not confuse segment discovery.
	first, last, err := Segments(dir)
	require.NoError(t, err)
	require.Equal(t, -1, first)
	require.Equal(t, -1, last)

	got, ok, err := ReadMinOOOMmapRef(dir)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, want, got)

	// Overwrite atomically with a higher reference.
	want2 := chunks.ChunkDiskMapperRef((4 << 32) | 128)
	require.NoError(t, WriteMinOOOMmapRef(dir, want2))
	got2, ok, err := ReadMinOOOMmapRef(dir)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, want2, got2)

	// Corrupt checksum triggers an error.
	path := filepath.Join(dir, minOOOMmapRefFilename)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	data[len(data)-1] ^= 0xff
	require.NoError(t, os.WriteFile(path, data, 0o644))

	_, ok, err = ReadMinOOOMmapRef(dir)
	require.ErrorContains(t, err, "checksum")
	require.False(t, ok)

	require.NoError(t, DeleteMinOOOMmapRef(dir))
	require.NoError(t, DeleteMinOOOMmapRef(dir))
	_, ok, err = ReadMinOOOMmapRef(dir)
	require.NoError(t, err)
	require.False(t, ok)
}
