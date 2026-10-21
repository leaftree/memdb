package memdb

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"
)

// Op 条件运算符
type Op string

const (
	OpEq      Op = "eq"
	OpNe      Op = "ne"
	OpGt      Op = "gt"
	OpGe      Op = "gte"
	OpLt      Op = "lt"
	OpLe      Op = "lte"
	OpIn      Op = "in"
	OpNin     Op = "nin"
	OpBetween Op = "between"
)

func (o Op) valid() bool {
	switch o {
	case OpEq, OpNe, OpGt, OpGe, OpLt, OpLe, OpIn, OpNin, OpBetween:
		return true
	}
	return false
}

// Condition 查询条件
type Condition struct {
	Field string
	Op    Op
	Value interface{}
}

// Eq 等值条件
func Eq(field string, value interface{}) Condition {
	return Condition{Field: field, Op: OpEq, Value: value}
}

// Ne 不等条件
func Ne(field string, value interface{}) Condition {
	return Condition{Field: field, Op: OpNe, Value: value}
}

// Gt 大于条件
func Gt(field string, value interface{}) Condition {
	return Condition{Field: field, Op: OpGt, Value: value}
}

// Ge 大于等于条件
func Ge(field string, value interface{}) Condition {
	return Condition{Field: field, Op: OpGe, Value: value}
}

// Lt 小于条件
func Lt(field string, value interface{}) Condition {
	return Condition{Field: field, Op: OpLt, Value: value}
}

// Le 小于等于条件
func Le(field string, value interface{}) Condition {
	return Condition{Field: field, Op: OpLe, Value: value}
}

// In 包含条件
func In(field string, values ...interface{}) Condition {
	return Condition{Field: field, Op: OpIn, Value: values}
}

// Between 区间条件，闭区间 [from, to]
func Between(field string, from, to interface{}) Condition {
	return Condition{Field: field, Op: OpBetween, Value: []interface{}{from, to}}
}

func matchRow(data map[string]interface{}, conds []Condition) bool {
	for _, cond := range conds {
		val, ok := data[cond.Field]
		if !ok && cond.Value != nil {
			return false
		}
		if !matchCondition(val, cond) {
			return false
		}
	}
	return true
}

func matchCondition(val interface{}, cond Condition) bool {
	switch cond.Op {
	case OpEq:
		return equalValue(val, cond.Value)
	case OpNe:
		return !equalValue(val, cond.Value)
	case OpGt:
		return compareValues(val, cond.Value) > 0
	case OpGe:
		return compareValues(val, cond.Value) >= 0
	case OpLt:
		return compareValues(val, cond.Value) < 0
	case OpLe:
		return compareValues(val, cond.Value) <= 0
	case OpIn:
		for _, item := range toSlice(cond.Value) {
			if equalValue(val, item) {
				return true
			}
		}
		return false
	case OpNin:
		for _, item := range toSlice(cond.Value) {
			if equalValue(val, item) {
				return false
			}
		}
		return true
	case OpBetween:
		bounds := toSlice(cond.Value)
		if len(bounds) != 2 {
			return false
		}
		return compareValues(val, bounds[0]) >= 0 && compareValues(val, bounds[1]) <= 0
	}
	return false
}

func toSlice(v interface{}) []interface{} {
	switch n := v.(type) {
	case nil:
		return nil
	case []interface{}:
		return n
	case []int64:
		out := make([]interface{}, len(n))
		for i, item := range n {
			out[i] = item
		}
		return out
	case []string:
		out := make([]interface{}, len(n))
		for i, item := range n {
			out[i] = item
		}
		return out
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
		out := make([]interface{}, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			out[i] = rv.Index(i).Interface()
		}
		return out
	}
	return []interface{}{v}
}

// equalValue 比较两个值是否相等，数值与时间做跨类型归一化
func equalValue(a, b interface{}) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if ta, ok := a.(time.Time); ok {
		tb, err := toTime(b)
		return err == nil && ta.Equal(tb)
	}
	if tb, ok := b.(time.Time); ok {
		ta, err := toTime(a)
		return err == nil && ta.Equal(tb)
	}
	if isNumericKind(reflectKind(a)) && isNumericKind(reflectKind(b)) {
		fa, erra := toFloat64(a)
		fb, errb := toFloat64(b)
		return erra == nil && errb == nil && fa == fb
	}
	if ba, ok := a.(bool); ok {
		bb, err := toBool(b)
		return err == nil && ba == bb
	}
	if bb, ok := b.(bool); ok {
		ba, err := toBool(a)
		return err == nil && ba == bb
	}
	return reflect.DeepEqual(a, b)
}

// compareValues 比较两个值，nil 视为最小值
func compareValues(a, b interface{}) int {
	if a == nil || b == nil {
		switch {
		case a == nil && b == nil:
			return 0
		case a == nil:
			return -1
		default:
			return 1
		}
	}
	if ta, ok := a.(time.Time); ok {
		if tb, err := toTime(b); err == nil {
			return ta.Compare(tb)
		}
	}
	if isNumericKind(reflectKind(a)) && isNumericKind(reflectKind(b)) {
		fa, erra := toFloat64(a)
		fb, errb := toFloat64(b)
		if erra == nil && errb == nil {
			switch {
			case fa < fb:
				return -1
			case fa > fb:
				return 1
			}
			return 0
		}
	}
	if ba, ok := a.(bool); ok {
		if bb, err := toBool(b); err == nil {
			switch {
			case ba == bb:
				return 0
			case !ba:
				return -1
			default:
				return 1
			}
		}
	}
	sa, erra := toString(a)
	sb, errb := toString(b)
	if erra != nil || errb != nil {
		return strings.Compare(fmt.Sprintf("%v", a), fmt.Sprintf("%v", b))
	}
	return strings.Compare(sa, sb)
}

type sortField struct {
	name string
	desc bool
}

func sortRows(rows []map[string]interface{}, order []string) error {
	fields, err := parseOrder(order)
	if err != nil || len(fields) == 0 || len(rows) < 2 {
		return err
	}
	sort.SliceStable(rows, func(i, j int) bool {
		for _, f := range fields {
			cmp := compareValues(rows[i][f.name], rows[j][f.name])
			if cmp == 0 {
				continue
			}
			if f.desc {
				return cmp > 0
			}
			return cmp < 0
		}
		return false
	})
	return nil
}

func parseOrder(order []string) ([]sortField, error) {
	fields := make([]sortField, 0, len(order))
	for _, spec := range order {
		parts := strings.Fields(spec)
		if len(parts) == 0 {
			continue
		}
		desc := false
		if len(parts) > 1 {
			switch strings.ToLower(parts[1]) {
			case "desc":
				desc = true
			case "asc":
				desc = false
			default:
				return nil, fmt.Errorf("%w: order %q", ErrInvalidCondition, spec)
			}
		}
		fields = append(fields, sortField{name: parts[0], desc: desc})
	}
	return fields, nil
}

func reflectKind(v interface{}) reflect.Kind {
	if v == nil {
		return reflect.Invalid
	}
	return reflect.ValueOf(v).Kind()
}
