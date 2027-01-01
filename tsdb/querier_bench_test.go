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

package tsdb

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/index"
	"github.com/prometheus/prometheus/util/compression"
	"github.com/prometheus/prometheus/util/testutil"
)

// Make entries ~50B in size, to emulate real-world high cardinality.
const (
	postingsBenchSuffix = "aaaaaaaaaabbbbbbbbbbccccccccccdddddddddd"
)

func BenchmarkQuerier(b *testing.B) {
	opts := DefaultHeadOptions()
	opts.ChunkRange = 1000
	opts.ChunkDirRoot = b.TempDir()
	h, err := NewHead(nil, nil, nil, nil, opts, nil)
	require.NoError(b, err)
	defer func() {
		require.NoError(b, h.Close())
	}()

	app := h.AppenderV2(context.Background())
	addSeries := func(l labels.Labels) {
		app.Append(0, l, 0, 0, 0, nil, nil, storage.AOptions{})
	}

	for n := range 10 {
		addSeries(labels.FromStrings("a", strconv.Itoa(n)+postingsBenchSuffix))
		for i := range 100000 {
			addSeries(labels.FromStrings("i", strconv.Itoa(i)+postingsBenchSuffix, "n", strconv.Itoa(n)+postingsBenchSuffix, "j", "foo"))
			// Have some series that won't be matched, to properly test inverted matches.
			addSeries(labels.FromStrings("i", strconv.Itoa(i)+postingsBenchSuffix, "n", strconv.Itoa(n)+postingsBenchSuffix, "j", "bar"))
			addSeries(labels.FromStrings("i", strconv.Itoa(i)+postingsBenchSuffix, "n", "0_"+strconv.Itoa(n)+postingsBenchSuffix, "j", "bar"))
			addSeries(labels.FromStrings("i", strconv.Itoa(i)+postingsBenchSuffix, "n", "1_"+strconv.Itoa(n)+postingsBenchSuffix, "j", "bar"))
			addSeries(labels.FromStrings("i", strconv.Itoa(i)+postingsBenchSuffix, "n", "2_"+strconv.Itoa(n)+postingsBenchSuffix, "j", "foo"))
		}
		require.NoError(b, app.Commit())
		app = h.AppenderV2(context.Background())
	}
	require.NoError(b, app.Commit())

	b.Run("Head", func(b *testing.B) {
		ir, err := h.Index()
		require.NoError(b, err)
		defer func() {
			require.NoError(b, ir.Close())
		}()

		b.Run("PostingsForMatchers", func(b *testing.B) {
			benchmarkPostingsForMatchers(b, ir)
		})
		b.Run("labelValuesWithMatchers", func(b *testing.B) {
			benchmarkLabelValuesWithMatchers(b, ir)
		})
	})

	b.Run("Block", func(b *testing.B) {
		blockdir := createBlockFromHead(b, b.TempDir(), h)
		block, err := OpenBlock(nil, blockdir, nil, nil)
		require.NoError(b, err)
		defer func() {
			require.NoError(b, block.Close())
		}()

		ir, err := block.Index()
		require.NoError(b, err)
		defer func() {
			require.NoError(b, ir.Close())
		}()

		b.Run("PostingsForMatchers", func(b *testing.B) {
			benchmarkPostingsForMatchers(b, ir)
		})
		b.Run("labelValuesWithMatchers", func(b *testing.B) {
			benchmarkLabelValuesWithMatchers(b, ir)
		})
	})
}

