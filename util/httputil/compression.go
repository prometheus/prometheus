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

package httputil

import (
	"io"
	"net/http"
	"strings"

	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zlib"
)

const (
	acceptEncodingHeader  = "Accept-Encoding"
	contentEncodingHeader = "Content-Encoding"
	gzipEncoding          = "gzip"
	deflateEncoding       = "deflate"
)

// Wrapper around http.Handler which adds suitable response compression based
// on the client's Accept-Encoding headers.
type compressedResponseWriter struct {
	http.ResponseWriter
	writer io.Writer
}

// Writes HTTP response content data.
func (c *compressedResponseWriter) Write(p []byte) (int, error) {
	c.removeContentLength()
	return c.writer.Write(p)
}

func (c *compressedResponseWriter) WriteHeader(statusCode int) {
	c.removeContentLength()
	c.ResponseWriter.WriteHeader(statusCode)
}

func (c *compressedResponseWriter) removeContentLength() {
	switch c.writer.(type) {
	case *zlib.Writer, *gzip.Writer:
		c.Header().Del("Content-Length")
	}
}

// Closes the compressedResponseWriter and ensures to flush all data before.
func (c *compressedResponseWriter) Close() {
	c.removeContentLength()
	if zlibWriter, ok := c.writer.(*zlib.Writer); ok {
		zlibWriter.Flush()
	}
	if gzipWriter, ok := c.writer.(*gzip.Writer); ok {
		gzipWriter.Flush()
	}
	if closer, ok := c.writer.(io.Closer); ok {
		defer closer.Close()
	}
}

// Constructs a new compressedResponseWriter based on client request headers.
func newCompressedResponseWriter(writer http.ResponseWriter, req *http.Request) *compressedResponseWriter {
	writer.Header().Add("Vary", acceptEncodingHeader)
	for _, raw := range req.Header.Values(acceptEncodingHeader) {
		for {
			var encoding string
			var commaFound bool
			encoding, raw, commaFound = strings.Cut(raw, ",")
			coding, params, _ := strings.Cut(encoding, ";")
			coding = strings.TrimSpace(coding)
			if !isZeroQuality(params) {
				switch {
				case strings.EqualFold(coding, gzipEncoding):
					h := writer.Header()
					h.Set(contentEncodingHeader, gzipEncoding)
					return &compressedResponseWriter{
						ResponseWriter: writer,
						writer:         gzip.NewWriter(writer),
					}
				case strings.EqualFold(coding, deflateEncoding):
					h := writer.Header()
					h.Set(contentEncodingHeader, deflateEncoding)
					return &compressedResponseWriter{
						ResponseWriter: writer,
						writer:         zlib.NewWriter(writer),
					}
				}
			}
			if !commaFound {
				break
			}
		}
	}
	return &compressedResponseWriter{
		ResponseWriter: writer,
		writer:         writer,
	}
}

func isZeroQuality(params string) bool {
	for params != "" {
		var param string
		var semiFound bool
		param, params, semiFound = strings.Cut(params, ";")
		k, v, ok := strings.Cut(param, "=")
		if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
			v = strings.TrimSpace(v)
			return v == "0" || (strings.HasPrefix(v, "0.") && strings.Trim(v[2:], "0") == "")
		}
		if !semiFound {
			break
		}
	}
	return false
}

// CompressionHandler is a wrapper around http.Handler which adds suitable
// response compression based on the client's Accept-Encoding headers.
type CompressionHandler struct {
	Handler http.Handler
}

// ServeHTTP adds compression to the original http.Handler's ServeHTTP() method.
func (c CompressionHandler) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	compWriter := newCompressedResponseWriter(writer, req)
	c.Handler.ServeHTTP(compWriter, req)
	compWriter.Close()
}
