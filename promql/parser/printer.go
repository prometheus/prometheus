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

package parser

import (
	"bytes"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/common/model"

	"github.com/prometheus/prometheus/model/labels"
)

// Tree returns a string of the tree structure of the given node.
func Tree(node Node) string {
	return tree(node, "")
}

func tree(node Node, level string) string {
	if node == nil {
		return fmt.Sprintf("%s |---- %T\n", level, node)
	}
	typs := strings.Split(fmt.Sprintf("%T", node), ".")[1]

	var t strings.Builder
	fmt.Fprintf(&t, "%s |---- %s :: %s\n", level, typs, node)

	level += " · · ·"

	for e := range ChildrenIter(node) {
		t.WriteString(tree(e, level))
	}

	return t.String()
}

func (node *EvalStmt) String() string {
	return "EVAL " + node.Expr.String()
}

func (es Expressions) String() (s string) {
	switch len(es) {
	case 0:
		return ""
	case 1:
		return es[0].String()
	}
	b := bytes.NewBuffer(make([]byte, 0, 1024))
	b.WriteString(es[0].String())
	for _, e := range es[1:] {
		b.WriteString(", ")
		b.WriteString(e.String())
	}
	return b.String()
}

func (node *AggregateExpr) String() string {
	b := bytes.NewBuffer(make([]byte, 0, 1024))
	node.writeAggOpStr(b)
	b.WriteString("(")
	// A failed parse (e.g. missing or too few arguments) can leave Param or Expr nil.
	// Print only the parts that were parsed.
	if node.Op.IsAggregatorWithParam() && node.Param != nil {
		b.WriteString(node.Param.String())
		if node.Expr != nil {
			b.WriteString(", ")
		}
	}
	if node.Expr != nil {
		b.WriteString(node.Expr.String())
	}
	b.WriteString(")")

	return b.String()
}

func (node *AggregateExpr) ShortString() string {
	b := bytes.NewBuffer(make([]byte, 0, 1024))
	node.writeAggOpStr(b)
	return b.String()
}

func (node *AggregateExpr) writeAggOpStr(b *bytes.Buffer) {
	b.WriteString(node.Op.String())

	switch {
	case node.Without:
		b.WriteString(" without (")
		writeLabels(b, node.Grouping, node.unquotedUTF8Names)
		b.WriteString(") ")
	case len(node.Grouping) > 0:
		b.WriteString(" by (")
		writeLabels(b, node.Grouping, node.unquotedUTF8Names)
		b.WriteString(") ")
	}
}

func writeLabels(b *bytes.Buffer, ss []string, unquotedUTF8Names bool) {
	for i, s := range ss {
		if i > 0 {
			b.WriteString(", ")
		}
		if labelNameRequiresQuoting(s, unquotedUTF8Names) {
			b.Write(strconv.AppendQuote(b.AvailableBuffer(), s))
		} else {
			b.WriteString(s)
		}
	}
}

// labelsLen returns the number of bytes writeLabels writes for ss, without
// building the string. It exists so estimateSize can size a matching clause
// without allocating a copy of it that writeTo then builds again.
func labelsLen(ss []string, unquotedUTF8Names bool) int {
	n := 0
	for i, s := range ss {
		if i > 0 {
			n += 2
		}
		if labelNameRequiresQuoting(s, unquotedUTF8Names) {
			n += len(strconv.Quote(s))
		} else {
			n += len(s)
		}
	}
	return n
}

func labelNameRequiresQuoting(s string, unquotedUTF8Names bool) bool {
	if !unquotedUTF8Names {
		return !model.LegacyValidation.IsValidLabelName(s)
	}
	if s == "" {
		return true
	}
	for i, r := range s {
		if (i == 0 && !isNameStart(r)) || (i > 0 && !isNameContinue(r)) {
			return true
		}
	}
	return false
}

// writeStringsJoin is like strings.Join but appending to a bytes.Buffer.
func writeStringsJoin(b *bytes.Buffer, elems []string, sep string) {
	if len(elems) == 0 {
		return
	}
	b.WriteString(elems[0])
	for _, s := range elems[1:] {
		b.WriteString(sep)
		b.WriteString(s)
	}
}