func benchmarkPostingsForMatchers(b *testing.B, ir IndexReader) {
	ctx := context.Background()

	a1 := labels.MustNewMatcher(labels.MatchEqual, "a", "1"+postingsBenchSuffix)
	n1 := labels.MustNewMatcher(labels.MatchEqual, "n", "1"+postingsBenchSuffix)
	n0_1 := labels.MustNewMatcher(labels.MatchEqual, "n", "0_1"+postingsBenchSuffix)
	nX := labels.MustNewMatcher(labels.MatchEqual, "n", "X"+postingsBenchSuffix)

	jFoo := labels.MustNewMatcher(labels.MatchEqual, "j", "foo")
	jNotFoo := labels.MustNewMatcher(labels.MatchNotEqual, "j", "foo")

	iStar := labels.MustNewMatcher(labels.MatchRegexp, "i", ".*")
	i1Star := labels.MustNewMatcher(labels.MatchRegexp, "i", "1.*")
	iStar1 := labels.MustNewMatcher(labels.MatchRegexp, "i", ".*1")
	iStar1Star := labels.MustNewMatcher(labels.MatchRegexp, "i", ".*1.*")
	iPlus := labels.MustNewMatcher(labels.MatchRegexp, "i", ".+")
	i1Plus := labels.MustNewMatcher(labels.MatchRegexp, "i", "1.+")
	iEmptyRe := labels.MustNewMatcher(labels.MatchRegexp, "i", "")
	iNotEmptyRe := labels.MustNewMatcher(labels.MatchNotRegexp, "i", "")
	iNotEmpty := labels.MustNewMatcher(labels.MatchNotEqual, "i", "")
	iNot2 := labels.MustNewMatcher(labels.MatchNotEqual, "i", "2"+postingsBenchSuffix)
	iNot2Star := labels.MustNewMatcher(labels.MatchNotRegexp, "i", "2.*")
	iNotStar2Star := labels.MustNewMatcher(labels.MatchNotRegexp, "i", ".*2.*")
	iNot1Star := labels.MustNewMatcher(labels.MatchNotRegexp, "i", "1.*")
	iNot3Star := labels.MustNewMatcher(labels.MatchNotRegexp, "i", "3.*")
	iNot4Star := labels.MustNewMatcher(labels.MatchNotRegexp, "i", "4.*")
	iNot1Plus := labels.MustNewMatcher(labels.MatchNotRegexp, "i", "1.+")
	// Many "not equal" regexp matchers that all reduce to a set match (literal
	// value), so none of them scan label values. This is the case that
	// regressed in the first attempt at #14619 (PR #15680); combining must not
	// touch it.
	manyNotLiteralRegexp := make([]*labels.Matcher, 0, 55)
	for k := 1; k <= 55; k++ {
		manyNotLiteralRegexp = append(manyNotLiteralRegexp, labels.MustNewMatcher(labels.MatchNotRegexp, "i", strconv.Itoa(k)))
	}
	jFooBar := labels.MustNewMatcher(labels.MatchRegexp, "j", "foo|bar")
	jXXXYYY := labels.MustNewMatcher(labels.MatchRegexp, "j", "XXX|YYY")
	jXplus := labels.MustNewMatcher(labels.MatchRegexp, "j", "X.+")
	iCharSet := labels.MustNewMatcher(labels.MatchRegexp, "i", "1[0-9]")
	iAlternate := labels.MustNewMatcher(labels.MatchRegexp, "i", "(1|2|3|4|5|6|20|55)")
	iNotAlternate := labels.MustNewMatcher(labels.MatchNotRegexp, "i", "(1|2|3|4|5|6|20|55)")
	iXYZ := labels.MustNewMatcher(labels.MatchRegexp, "i", "X|Y|Z")
	iNotXYZ := labels.MustNewMatcher(labels.MatchNotRegexp, "i", "X|Y|Z")
	cases := []struct {
		name     string
		matchers []*labels.Matcher
	}{
		{`n="1"`, []*labels.Matcher{n1}},
		{`n="X"`, []*labels.Matcher{nX}},
		{`n="1",j="foo"`, []*labels.Matcher{n1, jFoo}},
		{`n="X",j="foo"`, []*labels.Matcher{nX, jFoo}},
		{`j="foo",n="1"`, []*labels.Matcher{jFoo, n1}},
		{`n="1",j!="foo"`, []*labels.Matcher{n1, jNotFoo}},
		{`n="1",i!="2"`, []*labels.Matcher{n1, iNot2}},
		{`n="0_1",j="foo,a="1"`, []*labels.Matcher{n0_1, jFoo, a1}},
		{`n="X",j!="foo"`, []*labels.Matcher{nX, jNotFoo}},
		{`i=~"1[0-9]",j=~"foo|bar"`, []*labels.Matcher{iCharSet, jFooBar}},
		{`j=~"foo|bar"`, []*labels.Matcher{jFooBar}},
		{`j=~"XXX|YYY"`, []*labels.Matcher{jXXXYYY}},
		{`j=~"X.+"`, []*labels.Matcher{jXplus}},
		{`i=~"(1|2|3|4|5|6|20|55)"`, []*labels.Matcher{iAlternate}},
		{`i!~"(1|2|3|4|5|6|20|55)"`, []*labels.Matcher{iNotAlternate}},
		{`i=~"X|Y|Z"`, []*labels.Matcher{iXYZ}},
		{`i!~"X|Y|Z"`, []*labels.Matcher{iNotXYZ}},
		{`i=~".*"`, []*labels.Matcher{iStar}},
		{`i=~"1.*"`, []*labels.Matcher{i1Star}},
		{`i=~".*1"`, []*labels.Matcher{iStar1}},
		{`i=~".+"`, []*labels.Matcher{iPlus}},
		{`i=~".+",j=~"X.+"`, []*labels.Matcher{iPlus, jXplus}},
		{`i=~""`, []*labels.Matcher{iEmptyRe}},
		{`i!=""`, []*labels.Matcher{iNotEmpty}},
		{`i!="",n="X"`, []*labels.Matcher{iNotEmpty, nX}},
		{`i!~"",n="X"`, []*labels.Matcher{iNotEmptyRe, nX}},
		{`i=~".+",n="X"`, []*labels.Matcher{iPlus, nX}},
		{`i!="",n="1"`, []*labels.Matcher{iNotEmpty, n1}},
		{`i=~".+",n="1"`, []*labels.Matcher{iPlus, n1}},
		{`j=~"X.+",i!=""`, []*labels.Matcher{jXplus, iNotEmpty}},
		{`j=~"X.+",i=~".+"`, []*labels.Matcher{jXplus, iPlus}},
		{`i!="",j=~"X.+"`, []*labels.Matcher{iNotEmpty, jXplus}},
		{`n="1",i=~".*",j="foo"`, []*labels.Matcher{n1, iStar, jFoo}},
		{`n="X",i=~".*",j="foo"`, []*labels.Matcher{nX, iStar, jFoo}},
		{`n="1",i=~".*",i!="2",j="foo"`, []*labels.Matcher{n1, iStar, iNot2, jFoo}},
		{`n="1",i!=""`, []*labels.Matcher{n1, iNotEmpty}},
		{`n="1",i!="",j="foo"`, []*labels.Matcher{n1, iNotEmpty, jFoo}},
		{`n="1",i!="",j=~"X.+"`, []*labels.Matcher{n1, iNotEmpty, jXplus}},
		{`n="1",i!="",j=~"XXX|YYY"`, []*labels.Matcher{n1, iNotEmpty, jXXXYYY}},
		{`n="1",i=~"X|Y|Z",j="foo"`, []*labels.Matcher{n1, iXYZ, jFoo}},
		{`n="1",i!~"X|Y|Z",j="foo"`, []*labels.Matcher{n1, iNotXYZ, jFoo}},
		{`n="1",i=~".+",j="foo"`, []*labels.Matcher{n1, iPlus, jFoo}},
		{`n="1",i=~"1.+",j="foo"`, []*labels.Matcher{n1, i1Plus, jFoo}},
		{`n="1",i=~".*1.*",j="foo"`, []*labels.Matcher{n1, iStar1Star, jFoo}},
		{`n="1",i=~".+",i!="2",j="foo"`, []*labels.Matcher{n1, iPlus, iNot2, jFoo}},
		{`n="1",i=~".+",i!~"2.*",j="foo"`, []*labels.Matcher{n1, iPlus, iNot2Star, jFoo}},
		{`n="1",i=~".+",i!~".*2.*",j="foo"`, []*labels.Matcher{n1, iPlus, iNotStar2Star, jFoo}},
		{`n="X",i=~".+",i!~".*2.*",j="foo"`, []*labels.Matcher{nX, iPlus, iNotStar2Star, jFoo}},
		// Multiple regexp matchers on the same label name. These exercise the
		// same-label scan-combining path: without combining, each matcher scans
		// all values of "i" independently. See issue #14619.
		{`i!~"1.*",i!~"2.*",i!~"3.*",i!~"4.*"`, []*labels.Matcher{iNot1Star, iNot2Star, iNot3Star, iNot4Star}},
		{`n="1",i!~"1.*",i!~"2.*",i!~"3.*",i!~"4.*"`, []*labels.Matcher{n1, iNot1Star, iNot2Star, iNot3Star, iNot4Star}},
		{`n="1",i=~".+",i!~"1.*",i!~"3.*",j="foo"`, []*labels.Matcher{n1, iPlus, iNot1Star, iNot3Star, jFoo}},
		{`i=~"1.+",i=~".*1.*"`, []*labels.Matcher{i1Plus, iStar1Star}},
		// Direct lookups after regexps on the same label, as for a metric-name matcher.
		{`i=~"1.+",i=~".*1.*",n="X"`, []*labels.Matcher{i1Plus, iStar1Star, nX}},
		{`i=~"1.+",i=~".*1.*",n="1"`, []*labels.Matcher{i1Plus, iStar1Star, n1}},
		{`i=~"1.+",i=~".*1.*",j=~"XXX|YYY"`, []*labels.Matcher{i1Plus, iStar1Star, jXXXYYY}},
		// Cases reproduced from the closed PR #15680 to guard against the
		// allocation/CPU regression it introduced.
		{`i!~"1",...,i!~"55"`, manyNotLiteralRegexp},
		{`i!~"1.+",i!~".*2.*",i!="2"`, []*labels.Matcher{iNot1Plus, iNotStar2Star, iNot2}},
	}

	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			matchers := make([]*labels.Matcher, len(c.matchers))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				// Restore the selector order because PostingsForMatchers sorts in place.
				copy(matchers, c.matchers)
				p, err := PostingsForMatchers(ctx, ir, matchers...)
				require.NoError(b, err)
				// Iterate over the postings
				for p.Next() {
					// Do nothing
				}
				require.NoError(b, p.Err())
			}
		})
	}
}

