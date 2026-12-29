// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
// http://www.apache.org/licenses/LICENSE-2.0.

package index

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunks"
)

func BenchmarkIndexFormats(b *testing.B) {
	ctx := context.Background()
	for _, workload := range []string{"sequential", "random", "urls"} {
		b.Run("workload="+workload, func(b *testing.B) {
			values, series := indexBenchmarkSeries(workload)
			for _, version := range []int{FormatV2, FormatV4} {
				b.Run("version="+strconv.Itoa(version), func(b *testing.B) {
					path := writeFormatFixture(b, version, series)
					info, err := os.Stat(path)
					require.NoError(b, err)
					r, err := NewFileReader(path, DecodePostingsRaw)
					require.NoError(b, err)
					defer r.Close()
					for _, op := range []string{"exact", "missing", "batch16", "enumerate", "open", "open-scan", "write"} {
						b.Run("op="+op, func(b *testing.B) {
							_, err := r.LabelValues(ctx, "instance", nil)
							require.NoError(b, err)
							sorted := slices.Clone(series)
							slices.SortFunc(sorted, labels.Compare)
							symbols := indexBenchmarkSymbols(sorted)
							target := filepath.Join(b.TempDir(), "index")
							batch := make([]string, 16)
							b.ReportAllocs()
							b.ResetTimer()
							for i := 0; i < b.N; i++ {
								switch op {
								case "write":
									w, err := NewWriterWithOptions(ctx, target, WriterOptions{FormatVersion: version})
									if err != nil {
										b.Fatal(err)
									}
									for _, symbol := range symbols {
										if err = w.AddSymbol(symbol); err != nil {
											b.Fatal(err)
										}
									}
									for j, ls := range sorted {
										if err = w.AddSeries(storage.SeriesRef(j), ls, chunks.Meta{Ref: chunks.ChunkRef(j + 1), MinTime: 1, MaxTime: 2}); err != nil {
											b.Fatal(err)
										}
									}
									if err = w.Close(); err != nil {
										b.Fatal(err)
									}
								case "open", "open-scan":
									opened, err := NewFileReader(path, DecodePostingsRaw)
									if err != nil {
										b.Fatal(err)
									}
									if op == "open-scan" {
										for _, name := range []string{"", "__name__", "instance", "job", "zone"} {
											if _, err = opened.LabelValues(ctx, name, nil); err != nil {
												b.Fatal(err)
											}
										}
									}
									if err = opened.Close(); err != nil {
										b.Fatal(err)
									}
								case "enumerate":
									got, err := r.LabelValues(ctx, "instance", nil)
									if err != nil || len(got) != len(values) {
										b.Fatalf("values %d: %v", len(got), err)
									}
								default:
									at := (i * 7919) % len(values)
									var p Postings
									var err error
									expected := 1
									switch op {
									case "exact":
										p, err = r.Postings(ctx, "instance", values[at])
									case "missing":
										p, err = r.Postings(ctx, "instance", values[at]+"~missing")
										expected = 0
									case "batch16":
										for j := range batch {
											batch[j] = values[(at+j*97)%len(values)]
										}
										p, err = r.Postings(ctx, "instance", batch...)
										expected = 16
									}
									if err != nil {
										b.Fatal(err)
									}
									n := 0
									for p.Next() {
										n++
									}
									if p.Err() != nil || n != expected {
										b.Fatalf("postings %d: %v", n, p.Err())
									}
								}
							}
							b.StopTimer()
							if op == "write" {
								written, err := os.Stat(target)
								require.NoError(b, err)
								require.Equal(b, info.Size(), written.Size())
							}
							b.ReportMetric(float64(info.Size()), "index-bytes")
							b.ReportMetric(float64(r.b.Len()-indexTOCLen-int(r.toc.PostingsTable)), "postings-table-bytes")
						})
					}
				})
			}
		})
	}
}

func indexBenchmarkSeries(workload string) ([]string, []labels.Labels) {
	values := make([]string, 32768)
	series := make([]labels.Labels, len(values))
	for i := range values {
		value := fmt.Sprintf("pod-%08d", i)
		switch workload {
		case "random":
			value = fmt.Sprintf("%x", sha256.Sum256([]byte(value)))
		case "urls":
			value = "https://api.example.net/api/v1/organizations/org-00000001/resources/" + value + "?region=eu-west-1&format=json"
		}
		values[i] = value
		series[i] = labels.FromStrings("__name__", "m", "instance", value, "job", "api", "zone", strconv.Itoa(i%16))
	}
	return values, series
}

func indexBenchmarkSymbols(series []labels.Labels) []string {
	symbols := map[string]struct{}{}
	for _, ls := range series {
		ls.Range(func(l labels.Label) {
			symbols[l.Name] = struct{}{}
			symbols[l.Value] = struct{}{}
		})
	}
	return slices.Sorted(maps.Keys(symbols))
}