func (node *BinaryExpr) returnBool() string {
	if node.ReturnBool {
		return " bool"
	}
	return ""
}

func (node *BinaryExpr) String() string {
	var b bytes.Buffer
	b.Grow(estimateSize(node))
	node.writeTo(&b)
	return b.String()
}

// writeTo writes the expression into b without building an intermediate string
// for each nested operand, so printing an expression tree allocates once for
// the whole tree rather than once per level.
func (node *BinaryExpr) writeTo(b *bytes.Buffer) {
	writeToExpr(b, node.lhs())
	b.WriteByte(' ')
	b.WriteString(node.Op.String())
	b.WriteString(node.returnBool())
	b.WriteString(node.getMatchingStr())
	b.WriteByte(' ')
	writeToExpr(b, node.RHS)
}

// estimateSize returns a capacity hint for printing e. It counts nodes rather
// than characters, which is enough to allocate the buffer once for a deeply
// nested tree, and it allocates nothing itself.
func estimateSize(e Expr) int {
	switch node := e.(type) {
	case *BinaryExpr:
		return 2 + estimateSize(node.LHS) + estimateSize(node.RHS) + len(node.Op.String()) + node.matchingStrLen()
	case *ParenExpr:
		return 2 + estimateSize(node.Expr)
	case *UnaryExpr:
		return 1 + estimateSize(node.Expr)
	case *VectorSelector:
		n := len(node.Name)
		for _, matcher := range node.LabelMatchers {
			if matcher == nil {
				continue
			}
			n += len(matcher.Name) + len(matcher.Value) + 4
		}
		return n + 8
	}
	return 16
}

// writeToExpr writes e into b, using e's own writeTo where it has one so nested
// expressions share a single buffer.
func writeToExpr(b *bytes.Buffer, e Expr) {
	switch node := e.(type) {
	case *BinaryExpr:
		node.writeTo(b)
	case *ParenExpr:
		node.writeTo(b)
	case *UnaryExpr:
		node.writeTo(b)
	default:
		b.WriteString(e.String())
	}
}

// lhs returns the left operand to print, in parentheses if it is the base of
// ^ and prints with a leading sign. ^ binds tighter than a unary sign, so a
// bare +Inf ^ 2 or -x ^ 2 would parse back as the sign applied to the power.
func (node *BinaryExpr) lhs() Expr {
	if node.Op == POW && printsWithSign(node.LHS) {
		return &ParenExpr{Expr: node.LHS}
	}
	return node.LHS
}

// printsWithSign reports whether e's String() may start with + or -. It errs
// towards true: a NaN or a zero duration with the sign bit set gets harmless
// parentheses.
func printsWithSign(e Expr) bool {
	switch e := e.(type) {
	case *NumberLiteral:
		return math.Signbit(e.Val) || math.IsInf(e.Val, 1)
	case *UnaryExpr:
		return true
	case *StepInvariantExpr:
		return printsWithSign(e.Expr)
	}
	return false
}

func (node *BinaryExpr) ShortString() string {
	return node.Op.String() + node.returnBool() + node.getMatchingStr()
}

func (node *BinaryExpr) getMatchingStr() string {
	matching := ""
	var b bytes.Buffer
	vm := node.VectorMatching
	if vm != nil {
		if len(vm.MatchingLabels) > 0 || vm.On || vm.Card == CardManyToOne || vm.Card == CardOneToMany {
			vmTag := "ignoring"
			if vm.On {
				vmTag = "on"
			}
			b.WriteString(" " + vmTag + " (")
			writeLabels(&b, vm.MatchingLabels, node.unquotedUTF8Names)
			b.WriteString(")")
			matching = b.String()
		}

		if vm.Card == CardManyToOne || vm.Card == CardOneToMany {
			vmCard := "right"
			if vm.Card == CardManyToOne {
				vmCard = "left"
			}
			b.Reset()
			b.WriteString(" group_" + vmCard + " (")
			writeLabels(&b, vm.Include, node.unquotedUTF8Names)
			b.WriteString(")")
			matching += b.String()
		}

		if vm.FillValues.LHS != nil || vm.FillValues.RHS != nil {
			if vm.FillValues.LHS != nil && vm.FillValues.RHS != nil && *vm.FillValues.LHS == *vm.FillValues.RHS {
				matching += fmt.Sprintf(" fill (%v)", *vm.FillValues.LHS)
			} else {
				if vm.FillValues.LHS != nil {
					matching += fmt.Sprintf(" fill_left (%v)", *vm.FillValues.LHS)
				}
				if vm.FillValues.RHS != nil {
					matching += fmt.Sprintf(" fill_right (%v)", *vm.FillValues.RHS)
				}
			}
		}
	}
	return matching
}