func benchmarkLabelValuesWithMatchers(b *testing.B, ir IndexReader) {
	i1 := labels.MustNewMatcher(labels.MatchEqual, "i", "1")
	i1Plus := labels.MustNewMatcher(labels.MatchRegexp, "i", "1.+")
	i1PostingsBenchSuffix := labels.MustNewMatcher(labels.MatchEqual, "i", "1"+postingsBenchSuffix)
	iSuffix := labels.MustNewMatcher(labels.MatchRegexp, "i", ".+ddd")
	iStar := labels.MustNewMatcher(labels.MatchRegexp, "i", ".*")
	jNotFoo := labels.MustNewMatcher(labels.MatchNotEqual, "j", "foo")
	jXXXYYY := labels.MustNewMatcher(labels.MatchRegexp, "j", "XXX|YYY")
	jXplus := labels.MustNewMatcher(labels.MatchRegexp, "j", "X.+")
	n1 := labels.MustNewMatcher(labels.MatchEqual, "n", "1"+postingsBenchSuffix)
	nX := labels.MustNewMatcher(labels.MatchNotEqual, "n", "X"+postingsBenchSuffix)
	nPlus := labels.MustNewMatcher(labels.MatchRegexp, "n", ".+")

	ctx := context.Background()

	cases := []struct {
		name      string
		labelName string
		matchers  []*labels.Matcher
	}{
		// i is never "1", this isn't matching anything.
		{`i with i="1"`, "i", []*labels.Matcher{i1}},
		// i has 100k values.
		{`i with n="1"`, "i", []*labels.Matcher{n1}},
		{`i with n=".+"`, "i", []*labels.Matcher{nPlus}},
		{`i with n="1",j!="foo"`, "i", []*labels.Matcher{n1, jNotFoo}},
		{`i with n="1",j=~"X.+"`, "i", []*labels.Matcher{n1, jXplus}},
		{`i with n="1",j=~"XXX|YYY"`, "i", []*labels.Matcher{n1, jXXXYYY}},
		{`i with n="X",j!="foo"`, "i", []*labels.Matcher{nX, jNotFoo}},
		{`i with n="1",i=~".*",j!="foo"`, "i", []*labels.Matcher{n1, iStar, jNotFoo}},
		// matchers on i itself
		{`i with i="1aaa...ddd"`, "i", []*labels.Matcher{i1PostingsBenchSuffix}},
		{`i with i=~"1.+"`, "i", []*labels.Matcher{i1Plus}},
		{`i with i=~"1.+",i=~".+ddd"`, "i", []*labels.Matcher{i1Plus, iSuffix}},
		// n has 10 values.
		{`n with j!="foo"`, "n", []*labels.Matcher{jNotFoo}},
		{`n with i="1"`, "n", []*labels.Matcher{i1}},
		{`n with i=~"1.+"`, "n", []*labels.Matcher{i1Plus}},
		// there's no label "none"
		{`none with i=~"1"`, "none", []*labels.Matcher{i1Plus}},
	}

	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			for b.Loop() {
				_, err := labelValuesWithMatchers(ctx, ir, c.labelName, nil, c.matchers...)
				require.NoError(b, err)
			}
		})
	}
}

