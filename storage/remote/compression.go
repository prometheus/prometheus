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

package remote

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"github.com/golang/snappy"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
	remoteapi "github.com/prometheus/client_golang/exp/api/remote"

	"github.com/prometheus/prometheus/config"
)

// remoteWriteEncodeBuffer holds reusable per-shard compression buffers for
// Remote-Write 2.0-rc.7 encodings (snappy, gzip, zstd). Not concurrency-safe;
// each shard owns its own instance.
type remoteWriteEncodeBuffer struct {
	snappyBuf  []byte
	gzipBuf    bytes.Buffer
	gzipWriter *gzip.Writer
	zstdBuf    []byte
	zstdEnc    *zstd.Encoder
}

func newRemoteWriteEncodeBuffer() *remoteWriteEncodeBuffer {
	return &remoteWriteEncodeBuffer{}
}

// Close releases any lazily initialized encoder resources.
func (b *remoteWriteEncodeBuffer) Close() {
	if b == nil {
		return
	}
	if b.zstdEnc != nil {
		_ = b.zstdEnc.Close()
		b.zstdEnc = nil
	}
}

// encode compresses src with compr, reusing internal buffers. Unlike util/compression.Encode,
// empty src is still encoded into a valid compressed stream/block so HTTP receivers always
// see a valid RFC 1952 gzip or RFC 8878 zstd payload.
func (b *remoteWriteEncodeBuffer) encode(compr remoteapi.Compression, src []byte) ([]byte, error) {
	if compr == "" {
		compr = config.RemoteWriteSnappyCompression
	}
	switch compr {
	case config.RemoteWriteSnappyCompression:
		if snappy.MaxEncodedLen(len(src)) < 0 {
			return nil, fmt.Errorf("compression: snappy cannot encode message of size %d", len(src))
		}
		b.snappyBuf = snappy.Encode(b.snappyBuf[:cap(b.snappyBuf)], src)
		return b.snappyBuf, nil
	case config.RemoteWriteGzipCompression:
		b.gzipBuf.Reset()
		if b.gzipWriter == nil {
			var err error
			b.gzipWriter, err = gzip.NewWriterLevel(&b.gzipBuf, gzip.BestSpeed)
			if err != nil {
				return nil, fmt.Errorf("compression: gzip init: %w", err)
			}
		} else {
			b.gzipWriter.Reset(&b.gzipBuf)
		}
		if _, err := b.gzipWriter.Write(src); err != nil {
			return nil, fmt.Errorf("compression: gzip write: %w", err)
		}
		if err := b.gzipWriter.Close(); err != nil {
			return nil, fmt.Errorf("compression: gzip close: %w", err)
		}
		return b.gzipBuf.Bytes(), nil
	case config.RemoteWriteZstdCompression:
		if b.zstdEnc == nil {
			// SpeedFastest uses zstd's fastest level (smaller payloads than snappy at higher
			// sender CPU cost; see BenchmarkRemoteWriteEncode) with no dictionaries per RW2 2.0-rc.7.
			var err error
			b.zstdEnc, err = zstd.NewWriter(
				nil,
				zstd.WithEncoderLevel(zstd.SpeedFastest),
				zstd.WithEncoderConcurrency(1),
				// Default 8 MiB window retains ~9 MiB per shard; RW2 batches are far smaller.
				zstd.WithWindowSize(1<<20),
			)
			if err != nil {
				return nil, fmt.Errorf("compression: zstd init: %w", err)
			}
		}
		b.zstdBuf = b.zstdEnc.EncodeAll(src, b.zstdBuf[:0])
		return b.zstdBuf, nil
	default:
		return nil, fmt.Errorf("unsupported remote write compression: %q", compr)
	}
}

func encodeRemoteWritePayload(compr remoteapi.Compression, src []byte, buf *remoteWriteEncodeBuffer) ([]byte, error) {
	if buf == nil {
		tmp := newRemoteWriteEncodeBuffer()
		defer tmp.Close()
		return tmp.encode(compr, src)
	}
	return buf.encode(compr, src)
}

var allowedRW2Compressions = []remoteapi.Compression{
	config.RemoteWriteSnappyCompression,
	config.RemoteWriteGzipCompression,
	config.RemoteWriteZstdCompression,
}

// parseAcceptEncodings parses RFC 9110 Section 12.5.3 Accept-Encoding header values
// and returns the set of RW2 encodings accepted (q > 0) along with whether any
// non-empty Accept-Encoding header element was present.
func parseAcceptEncodings(values []string) (accepted map[remoteapi.Compression]bool, present bool) {
	var (
		explicitQ = make(map[remoteapi.Compression]float64)
		hasWild   bool
		wildQ     float64
	)

	for _, v := range values {
		for item := range strings.SplitSeq(v, ",") {
			item = strings.Trim(item, " \t")
			if item == "" {
				continue
			}
			present = true

			coding, params, hasParams := strings.Cut(item, ";")
			coding = strings.ToLower(strings.Trim(coding, " \t"))
			if coding == "" {
				continue
			}

			q := 1.0
			valid := true
			if hasParams {
				for param := range strings.SplitSeq(params, ";") {
					k, val, ok := strings.Cut(param, "=")
					if !ok {
						continue
					}
					if strings.EqualFold(strings.Trim(k, " \t"), "q") {
						parsed, err := strconv.ParseFloat(strings.Trim(val, " \t"), 64)
						if err != nil || parsed < 0 || parsed > 1 {
							valid = false
							break
						}
						q = parsed
					}
				}
			}
			if !valid {
				continue
			}

			switch coding {
			case "*":
				hasWild = true
				wildQ = q
			case string(config.RemoteWriteSnappyCompression),
				string(config.RemoteWriteGzipCompression),
				string(config.RemoteWriteZstdCompression):
				explicitQ[remoteapi.Compression(coding)] = q
			}
		}
	}

	if !present {
		return nil, false
	}

	accepted = make(map[remoteapi.Compression]bool, len(allowedRW2Compressions))
	for _, enc := range allowedRW2Compressions {
		if q, ok := explicitQ[enc]; ok {
			if q > 0 {
				accepted[enc] = true
			}
		} else if hasWild && wildQ > 0 {
			accepted[enc] = true
		}
	}
	return accepted, true
}

// selectFallbackEncoding chooses the next untried RW2 compression encoding after an
// HTTP 415 response per Remote-Write 2.0-rc.7. Snappy is preferred whenever allowed
// or when Accept-Encoding was omitted, otherwise another accepted untried encoding is chosen.
func selectFallbackEncoding(tried, accepted map[remoteapi.Compression]bool, hasAcceptEncoding bool) (remoteapi.Compression, bool) {
	if !tried[config.RemoteWriteSnappyCompression] && (!hasAcceptEncoding || accepted[config.RemoteWriteSnappyCompression]) {
		return config.RemoteWriteSnappyCompression, true
	}
	if hasAcceptEncoding {
		for _, enc := range []remoteapi.Compression{
			config.RemoteWriteZstdCompression,
			config.RemoteWriteGzipCompression,
			config.RemoteWriteSnappyCompression,
		} {
			if !tried[enc] && accepted[enc] {
				return enc, true
			}
		}
	}
	if !tried[config.RemoteWriteSnappyCompression] {
		return config.RemoteWriteSnappyCompression, true
	}
	return "", false
}