// matchingStrLen returns the length of getMatchingStr's result without
// building it, so sizing the print buffer does not allocate a matching clause
// that writeTo then allocates a second time.
func (node *BinaryExpr) matchingStrLen() int {
	vm := node.VectorMatching
	if vm == nil {
		return 0
	}
	n := 0
	if len(vm.MatchingLabels) > 0 || vm.On || vm.Card == CardManyToOne || vm.Card == CardOneToMany {
		vmTag := "ignoring"
		if vm.On {
			vmTag = "on"
		}
		// " " + tag + " (" + labels + ")"
		n += 1 + len(vmTag) + 2 + labelsLen(vm.MatchingLabels, node.unquotedUTF8Names) + 1
	}
	if vm.Card == CardManyToOne || vm.Card == CardOneToMany {
		vmCard := "right"
		if vm.Card == CardManyToOne {
			vmCard = "left"
		}
		// " group_" + card + " (" + labels + ")"
		n += 1 + len("group_") + len(vmCard) + 2 + labelsLen(vm.Include, node.unquotedUTF8Names) + 1
	}
	if vm.FillValues.LHS != nil || vm.FillValues.RHS != nil {
		if vm.FillValues.LHS != nil && vm.FillValues.RHS != nil && *vm.FillValues.LHS == *vm.FillValues.RHS {
			n += len(fmt.Sprintf(" fill (%v)", *vm.FillValues.LHS))
		} else {
			if vm.FillValues.LHS != nil {
				n += len(fmt.Sprintf(" fill_left (%v)", *vm.FillValues.LHS))
			}
			if vm.FillValues.RHS != nil {
				n += len(fmt.Sprintf(" fill_right (%v)", *vm.FillValues.RHS))
			}
		}
	}
	return n
}

func (node *DurationExpr) String() string {
	b := bytes.NewBuffer(make([]byte, 0, 1024))
	node.writeTo(b)
	return b.String()
}

func (node *DurationExpr) writeTo(b *bytes.Buffer) {
	if node.Wrapped {
		b.WriteByte('(')
	}

	switch {
	case node.Op == STEP:
		b.WriteString("step()")
	case node.Op == RANGE:
		b.WriteString("range()")
	case node.Op == MIN_OF:
		b.WriteString("min_of(")
		b.WriteString(node.LHS.String())
		b.WriteString(", ")
		b.WriteString(node.RHS.String())
		b.WriteByte(')')
	case node.Op == MAX_OF:
		b.WriteString("max_of(")
		b.WriteString(node.LHS.String())
		b.WriteString(", ")
		b.WriteString(node.RHS.String())
		b.WriteByte(')')
	case node.LHS == nil:
		// This is a unary duration expression.
		switch node.Op {
		case SUB:
			b.WriteString(node.Op.String())
			b.WriteString(node.RHS.String())
		case ADD:
			b.WriteString(node.RHS.String())
		default:
			// This should never happen.
			panic(fmt.Sprintf("unexpected unary duration expression: %s", node.Op))
		}
	default:
		b.WriteString(node.LHS.String())
		b.WriteByte(' ')
		b.WriteString(node.Op.String())
		b.WriteByte(' ')
		b.WriteString(node.RHS.String())
	}

	if node.Wrapped {
		b.WriteByte(')')
	}
}

func (node *DurationExpr) ShortString() string {
	return node.Op.String()
}

func (node *Call) String() string {
	return node.ShortString() + "(" + node.Args.String() + ")"
}

func (node *Call) ShortString() string {
	// A failed parse leaves Func nil for an unknown function name, and the AST does
	// not keep the name itself, so there is nothing to print for it.
	if node.Func == nil {
		return ""
	}
	return node.Func.Name
}