func BenchmarkMergedStringIter(b *testing.B) {
	numSymbols := 100000
	s := make([]string, numSymbols)
	for i := range numSymbols {
		s[i] = fmt.Sprintf("symbol%v", i)
	}

	for b.Loop() {
		it := NewMergedStringIter(index.NewStringListIter(s), index.NewStringListIter(s))
		for range 100 {
			it = NewMergedStringIter(it, index.NewStringListIter(s))
		}

		for it.Next() {
			require.NotNil(b, it.At())
			require.NoError(b, it.Err())
		}
	}

	b.ReportAllocs()
}

func createHeadForBenchmarkSelect(b *testing.B, numSeries int, addSeries func(app storage.AppenderV2, i int)) (*Head, *DB) {
	dir := b.TempDir()
	opts := DefaultOptions()
	opts.OutOfOrderCapMax = 255
	opts.OutOfOrderTimeWindow = 1000
	db, err := Open(dir, nil, nil, opts, nil)
	require.NoError(b, err)
	b.Cleanup(func() {
		require.NoError(b, db.Close())
	})
	h := db.Head()

	app := h.AppenderV2(context.Background())
	for i := range numSeries {
		addSeries(app, i)
		app = commitIfBatchIsFull(b, h, app, int64(i)+1, 1000)
	}
	require.NoError(b, app.Commit())
	return h, db
}

