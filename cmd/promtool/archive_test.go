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

package main

import (
	"archive/tar"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/klauspost/compress/gzip"
	"github.com/stretchr/testify/require"
)

func TestTarGzFileWriterWriteAndClose(t *testing.T) {
	archivePath := filepath.Join(t.TempDir(), "test.tar.gz")

	w, err := newTarGzFileWriter(archivePath)
	require.NoError(t, err)
	require.NoError(t, w.write("hello.txt", []byte("world")))
	require.NoError(t, w.close())

	f, err := os.Open(archivePath)
	require.NoError(t, err)
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	require.NoError(t, err)
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	hdr, err := tr.Next()
	require.NoError(t, err)
	require.Equal(t, "hello.txt", hdr.Name)

	data, err := io.ReadAll(tr)
	require.NoError(t, err)
	require.Equal(t, []byte("world"), data)
}

func TestTarGzFileWriterCloseClosesFileOnWriterError(t *testing.T) {
	archivePath := filepath.Join(t.TempDir(), "err.tar.gz")

	w, err := newTarGzFileWriter(archivePath)
	require.NoError(t, err)

	// Force gzWriter/tarWriter flush errors on close while keeping w.file open.
	r, pw, err := os.Pipe()
	require.NoError(t, err)
	require.NoError(t, w.file.Close())
	w.file = pw
	w.gzWriter.Reset(pw)

	require.NoError(t, w.write("fail.txt", []byte("payload")))
	require.NoError(t, r.Close())

	err = w.close()
	require.Error(t, err)
	expectedErr := syscall.EPIPE
	if runtime.GOOS == "windows" {
		// Windows returns ERROR_NO_DATA (232, "The pipe is being closed.") when writing to a closed pipe.
		const errorNoData syscall.Errno = 232
		expectedErr = errorNoData
	}
	require.ErrorIs(t, err, expectedErr)
	// Verify w.file was closed despite earlier writer errors.
	require.ErrorIs(t, pw.Close(), os.ErrClosed)
}