// BenchmarkV4PostingsPageSize compares 32- and 128-entry V4 postings pages on
// identical full indexes. Build and open use real files (open reports the
// directory allocations retained by the reader). Lookup and enumeration ops
// use in-memory readers over the index bytes so first-access timings isolate
// page validation rather than per-iteration mmap minor page faults. Each
// instance value maps to a single series (16-byte postings list), so postings
// offset deltas stay 2 bytes wide for both limits.
func BenchmarkV4PostingsPageSize(b *testing.B) {
	ctx := b.Context()
	for _, workload := range []string{"sequential", "random", "urls"} {
		b.Run("workload="+workload, func(b *testing.B) {
			values, series := indexBenchmarkSeries(workload)
			slices.SortFunc(series, labels.Compare)
			sortedSymbols := indexBenchmarkSymbols(series)
			sortedValues := slices.Clone(values)
			slices.Sort(sortedValues)
			// Precompute once per workload so warm-missing probes the same working set for both limits.
			warmMissingValues := make([]string, len(sortedValues)-1)
			for i := range warmMissingValues {
				warmMissingValues[i] = sortedValues[i] + "~missing"
			}
			for _, limit := range []int{defaultPostingsPageLimit, maxPostingsPageEntries} {
				b.Run("entries="+strconv.Itoa(limit), func(b *testing.B) {
					write := func(path string) (err error) {
						w, err := NewWriterWithOptions(ctx, path, WriterOptions{FormatVersion: FormatV4})
						if err != nil {
							return err
						}
						defer func() { err = errors.Join(err, w.Close()) }()
						w.postingsPageLimit = limit
						for _, sym := range sortedSymbols {
							if err := w.AddSymbol(sym); err != nil {
								return err
							}
						}
						for i, ls := range series {
							if err := w.AddSeries(storage.SeriesRef(i), ls, chunks.Meta{Ref: chunks.ChunkRef(i + 1), MinTime: 1, MaxTime: 2}); err != nil {
								return err
							}
						}
						return nil
					}
					path := filepath.Join(b.TempDir(), "index")
					require.NoError(b, write(path))
					data, err := os.ReadFile(path)
					require.NoError(b, err)

					open := func(b *testing.B) *Reader {
						r, err := NewFileReader(path, DecodePostingsRaw)
						if err != nil {
							b.Fatal(err)
						}
						return r
					}
					newMemReader := func(b *testing.B) *Reader {
						r, err := NewReader(realByteSlice(data), DecodePostingsRaw)
						if err != nil {
							b.Fatal(err)
						}
						return r
					}
					lookup := func(b *testing.B, r *Reader, value string) storage.SeriesRef {
						p, err := r.Postings(ctx, "instance", value)
						if err != nil || !p.Next() {
							b.Fatalf("missing %q: %v", value, err)
						}
						ref := p.At()
						if p.Next() || p.Err() != nil {
							b.Fatalf("expected a single posting for %q: %v", value, p.Err())
						}
						return ref
					}
					lookupMissing := func(b *testing.B, r *Reader, value string) {
						p, err := r.Postings(ctx, "instance", value)
						if err != nil || p.Next() || p.Err() != nil {
							b.Fatalf("expected empty postings for %q: %v / %v", value, err, p.Err())
						}
					}

					var (
						pageCount           int
						dirSize             uint64
						indexSize           int64
						pageQueries         []string
						firstMissingQueries []string
					)
					// Check both sides of every page boundary on a separate reader and
					// collect one hit and one strictly in-page miss per page.
					func() {
						check := open(b)
						defer func() { require.NoError(b, check.Close()) }()
						group := check.paged.groups["instance"]
						pages := group.pages
						for _, g := range check.paged.groups {
							pageCount += len(g.pages)
						}
						pageQueries = make([]string, 0, len(pages))
						firstMissingQueries = make([]string, 0, len(pages))
						at := 0
						for pi := range pages {
							page := &pages[pi]
							require.Equal(b, limit, page.count)
							for _, v := range []string{sortedValues[at], sortedValues[at+page.count-1]} {
								var got labels.ScratchBuilder
								require.NoError(b, check.Series(lookup(b, check, v), &got, nil))
								require.Equal(b, v, got.Labels().Get("instance"))
							}
							pageQueries = append(pageQueries, sortedValues[at+(pi*17)%page.count])
							missing := sortedValues[at+(pi*17)%(page.count-1)] + "~missing"
							require.True(b, strings.HasPrefix(missing, group.prefix))
							require.Less(b, missing, sortedValues[at+page.count-1])
							lookupMissing(b, check, missing)
							firstMissingQueries = append(firstMissingQueries, missing)
							at += page.count
						}
						require.Equal(b, len(sortedValues), at)
						all, err := check.LabelValues(ctx, "instance", nil)
						require.NoError(b, err)
						require.Equal(b, sortedValues, all)
						dirSize = binary.BigEndian.Uint64(check.b.Range(int(check.toc.PostingsTable)+16, int(check.toc.PostingsTable)+24))
						indexSize = check.Size()
					}()

					rng := rand.New(rand.NewPCG(1, 2))
					rng.Shuffle(len(pageQueries), func(i, j int) {
						pageQueries[i], pageQueries[j] = pageQueries[j], pageQueries[i]
					})
					rng.Shuffle(len(firstMissingQueries), func(i, j int) {
						firstMissingQueries[i], firstMissingQueries[j] = firstMissingQueries[j], firstMissingQueries[i]
					})

					b.Run("op=build", func(b *testing.B) {
						b.ReportAllocs()
						target := filepath.Join(b.TempDir(), "index")
						for b.Loop() {
							if err := write(target); err != nil {
								b.Fatal(err)
							}
						}
						b.ReportMetric(float64(pageCount), "pages")
						b.ReportMetric(float64(dirSize), "directory-bytes")
						b.ReportMetric(float64(indexSize), "index-bytes")
					})
					b.Run("op=open", func(b *testing.B) {
						b.ReportAllocs()
						for b.Loop() {
							r := open(b)
							b.StopTimer()
							require.NoError(b, r.Close())
							b.StartTimer()
						}
					})
					// Walk all untouched pages on one reader before resetting so every
					// timed lookup validates an untouched page without reopening per op.
					b.Run("op=first-lookup", func(b *testing.B) {
						b.ReportAllocs()
						r := newMemReader(b)
						closeReader := func() {
							if r != nil {
								err := r.Close()
								r = nil
								require.NoError(b, err)
							}
						}
						defer closeReader()
						pageIdx := 0
						for b.Loop() {
							if pageIdx == len(pageQueries) {
								b.StopTimer()
								closeReader()
								r = newMemReader(b)
								pageIdx = 0
								b.StartTimer()
							}
							lookup(b, r, pageQueries[pageIdx])
							pageIdx++
						}
					})
					b.Run("op=warm-lookup", func(b *testing.B) {
						b.ReportAllocs()
						r := newMemReader(b)
						defer func() { require.NoError(b, r.Close()) }()
						_, err := r.LabelValues(ctx, "instance", nil)
						require.NoError(b, err)
						i := 0
						for b.Loop() {
							lookup(b, r, values[i])
							i = (i + 7919) % len(values)
						}
					})
					b.Run("op=first-missing", func(b *testing.B) {
						b.ReportAllocs()
						r := newMemReader(b)
						closeReader := func() {
							if r != nil {
								err := r.Close()
								r = nil
								require.NoError(b, err)
							}
						}
						defer closeReader()
						pageIdx := 0
						for b.Loop() {
							if pageIdx == len(firstMissingQueries) {
								b.StopTimer()
								closeReader()
								r = newMemReader(b)
								pageIdx = 0
								b.StartTimer()
							}
							lookupMissing(b, r, firstMissingQueries[pageIdx])
							pageIdx++
						}
					})
					b.Run("op=warm-missing", func(b *testing.B) {
						b.ReportAllocs()
						r := newMemReader(b)
						defer func() { require.NoError(b, r.Close()) }()
						_, err := r.LabelValues(ctx, "instance", nil)
						require.NoError(b, err)
						i := 0
						for b.Loop() {
							lookupMissing(b, r, warmMissingValues[i])
							i = (i + 7919) % len(warmMissingValues)
						}
					})
					b.Run("op=cold-enumerate", func(b *testing.B) {
						b.ReportAllocs()
						r := newMemReader(b)
						closeReader := func() {
							if r != nil {
								err := r.Close()
								r = nil
								require.NoError(b, err)
							}
						}
						defer closeReader()
						for b.Loop() {
							got, err := r.LabelValues(ctx, "instance", nil)
							if err != nil || len(got) != len(values) {
								b.Fatalf("enumerated %d values: %v", len(got), err)
							}
							b.StopTimer()
							closeReader()
							r = newMemReader(b)
							b.StartTimer()
						}
					})
					b.Run("op=enumerate", func(b *testing.B) {
						b.ReportAllocs()
						r := newMemReader(b)
						defer func() { require.NoError(b, r.Close()) }()
						_, err := r.LabelValues(ctx, "instance", nil)
						require.NoError(b, err)
						for b.Loop() {
							got, err := r.LabelValues(ctx, "instance", nil)
							if err != nil || len(got) != len(values) {
								b.Fatalf("enumerated %d values: %v", len(got), err)
							}
						}
					})
				})
			}
		})
	}
}

func BenchmarkReadPostingsOffsetTable(b *testing.B) {
	for _, workload := range []string{"sequential", "urls"} {
		b.Run("workload="+workload, func(b *testing.B) {
			_, series := indexBenchmarkSeries(workload)
			for _, version := range []int{FormatV2, FormatV4} {
				b.Run("version="+strconv.Itoa(version), func(b *testing.B) {
					data, err := os.ReadFile(writeFormatFixture(b, version, series))
					require.NoError(b, err)
					bs := realByteSlice(data)
					toc, err := NewTOCFromByteSlice(bs)
					require.NoError(b, err)
					b.ReportAllocs()
					for b.Loop() {
						count := 0
						if err := ReadPostingsOffsetTable(bs, toc.PostingsTable, func(_, _ []byte, _ uint64, _ int) error {
							count++
							return nil
						}); err != nil {
							b.Fatal(err)
						}
						if count == 0 {
							b.Fatal("expected postings entries")
						}
					}
				})
			}
		})
	}
}