func benchmarkSelect(b *testing.B, queryable storage.Queryable, numSeries int, sorted bool, failAfter uint64) {
	matcher := labels.MustNewMatcher(labels.MatchEqual, "foo", "bar")
	b.ResetTimer()
	for s := 1; s <= numSeries; s *= 10 {
		b.Run(fmt.Sprintf("%dof%d", s, numSeries), func(b *testing.B) {
			q, err := queryable.Querier(0, int64(s-1))
			require.NoError(b, err)

			b.ResetTimer()
			for b.Loop() {
				ctx := context.Background()
				if failAfter > 0 {
					ctx = &testutil.MockContextErrAfter{FailAfter: failAfter}
				}
				ss := q.Select(ctx, sorted, nil, matcher)
				for ss.Next() {
				}
				if failAfter == 0 {
					require.NoError(b, ss.Err())
				}
			}
			q.Close()
		})
	}
}

func BenchmarkQuerierSelect(b *testing.B) {
	numSeries := 1000000
	h, db := createHeadForBenchmarkSelect(b, numSeries, func(app storage.AppenderV2, i int) {
		_, err := app.Append(0, labels.FromStrings("foo", "bar", "i", fmt.Sprintf("%d%s", i, postingsBenchSuffix)), 0, int64(i), 0, nil, nil, storage.AOptions{})
		if err != nil {
			b.Fatal(err)
		}
	})

	b.Run("Head", func(b *testing.B) {
		benchmarkSelect(b, db, numSeries, false, 0)
	})
	b.Run("SortedHead", func(b *testing.B) {
		benchmarkSelect(b, db, numSeries, true, 0)
	})
	// Cancel at the first context check after PostingsForMatchers, which is inside SortedPostings.
	b.Run("SortedHeadCanceled", func(b *testing.B) {
		benchmarkSelect(b, db, numSeries, true, 2)
	})

	b.Run("Block", func(b *testing.B) {
		tmpdir := b.TempDir()

		blockdir := createBlockFromHead(b, tmpdir, h)
		block, err := OpenBlock(nil, blockdir, nil, nil)
		require.NoError(b, err)
		defer func() {
			require.NoError(b, block.Close())
		}()

		benchmarkSelect(b, (*queryableBlock)(block), numSeries, false, 0)
	})
}

// Type wrapper to let a Block be a Queryable in benchmarkSelect().
type queryableBlock Block

func (pb *queryableBlock) Querier(mint, maxt int64) (storage.Querier, error) {
	return NewBlockQuerier((*Block)(pb), mint, maxt)
}