func (node *MatrixSelector) atOffset() (string, string) {
	vecSelector, ok := node.VectorSelector.(*VectorSelector)
	if !ok {
		// A failed parse can leave a non-vector expression here (e.g. `1[5m]`). Such an
		// operand cannot carry @ or offset modifiers, so there is nothing to print.
		return "", ""
	}
	offset := ""
	switch {
	case vecSelector.OriginalOffsetExpr != nil:
		offset = fmt.Sprintf(" offset %s", vecSelector.OriginalOffsetExpr)
	case vecSelector.OriginalOffset > time.Duration(0):
		offset = fmt.Sprintf(" offset %s", model.Duration(vecSelector.OriginalOffset))
	case vecSelector.OriginalOffset < time.Duration(0):
		offset = fmt.Sprintf(" offset -%s", model.Duration(-vecSelector.OriginalOffset))
	}
	at := ""
	switch {
	case vecSelector.Timestamp != nil:
		at = fmt.Sprintf(" @ %.3f", float64(*vecSelector.Timestamp)/1000.0)
	case vecSelector.StartOrEnd == START:
		at = " @ start()"
	case vecSelector.StartOrEnd == END:
		at = " @ end()"
	}
	return at, offset
}

func (node *MatrixSelector) String() string {
	rangeStr := model.Duration(node.Range).String()
	if node.RangeExpr != nil {
		rangeStr = node.RangeExpr.String()
	}
	vs, ok := node.VectorSelector.(*VectorSelector)
	if !ok {
		// A failed parse can leave a non-vector expression here (e.g. `1[5m]`), and a
		// hand-built node may have no operand at all. Neither can carry the selector-only
		// modifiers handled below, so print whatever is there with the range.
		inner := ""
		if node.VectorSelector != nil {
			inner = node.VectorSelector.String()
		}
		return fmt.Sprintf("%s[%s]", inner, rangeStr)
	}
	at, offset := node.atOffset()
	// Copy the Vector selector so we can modify it to not print @, offset, and other modifiers twice.
	vecSelector := *vs
	anchored, smoothed := vecSelector.Anchored, vecSelector.Smoothed
	vecSelector.OriginalOffset = 0
	vecSelector.OriginalOffsetExpr = nil
	vecSelector.Timestamp = nil
	vecSelector.StartOrEnd = 0
	vecSelector.Anchored = false
	vecSelector.Smoothed = false

	extendedAttribute := ""
	switch {
	case anchored:
		extendedAttribute = " anchored"
	case smoothed:
		extendedAttribute = " smoothed"
	}
	str := fmt.Sprintf("%s[%s]%s%s%s", vecSelector.String(), rangeStr, extendedAttribute, at, offset)

	return str
}

func (node *MatrixSelector) ShortString() string {
	at, offset := node.atOffset()
	rangeStr := model.Duration(node.Range).String()
	if node.RangeExpr != nil {
		rangeStr = node.RangeExpr.String()
	}
	return fmt.Sprintf("[%s]%s%s", rangeStr, at, offset)
}

func (node *SubqueryExpr) String() string {
	return fmt.Sprintf("%s%s", node.Expr.String(), node.getSubqueryTimeSuffix())
}

func (node *SubqueryExpr) ShortString() string {
	return node.getSubqueryTimeSuffix()
}

// getSubqueryTimeSuffix returns the '[<range>:<step>] @ <timestamp> offset <offset>' suffix of the subquery.
func (node *SubqueryExpr) getSubqueryTimeSuffix() string {
	step := ""
	if node.StepExpr != nil {
		step = node.StepExpr.String()
	} else if node.Step != 0 {
		step = model.Duration(node.Step).String()
	}
	offset := ""
	switch {
	case node.OriginalOffsetExpr != nil:
		offset = fmt.Sprintf(" offset %s", node.OriginalOffsetExpr)
	case node.OriginalOffset > time.Duration(0):
		offset = fmt.Sprintf(" offset %s", model.Duration(node.OriginalOffset))
	case node.OriginalOffset < time.Duration(0):
		offset = fmt.Sprintf(" offset -%s", model.Duration(-node.OriginalOffset))
	}
	at := ""
	switch {
	case node.Timestamp != nil:
		at = fmt.Sprintf(" @ %.3f", float64(*node.Timestamp)/1000.0)
	case node.StartOrEnd == START:
		at = " @ start()"
	case node.StartOrEnd == END:
		at = " @ end()"
	}
	rangeStr := model.Duration(node.Range).String()
	if node.RangeExpr != nil {
		rangeStr = node.RangeExpr.String()
	}
	return fmt.Sprintf("[%s:%s]%s%s", rangeStr, step, at, offset)
}

