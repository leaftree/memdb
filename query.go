package memdb

import (
	"container/heap"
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

// Nin 不包含条件
func Nin(field string, values ...interface{}) Condition {
	return Condition{Field: field, Op: OpNin, Value: values}
}

// Between 区间条件，闭区间 [from, to]
func Between(field string, from, to interface{}) Condition {
	return Condition{Field: field, Op: OpBetween, Value: []interface{}{from, to}}
}

// valueKind 归一化后的值种类。比较时按种类走类型断言快路径，
// 避免每行每条件都做 reflect.DeepEqual 与字符串数值转换。
type valueKind uint8

const (
	kindNil valueKind = iota
	kindInt
	kindFloat
	kindBool
	kindTime
	kindString
	kindOther
)

// cmpValue 是条件值与行值的统一比较形式；raw 仅用于非正式类型的兼容回退。
type cmpValue struct {
	kind valueKind
	i    int64
	f    float64
	b    bool
	t    time.Time
	s    string
	raw  interface{}
}

// normalizeValue 按列类型归一化一个值。条件侧只在编译阶段调用一次，
// 行侧扫描时调用，只做类型断言，不依赖 reflect。
func normalizeValue(v interface{}, ct ColumnType) cmpValue {
	switch n := v.(type) {
	case nil:
		return cmpValue{kind: kindNil, raw: v}
	case *time.Time:
		if n == nil {
			return cmpValue{kind: kindNil, raw: v}
		}
		return normalizeValue(*n, ct)
	case time.Time:
		return cmpValue{kind: kindTime, t: n, raw: v}
	case bool:
		return cmpValue{kind: kindBool, b: n, raw: v}
	case int:
		return cmpValue{kind: kindInt, i: int64(n), raw: v}
	case int8:
		return cmpValue{kind: kindInt, i: int64(n), raw: v}
	case int16:
		return cmpValue{kind: kindInt, i: int64(n), raw: v}
	case int32:
		return cmpValue{kind: kindInt, i: int64(n), raw: v}
	case int64:
		return cmpValue{kind: kindInt, i: n, raw: v}
	case uint:
		return cmpValue{kind: kindInt, i: int64(n), raw: v}
	case uint8:
		return cmpValue{kind: kindInt, i: int64(n), raw: v}
	case uint16:
		return cmpValue{kind: kindInt, i: int64(n), raw: v}
	case uint32:
		return cmpValue{kind: kindInt, i: int64(n), raw: v}
	case uint64:
		return cmpValue{kind: kindInt, i: int64(n), raw: v}
	case float32:
		return cmpValue{kind: kindFloat, f: float64(n), raw: v}
	case float64:
		return cmpValue{kind: kindFloat, f: n, raw: v}
	case string:
		// 条件值按列类型预转换，行值通常已是该类型，扫描时无需再解析。
		switch ct {
		case ColumnInt:
			if x, err := toInt64(n); err == nil {
				return cmpValue{kind: kindInt, i: x, raw: v}
			}
		case ColumnFloat:
			if x, err := toFloat64(n); err == nil {
				return cmpValue{kind: kindFloat, f: x, raw: v}
			}
		case ColumnBool:
			if x, err := toBool(n); err == nil {
				return cmpValue{kind: kindBool, b: x, raw: v}
			}
		case ColumnTime:
			if x, err := toTime(n); err == nil {
				return cmpValue{kind: kindTime, t: x, raw: v}
			}
		}
		return cmpValue{kind: kindString, s: n, raw: v}
	case []byte:
		return cmpValue{kind: kindString, s: string(n), raw: v}
	}
	return cmpValue{kind: kindOther, raw: v}
}

// cmpValues 比较两个归一化值：nil 最小，数值跨整型/浮点比较，其余同类型直接比较。
func cmpValues(a, b cmpValue) int {
	switch {
	case a.kind == kindNil || b.kind == kindNil:
		switch {
		case a.kind == kindNil && b.kind == kindNil:
			return 0
		case a.kind == kindNil:
			return -1
		default:
			return 1
		}
	case a.kind == kindInt && b.kind == kindInt:
		switch {
		case a.i < b.i:
			return -1
		case a.i > b.i:
			return 1
		}
		return 0
	case (a.kind == kindInt || a.kind == kindFloat) && (b.kind == kindInt || b.kind == kindFloat):
		fa, fb := a.f, b.f
		if a.kind == kindInt {
			fa = float64(a.i)
		}
		if b.kind == kindInt {
			fb = float64(b.i)
		}
		switch {
		case fa < fb:
			return -1
		case fa > fb:
			return 1
		}
		return 0
	case a.kind == kindTime && b.kind == kindTime:
		return a.t.Compare(b.t)
	case a.kind == kindBool && b.kind == kindBool:
		switch {
		case a.b == b.b:
			return 0
		case !a.b:
			return -1
		default:
			return 1
		}
	case a.kind == kindString && b.kind == kindString:
		return strings.Compare(a.s, b.s)
	default:
		// 非正式类型（结构体、切片等）才回退到兼容比较，热路径不会走到这里。
		return compareValues(a.raw, b.raw)
	}
}

func valuesEqual(a, b cmpValue) bool {
	if a.kind == kindTime && b.kind == kindTime {
		return a.t.Equal(b.t) // 保留 time.Time 单调时钟的等值语义
	}
	return cmpValues(a, b) == 0
}

// compiledCond 是绑定 schema 后的条件：列已转为下标，值已按列类型预转换。
type compiledCond struct {
	field   string
	index   int
	colType ColumnType
	op      Op
	value   cmpValue
	items   []cmpValue
}

// compileConditions 校验并编译条件，返回的错误与旧 parseConditions 一致。
func compileConditions(schema *Schema, conds []Condition) ([]compiledCond, error) {
	out := make([]compiledCond, 0, len(conds))
	for _, cond := range conds {
		col, ok := schema.Column(cond.Field)
		if !ok {
			return nil, fmt.Errorf("%w: %s.%s", ErrColumnNotFound, schema.Name, cond.Field)
		}
		if cond.Op == "" {
			cond.Op = OpEq
		}
		if !cond.Op.valid() {
			return nil, fmt.Errorf("%w: %s %s", ErrInvalidCondition, cond.Op, cond.Field)
		}
		compiled := compiledCond{
			field:   cond.Field,
			index:   schema.positions[cond.Field],
			colType: col.Type,
			op:      cond.Op,
		}
		switch cond.Op {
		case OpIn, OpNin, OpBetween:
			values := toSlice(cond.Value)
			compiled.items = make([]cmpValue, len(values))
			for i, item := range values {
				compiled.items[i] = normalizeValue(item, col.Type)
			}
		default:
			compiled.value = normalizeValue(cond.Value, col.Type)
		}
		out = append(out, compiled)
	}
	return out, nil
}

// matchCompiledRow 按列下标直接取值并比较，调用方需持有行读锁或保证行未被并发写入。
func matchCompiledRow(values []interface{}, conds []compiledCond) bool {
	for i := range conds {
		cond := &conds[i]
		var raw interface{}
		if cond.index >= 0 && cond.index < len(values) {
			raw = values[cond.index]
		}
		val := normalizeValue(raw, cond.colType)
		if !matchCompiledValue(val, cond) {
			return false
		}
	}
	return true
}

func matchCompiledValue(val cmpValue, cond *compiledCond) bool {
	switch cond.op {
	case OpEq:
		return valuesEqual(val, cond.value)
	case OpNe:
		return !valuesEqual(val, cond.value)
	case OpGt:
		return cmpValues(val, cond.value) > 0
	case OpGe:
		return cmpValues(val, cond.value) >= 0
	case OpLt:
		return cmpValues(val, cond.value) < 0
	case OpLe:
		return cmpValues(val, cond.value) <= 0
	case OpIn:
		for i := range cond.items {
			if valuesEqual(val, cond.items[i]) {
				return true
			}
		}
		return false
	case OpNin:
		for i := range cond.items {
			if valuesEqual(val, cond.items[i]) {
				return false
			}
		}
		return true
	case OpBetween:
		return len(cond.items) == 2 &&
			cmpValues(val, cond.items[0]) >= 0 && cmpValues(val, cond.items[1]) <= 0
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

// equalValue 比较两个值是否相等，数值与时间做跨类型归一化（兼容回退与对外测试使用）。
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

// compareValues 比较两个值，nil 视为最小值（兼容回退）。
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
	name    string
	index   int // schema.Columns 下标，-1 表示未知列（与旧行为一致，不参与排序）
	colType ColumnType
	desc    bool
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

func compileOrder(schema *Schema, order []string) ([]sortField, error) {
	fields, err := parseOrder(order)
	if err != nil {
		return nil, err
	}
	for i := range fields {
		fields[i].index = -1
		if col, ok := schema.Column(fields[i].name); ok {
			fields[i].index = schema.positions[fields[i].name]
			fields[i].colType = col.Type
		}
	}
	return fields, nil
}

// orderedRow 是排序键快照：在行锁内取好值，避免在比较器里反复加锁。
type orderedRow struct {
	item *Row
	keys []cmpValue
	seq  int // 原始行序，等值时的稳定次序
}

func compareOrdered(a, b orderedRow, fields []sortField) int {
	for i, f := range fields {
		cmp := cmpValues(a.keys[i], b.keys[i])
		if cmp == 0 {
			continue
		}
		if f.desc {
			return -cmp
		}
		return cmp
	}
	switch {
	case a.seq < b.seq:
		return -1
	case a.seq > b.seq:
		return 1
	}
	return 0
}

// orderedHeap 为大根堆，堆顶是当前最差的一行，便于保留 top-K。
type orderedHeap struct {
	items  []orderedRow
	fields []sortField
}

func (h *orderedHeap) Len() int { return len(h.items) }
func (h *orderedHeap) Less(i, j int) bool {
	return compareOrdered(h.items[i], h.items[j], h.fields) > 0
}
func (h *orderedHeap) Swap(i, j int) { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *orderedHeap) Push(x interface{}) {
	h.items = append(h.items, x.(orderedRow))
}
func (h *orderedHeap) Pop() interface{} {
	last := len(h.items) - 1
	x := h.items[last]
	h.items = h.items[:last]
	return x
}

// selectRows 先排序再分页：命中 LIMIT/OFFSET 时只用 top-K 堆保留所需行，
// 避免为全部结果构造投影副本或做全量排序。
func selectRows(matched []*Row, order []sortField, offset, limit int) []*Row {
	if offset < 0 {
		offset = 0
	}
	if offset >= len(matched) {
		return nil
	}
	take := len(matched) - offset
	if limit > 0 && limit < take {
		take = limit
	}
	if len(order) == 0 {
		return matched[offset : offset+take]
	}

	snapshots := make([]orderedRow, len(matched))
	keyBuf := make([]cmpValue, len(matched)*len(order))
	for i, row := range matched {
		row.mu.RLock()
		keys := keyBuf[i*len(order) : (i+1)*len(order)]
		for j, f := range order {
			keys[j] = normalizeValue(row.valueAt(f.index), f.colType)
		}
		row.mu.RUnlock()
		snapshots[i] = orderedRow{item: row, keys: keys, seq: i}
	}

	keep := offset + take
	// 需要保留的行过半时，全排序比维护堆更划算。
	if keep*2 >= len(snapshots) {
		sort.SliceStable(snapshots, func(i, j int) bool {
			return compareOrdered(snapshots[i], snapshots[j], order) < 0
		})
		return itemsOf(snapshots[offset : offset+take])
	}

	h := &orderedHeap{items: make([]orderedRow, 0, keep), fields: order}
	for i := range snapshots {
		if i < keep {
			heap.Push(h, snapshots[i])
			continue
		}
		if compareOrdered(snapshots[i], h.items[0], order) < 0 {
			h.items[0] = snapshots[i]
			heap.Fix(h, 0)
		}
	}
	best := make([]orderedRow, 0, keep)
	for h.Len() > 0 {
		best = append(best, heap.Pop(h).(orderedRow)) // 弹出顺序为最差优先
	}
	for i, j := 0, len(best)-1; i < j; i, j = i+1, j-1 {
		best[i], best[j] = best[j], best[i]
	}
	return itemsOf(best[offset : offset+take])
}

func itemsOf(rows []orderedRow) []*Row {
	out := make([]*Row, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.item)
	}
	return out
}

func reflectKind(v interface{}) reflect.Kind {
	if v == nil {
		return reflect.Invalid
	}
	return reflect.ValueOf(v).Kind()
}