func BenchmarkQuerierSelectWithOutOfOrder(b *testing.B) {
	numSeries := 1000000
	_, db := createHeadForBenchmarkSelect(b, numSeries, func(app storage.AppenderV2, i int) {
		l := labels.FromStrings("foo", "bar", "i", fmt.Sprintf("%d%s", i, postingsBenchSuffix))
		ref, err := app.Append(0, l, 0, int64(i+1), 0, nil, nil, storage.AOptions{})
		if err != nil {
			b.Fatal(err)
		}
		_, err = app.Append(ref, l, 0, int64(i), 1, nil, nil, storage.AOptions{}) // Out of order sample
		if err != nil {
			b.Fatal(err)
		}
	})

	b.Run("Head", func(b *testing.B) {
		benchmarkSelect(b, db, numSeries, false, 0)
	})
}

// BenchmarkSearchLabelValues measures a full result consumption over a warm
// index. The values are appended in a permuted order, so the head's in-memory
// value list is not ascending and a limit cannot be applied while reading.
func BenchmarkSearchLabelValues(b *testing.B) {
	for _, cardinality := range []int{1000, 100000} {
		b.Run(fmt.Sprintf("values=%d", cardinality), func(b *testing.B) {
			head, _ := newTestHead(b, 2000, compression.None, false)
			ctx := b.Context()
			app := head.AppenderV2(ctx)
			for _, i := range rand.New(rand.NewPCG(1, 2)).Perm(cardinality) {
				_, err := app.Append(0, labels.FromStrings(
					"__name__", fmt.Sprintf("metric_%06d%s", i, postingsBenchSuffix),
					"job", "api",
				), 0, 100, 1, nil, nil, storage.AOptions{})
				require.NoError(b, err)
			}
			require.NoError(b, app.Commit())

			block, err := OpenBlock(nil, createBlockFromHead(b, b.TempDir(), head), nil, nil)
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, block.Close()) })

			for _, backend := range []struct {
				name   string
				reader BlockReader
			}{
				{"Head", head},
				{"Block", block},
			} {
				b.Run(backend.name, func(b *testing.B) {
					q, err := NewBlockQuerier(backend.reader, 0, 200)
					require.NoError(b, err)
					b.Cleanup(func() { require.NoError(b, q.Close()) })
					searcher := q.(storage.Searcher)
					// A cursor page from the middle of the value range.
					resumeAfter := fmt.Sprintf("metric_%06d%s", cardinality/2, postingsBenchSuffix)

					for _, tc := range []struct {
						name     string
						hints    *storage.SearchHints
						matchers []*labels.Matcher
					}{
						{"limit=100", &storage.SearchHints{Limit: 100}, nil},
						{"limit=100_filter", &storage.SearchHints{Limit: 100, Filter: prefixFilter{"metric_00"}}, nil},
						{"limit=100_matcher", &storage.SearchHints{Limit: 100}, []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "job", "api")}},
						{"limit=100_filter_matcher", &storage.SearchHints{Limit: 100, Filter: prefixFilter{"metric_00"}}, []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "job", "api")}},
						{"limit=100_resume", &storage.SearchHints{Limit: 100, ResumeAfter: resumeAfter}, nil},
						{"limit=100_resume_matcher", &storage.SearchHints{Limit: 100, ResumeAfter: resumeAfter}, []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "job", "api")}},
						// The prefix accepts every value, so the page after the resume point is full.
						{"limit=100_filter_resume", &storage.SearchHints{Limit: 100, Filter: prefixFilter{"metric_"}, ResumeAfter: resumeAfter}, nil},
						{"limit=100_filter_matcher_resume", &storage.SearchHints{Limit: 100, Filter: prefixFilter{"metric_"}, ResumeAfter: resumeAfter}, []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "job", "api")}},
						// Every value scores 1.0, so score order ties on every value.
						{"limit=100_score", &storage.SearchHints{Limit: 100, Filter: prefixFilter{"metric_"}, OrderBy: storage.OrderByScoreDesc}, nil},
						{"limit=100_score_resume", &storage.SearchHints{Limit: 100, Filter: prefixFilter{"metric_"}, OrderBy: storage.OrderByScoreDesc, ResumeAfter: resumeAfter, ScoreAfter: 1.0}, nil},
						{"unlimited", &storage.SearchHints{}, nil},
					} {
						b.Run(tc.name, func(b *testing.B) {
							b.ReportAllocs()
							for b.Loop() {
								rs := searcher.SearchLabelValues(ctx, "__name__", tc.hints, tc.matchers...)
								count := 0
								for rs.Next() {
									_ = rs.At()
									count++
								}
								require.NoError(b, rs.Err())
								require.NoError(b, rs.Close())
								require.Positive(b, count)
							}
						})
					}
				})
			}
		})
	}
}