func (node *NumberLiteral) String() string {
	if node.Duration {
		// Round to whole milliseconds: Val is float64 seconds, so 1.001 is
		// stored as 1.000999... and truncating would print (1s1ms) as (1s).
		return (model.Duration(math.Round(node.Val*1000)) * model.Duration(time.Millisecond)).String()
	}
	return strconv.FormatFloat(node.Val, 'f', -1, 64)
}

func (node *ParenExpr) String() string {
	var b bytes.Buffer
	b.Grow(estimateSize(node))
	node.writeTo(&b)
	return b.String()
}

func (node *ParenExpr) writeTo(b *bytes.Buffer) {
	b.WriteByte('(')
	writeToExpr(b, node.Expr)
	b.WriteByte(')')
}

func (node *StringLiteral) String() string {
	return strconv.Quote(node.Val)
}

func (node *UnaryExpr) String() string {
	var b bytes.Buffer
	b.Grow(estimateSize(node))
	node.writeTo(&b)
	return b.String()
}

func (node *UnaryExpr) writeTo(b *bytes.Buffer) {
	b.WriteString(node.Op.String())
	writeToExpr(b, node.Expr)
}

func (node *UnaryExpr) ShortString() string {
	return node.Op.String()
}

func (node *VectorSelector) String() string {
	var labelStrings []string
	if len(node.LabelMatchers) > 1 {
		labelStrings = make([]string, 0, len(node.LabelMatchers)-1)
	}
	for _, matcher := range node.LabelMatchers {
		// A partially-built AST from a failed parse, or a hand-constructed selector, may
		// hold a nil matcher. Skip it so printing never panics.
		if matcher == nil {
			continue
		}
		// Only include the __name__ label if its equality matching and matches the name, but don't skip if it's an explicit empty name matcher.
		if matcher.Name == labels.MetricName && matcher.Type == labels.MatchEqual && matcher.Value == node.Name && matcher.Value != "" {
			continue
		}
		if !labelNameRequiresQuoting(matcher.Name, node.unquotedUTF8Names) {
			labelStrings = append(labelStrings, matcher.Name+matcher.Type.String()+strconv.Quote(matcher.Value))
		} else {
			labelStrings = append(labelStrings, matcher.String())
		}
	}
	b := bytes.NewBuffer(make([]byte, 0, 1024))
	name := node.Name
	if name != "" && !node.unquotedUTF8Names && !model.LegacyValidation.IsValidMetricName(name) {
		labelStrings = append(labelStrings, labels.MetricName+"="+strconv.Quote(name))
		name = ""
	}
	b.WriteString(name)
	if len(labelStrings) != 0 {
		b.WriteByte('{')
		sort.Strings(labelStrings)
		writeStringsJoin(b, labelStrings, ",")
		b.WriteByte('}')
	}
	switch {
	case node.Timestamp != nil:
		b.WriteString(" @ ")
		b.Write(strconv.AppendFloat(b.AvailableBuffer(), float64(*node.Timestamp)/1000.0, 'f', 3, 64))
	case node.StartOrEnd == START:
		b.WriteString(" @ start()")
	case node.StartOrEnd == END:
		b.WriteString(" @ end()")
	}
	switch {
	case node.Anchored:
		b.WriteString(" anchored")
	case node.Smoothed:
		b.WriteString(" smoothed")
	}
	switch {
	case node.OriginalOffsetExpr != nil:
		b.WriteString(" offset ")
		node.OriginalOffsetExpr.writeTo(b)
	case node.OriginalOffset > time.Duration(0):
		b.WriteString(" offset ")
		b.WriteString(model.Duration(node.OriginalOffset).String())
	case node.OriginalOffset < time.Duration(0):
		b.WriteString(" offset -")
		b.WriteString(model.Duration(-node.OriginalOffset).String())
	}
	return b.String()
}
