// Package memdb 是一个与业务无关的内存关系型存储引擎。
//
// 设计约束：
//   - 引擎不依赖 storage/dal、types 等业务包，只负责表、索引与行级别的读写，
//     业务仓储（repository）应在 storage/dao 中实现，避免引擎与 DAO 相互纠缠；
//   - 以 gorm 结构体标签作为列定义来源，可直接复用 gorm.io/gen 生成的模型；
//   - 表级读写锁 + 行级读写锁，写操作按主键排序以规避死锁；
//   - 支持主键索引与唯一键索引，UpsertBy 依赖唯一键实现幂等写入。
package memdb

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Row 表中的一行数据，自带读写锁
type Row struct {
	mu     sync.RWMutex
	data   map[string]interface{}
	values []interface{} // 按 schema.Columns 下标排列，条件匹配与排序直接按列下标取值
	pkKey  string        // 主键键，prepare 时计算一次；主键不可更新，故不可变
}

// set 同时更新 map 与按下标的快照，调用方需持有写锁。
func (r *Row) set(schema *Schema, col string, val interface{}) {
	r.data[col] = val
	if i, ok := schema.positions[col]; ok && i < len(r.values) {
		r.values[i] = val
	}
}

// valueAt 按下标读取列值，未知列返回 nil；调用方需持有读锁。
func (r *Row) valueAt(i int) interface{} {
	if i < 0 || i >= len(r.values) {
		return nil
	}
	return r.values[i]
}

// Data 返回行的浅拷贝
func (r *Row) Data() map[string]interface{} {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return copyRow(r.data)
}

// Table 内存表，包含主键索引与唯一键索引
type Table struct {
	name      string
	schema    *Schema
	mu        sync.RWMutex               // 保护表结构
	rows      []*Row                     // 全部行，按写入顺序
	pk        map[string]*Row            // 主键 -> 行
	unique    map[string]map[string]*Row // 唯一键签名 -> 键 -> 行
	indexKeys [][]string                 // 主键 + 唯一键，索引查找直接遍历
}

// Name 返回表名
func (t *Table) Name() string { return t.name }

// Schema 返回表结构
func (t *Table) Schema() *Schema { return t.schema }

// Len 返回行数
func (t *Table) Len() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.rows)
}

// DB 内存数据库实例
type DB struct {
	mu     sync.RWMutex
	tables map[string]*Table
}

// New 创建内存数据库实例
func New() *DB {
	return &DB{tables: make(map[string]*Table)}
}

// ─── 表管理 ────────────────────────────────────────────────────────────────

// CreateTable 创建表
func (db *DB) CreateTable(schema *Schema) error {
	if err := schema.validate(); err != nil {
		return err
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if _, ok := db.tables[schema.Name]; ok {
		return fmt.Errorf("%w: %s", ErrTableExists, schema.Name)
	}
	db.tables[schema.Name] = newTable(schema)
	return nil
}

// EnsureTable 表不存在时创建，已存在时返回原表
func (db *DB) EnsureTable(schema *Schema) (*Table, error) {
	if err := schema.validate(); err != nil {
		return nil, err
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if t, ok := db.tables[schema.Name]; ok {
		return t, nil
	}
	t := newTable(schema)
	db.tables[schema.Name] = t
	return t, nil
}

// AutoMigrate 依据结构体创建表，表名取 TableName() 方法或结构体名的下划线形式
func (db *DB) AutoMigrate(model interface{}, opts ...tableOption) (*Table, error) {
	schema, err := SchemaOf(model, opts...)
	if err != nil {
		return nil, err
	}
	return db.EnsureTable(schema)
}

// DropTable 删除表
func (db *DB) DropTable(name string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if _, ok := db.tables[name]; !ok {
		return fmt.Errorf("%w: %s", ErrTableNotFound, name)
	}
	delete(db.tables, name)
	return nil
}

// Table 返回表
func (db *DB) Table(name string) (*Table, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	t, ok := db.tables[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTableNotFound, name)
	}
	return t, nil
}

// Tables 返回全部表名
func (db *DB) Tables() []string {
	db.mu.RLock()
	defer db.mu.RUnlock()
	names := make([]string, 0, len(db.tables))
	for name := range db.tables {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func newTable(schema *Schema) *Table {
	indexKeys := make([][]string, 0, 1+len(schema.UniqueKeys()))
	indexKeys = append(indexKeys, schema.PrimaryKey())
	indexKeys = append(indexKeys, schema.UniqueKeys()...)
	return &Table{
		name:      schema.Name,
		schema:    schema,
		rows:      make([]*Row, 0),
		pk:        make(map[string]*Row),
		unique:    make(map[string]map[string]*Row),
		indexKeys: indexKeys,
	}
}

// ─── 写入 ──────────────────────────────────────────────────────────────────

// Insert 插入一行或多行，主键或唯一键冲突时返回 ErrDuplicateKey
func (db *DB) Insert(tableName string, rows ...map[string]interface{}) error {
	table, err := db.Table(tableName)
	if err != nil {
		return err
	}

	table.mu.Lock()
	defer table.mu.Unlock()

	for _, data := range rows {
		if err := table.insert(data); err != nil {
			return err
		}
	}
	return nil
}

func (t *Table) insert(data map[string]interface{}) error {
	item, err := t.prepare(data)
	if err != nil {
		return err
	}
	if _, exists := t.pk[item.pkKey]; exists {
		return fmt.Errorf("%w: %s %v", ErrDuplicateKey, t.name, item.pkKey)
	}
	if err := t.checkUnique(item); err != nil {
		return err
	}
	t.append(item)
	return nil
}

// Update 按等值条件更新，返回受影响行数；不允许更新主键
func (db *DB) Update(tableName string, where map[string]interface{}, updates map[string]interface{}) (int64, error) {
	conds := make([]Condition, 0, len(where))
	for field, value := range where {
		conds = append(conds, Eq(field, value))
	}
	sort.Slice(conds, func(i, j int) bool { return conds[i].Field < conds[j].Field })
	return db.UpdateWhere(tableName, conds, updates)
}

// UpdateWhere 按条件更新，返回受影响行数；不允许更新主键
func (db *DB) UpdateWhere(tableName string, conds []Condition, updates map[string]interface{}) (int64, error) {
	table, err := db.Table(tableName)
	if err != nil {
		return 0, err
	}

	parsed, err := compileConditions(table.schema, conds)
	if err != nil {
		return 0, err
	}
	if err := checkWritable(table.schema, updates); err != nil {
		return 0, err
	}
	if len(updates) == 0 {
		return 0, nil
	}

	matched := table.match(parsed)
	// 按主键排序，使并发更新以相同顺序获取行锁
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].pkKey < matched[j].pkKey })

	var affected int64
	for _, row := range matched {
		row.mu.Lock()
		// 加锁后重新校验，避免并发修改导致误更新
		if !matchCompiledRow(row.values, parsed) {
			row.mu.Unlock()
			continue
		}
		for col, val := range updates {
			row.set(table.schema, col, val)
		}
		row.mu.Unlock()
		affected++
	}
	return affected, nil
}

// Upsert 按主键写入：存在则更新其余列，不存在则插入
func (db *DB) Upsert(tableName string, rows ...map[string]interface{}) error {
	_, err := db.UpsertBy(tableName, nil, rows...)
	return err
}

// UpsertBy 按指定唯一键写入：键冲突时更新其余列，不存在时插入。
// keyCols 为空时退化为按主键写入，返回受影响的行数。
func (db *DB) UpsertBy(tableName string, keyCols []string, rows ...map[string]interface{}) (int64, error) {
	table, err := db.Table(tableName)
	if err != nil {
		return 0, err
	}

	keys, err := table.resolveKey(keyCols)
	if err != nil {
		return 0, err
	}

	// 先完成校验与键计算，再按键排序写入，保证并发下不会死锁
	items := make([]*indexedRow, 0, len(rows))
	for _, data := range rows {
		item, err := table.prepare(data)
		if err != nil {
			return 0, err
		}
		item.key = compositeKeyAt(item.row.values, table.schema, keys)
		items = append(items, item)
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].key != items[j].key {
			return items[i].key < items[j].key
		}
		return items[i].pkKey < items[j].pkKey
	})

	var affected int64
	for _, item := range items {
		table.mu.RLock()
		existing, ok := lookup(table, item.key, keys)
		table.mu.RUnlock()

		if ok {
			mergeRow(table.schema, existing, item, skipColumns(keys, table.schema))
			affected++
			continue
		}

		table.mu.Lock()
		// 二次检查，避免并发插入同一唯一键
		if existing, ok = lookup(table, item.key, keys); ok {
			table.mu.Unlock()
			mergeRow(table.schema, existing, item, skipColumns(keys, table.schema))
			affected++
			continue
		}
		if err := table.checkUnique(item); err != nil {
			table.mu.Unlock()
			return affected, err
		}
		table.append(item)
		table.mu.Unlock()
		affected++
	}
	return affected, nil
}

// lookup 在已持有表锁的前提下按唯一键查找行
func lookup(t *Table, key string, keys []string) (*Row, bool) {
	if isPrimaryKey(keys, t.schema) {
		row, ok := t.pk[key]
		return row, ok
	}
	index, ok := t.unique[uniqueKeySignature(keys)]
	if !ok {
		return nil, false
	}
	row, ok := index[key]
	return row, ok
}

// mergeRow 覆盖非键列，键列与主键保持原值：主键在行创建时确定，
// 按业务唯一键写入不应改写行标识。
func mergeRow(schema *Schema, dst *Row, src *indexedRow, skip map[string]struct{}) {
	dst.mu.Lock()
	defer dst.mu.Unlock()
	for col, val := range src.row.data {
		if _, ignored := skip[col]; ignored {
			continue
		}
		dst.set(schema, col, val)
	}
}

// skipColumns 返回唯一键与主键的并集
func skipColumns(keys []string, schema *Schema) map[string]struct{} {
	skip := make(map[string]struct{}, len(keys)+len(schema.Columns))
	for _, col := range keys {
		skip[col] = struct{}{}
	}
	for _, col := range schema.PrimaryKey() {
		skip[col] = struct{}{}
	}
	return skip
}

// Delete 按等值条件删除，返回删除行数
func (db *DB) Delete(tableName string, where map[string]interface{}) (int64, error) {
	conds := make([]Condition, 0, len(where))
	for field, value := range where {
		conds = append(conds, Eq(field, value))
	}
	sort.Slice(conds, func(i, j int) bool { return conds[i].Field < conds[j].Field })
	return db.DeleteWhere(tableName, conds)
}

// DeleteWhere 按条件删除，返回删除行数
func (db *DB) DeleteWhere(tableName string, conds []Condition) (int64, error) {
	table, err := db.Table(tableName)
	if err != nil {
		return 0, err
	}
	parsed, err := compileConditions(table.schema, conds)
	if err != nil {
		return 0, err
	}

	matched := table.match(parsed)
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].pkKey < matched[j].pkKey })

	var deleted int64
	for _, row := range matched {
		table.mu.Lock()
		if current, ok := table.pk[row.pkKey]; ok && table.remove(row.pkKey, current) {
			deleted++
		}
		table.mu.Unlock()
	}
	return deleted, nil
}

// ─── 查询 ──────────────────────────────────────────────────────────────────

// Spec 查询条件
type Spec struct {
	Conditions []Condition
	Order      []string // 形如 "column" / "column desc"
	Limit      int
	Offset     int
	Fields     []string // 投影字段，为空表示全部列
}

// Query 按条件查询，返回行的浅拷贝
func (db *DB) Query(tableName string, spec Spec) ([]map[string]interface{}, error) {
	table, err := db.Table(tableName)
	if err != nil {
		return nil, err
	}
	conds, err := compileConditions(table.schema, spec.Conditions)
	if err != nil {
		return nil, err
	}
	if err := checkFields(table.schema, spec.Fields); err != nil {
		return nil, err
	}
	order, err := compileOrder(table.schema, spec.Order)
	if err != nil {
		return nil, err
	}

	// 先筛选、排序与分页，最后只为实际返回的行构造投影副本。
	matched := table.match(conds)
	matched = selectRows(matched, order, spec.Offset, spec.Limit)
	rows := make([]map[string]interface{}, 0, len(matched))
	for _, row := range matched {
		row.mu.RLock()
		rows = append(rows, project(row.data, spec.Fields))
		row.mu.RUnlock()
	}
	return rows, nil
}

// Count 统计满足条件的行数
func (db *DB) Count(tableName string, conds []Condition) (int64, error) {
	table, err := db.Table(tableName)
	if err != nil {
		return 0, err
	}
	parsed, err := compileConditions(table.schema, conds)
	if err != nil {
		return 0, err
	}
	return table.count(parsed), nil
}

// Exists 判断是否存在满足条件的行
func (db *DB) Exists(tableName string, conds []Condition) (bool, error) {
	table, err := db.Table(tableName)
	if err != nil {
		return false, err
	}
	parsed, err := compileConditions(table.schema, conds)
	if err != nil {
		return false, err
	}
	return table.exists(parsed), nil
}

// Truncate 清空表数据
func (db *DB) Truncate(tableName string) error {
	table, err := db.Table(tableName)
	if err != nil {
		return err
	}
	table.mu.Lock()
	defer table.mu.Unlock()
	table.rows = table.rows[:0]
	table.pk = make(map[string]*Row)
	table.unique = make(map[string]map[string]*Row)
	return nil
}

// ─── 表内部实现 ────────────────────────────────────────────────────────────

// indexedRow 行 + 主键 + 业务唯一键
type indexedRow struct {
	row   *Row
	pkKey string
	key   string
}

func (t *Table) prepare(data map[string]interface{}) (*indexedRow, error) {
	row := make(map[string]interface{}, len(t.schema.Columns))
	values := make([]interface{}, len(t.schema.Columns))
	for i, col := range t.schema.Columns {
		if !col.Writable {
			continue
		}
		var val interface{}
		if v, ok := data[col.Name]; ok {
			val = v
		} else if col.Default != nil {
			val = parseDefault(col, col.Default)
		} else {
			val = col.Zero()
		}
		row[col.Name] = val
		values[i] = val
	}
	if err := validateTypes(t.schema, row); err != nil {
		return nil, err
	}
	r := &Row{data: row, values: values}
	r.pkKey = compositeKeyAt(values, t.schema, t.schema.PrimaryKey())
	return &indexedRow{row: r, pkKey: r.pkKey}, nil
}

func (t *Table) resolveKey(keyCols []string) ([]string, error) {
	if len(keyCols) == 0 {
		return t.schema.PrimaryKey(), nil
	}
	for _, col := range keyCols {
		if !t.schema.HasColumn(col) {
			return nil, fmt.Errorf("%w: %s.%s", ErrColumnNotFound, t.name, col)
		}
	}
	for _, key := range t.schema.UniqueKeys() {
		if sameColumns(key, keyCols) {
			return key, nil
		}
	}
	return nil, fmt.Errorf("%w: %s 未声明唯一键 %v", ErrInvalidCondition, t.name, keyCols)
}

func (t *Table) checkUnique(item *indexedRow) error {
	for _, key := range t.schema.UniqueKeys() {
		value := compositeKeyAt(item.row.values, t.schema, key)
		if index, ok := t.unique[uniqueKeySignature(key)]; ok {
			if row, exists := index[value]; exists && row != item.row {
				return fmt.Errorf("%w: %s %v", ErrDuplicateKey, t.name, value)
			}
		}
	}
	return nil
}

func (t *Table) append(item *indexedRow) {
	for _, key := range t.schema.UniqueKeys() {
		value := compositeKeyAt(item.row.values, t.schema, key)
		signature := uniqueKeySignature(key)
		index, ok := t.unique[signature]
		if !ok {
			index = make(map[string]*Row)
			t.unique[signature] = index
		}
		index[value] = item.row
	}
	t.rows = append(t.rows, item.row)
	t.pk[item.pkKey] = item.row
}

func (t *Table) remove(pkKey string, row *Row) bool {
	if current, ok := t.pk[pkKey]; !ok || current != row {
		return false
	}
	for i, r := range t.rows {
		if r == row {
			t.rows = append(t.rows[:i], t.rows[i+1:]...)
			break
		}
	}
	delete(t.pk, pkKey)
	row.mu.RLock()
	for _, key := range t.schema.UniqueKeys() {
		value := compositeKeyAt(row.values, t.schema, key)
		if index, ok := t.unique[uniqueKeySignature(key)]; ok {
			if current, exists := index[value]; exists && current == row {
				delete(index, value)
			}
		}
	}
	row.mu.RUnlock()
	return true
}

func (t *Table) match(conds []compiledCond) []*Row {
	t.mu.RLock()
	defer t.mu.RUnlock()

	candidates := make([]*Row, 0, len(t.rows))
	t.candidateRows(conds, func(row *Row) bool {
		candidates = append(candidates, row)
		return true
	})
	if len(conds) == 0 || len(candidates) == 0 {
		return candidates
	}
	return filterRows(candidates, conds)
}

// count 只统计匹配行数，不构造 indexedRow 与行副本。
func (t *Table) count(conds []compiledCond) int64 {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var n int64
	t.candidateRows(conds, func(row *Row) bool {
		row.mu.RLock()
		ok := matchCompiledRow(row.values, conds)
		row.mu.RUnlock()
		if ok {
			n++
		}
		return true
	})
	return n
}

// exists 命中一行即可提前结束扫描。
func (t *Table) exists(conds []compiledCond) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	found := false
	t.candidateRows(conds, func(row *Row) bool {
		row.mu.RLock()
		found = matchCompiledRow(row.values, conds)
		row.mu.RUnlock()
		return !found
	})
	return found
}

// candidateRows 遍历可能匹配的行，命中等值索引时只遍历索引项。
// fn 返回 false 表示提前结束；调用方需持有表读锁。
func (t *Table) candidateRows(conds []compiledCond, fn func(*Row) bool) {
	if index, values, ok := t.indexLookup(conds); ok {
		for _, value := range values {
			if row, exists := index[value]; exists && !fn(row) {
				return
			}
		}
		return
	}
	for _, row := range t.rows {
		if !fn(row) {
			return
		}
	}
}

// indexLookup 尝试用主键或唯一索引做等值定位
func (t *Table) indexLookup(conds []compiledCond) (map[string]*Row, []string, bool) {
	for i, key := range t.indexKeys {
		values := make([]string, 0, len(key))
		matched := true
		for _, col := range key {
			value, ok := eqValueOfCompiled(conds, col)
			if !ok {
				matched = false
				break
			}
			values = append(values, value)
		}
		if !matched {
			continue
		}
		if i == 0 {
			return t.pk, values, true
		}
		if index, ok := t.unique[uniqueKeySignature(key)]; ok {
			return index, values, true
		}
	}
	return nil, nil, false
}

func eqValueOfCompiled(conds []compiledCond, col string) (string, bool) {
	for i := range conds {
		cond := &conds[i]
		if cond.field == col && cond.op == OpEq {
			return encodeKeyValue(cond.value.raw), true
		}
	}
	return "", false
}

func filterRows(candidates []*Row, conds []compiledCond) []*Row {
	out := make([]*Row, 0, len(candidates))
	for _, row := range candidates {
		row.mu.RLock()
		ok := matchCompiledRow(row.values, conds)
		row.mu.RUnlock()
		if ok {
			out = append(out, row)
		}
	}
	return out
}

// ─── 键与值处理 ────────────────────────────────────────────────────────────

func isPrimaryKey(key []string, schema *Schema) bool {
	return sameColumns(key, schema.PrimaryKey())
}

func sameColumns(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func uniqueKeySignature(key []string) string {
	return strings.Join(key, "|")
}

// compositeKeyAt 按列下标从行值快照拼键，避免每次都做 map[string] 查找。
func compositeKeyAt(values []interface{}, schema *Schema, cols []string) string {
	var b strings.Builder
	for i, col := range cols {
		if i > 0 {
			b.WriteByte('|')
		}
		if idx, ok := schema.positions[col]; ok && idx < len(values) {
			b.WriteString(encodeKeyValue(values[idx]))
		} else {
			b.WriteString(encodeKeyValue(nil))
		}
	}
	return b.String()
}

func encodeKeyValue(v interface{}) string {
	switch n := v.(type) {
	case nil:
		return "\x00nil"
	case time.Time:
		return strconv.FormatInt(n.UnixNano(), 10)
	case *time.Time:
		if n == nil {
			return "\x00nil"
		}
		return strconv.FormatInt(n.UnixNano(), 10)
	case []byte:
		return string(n)
	case string:
		return n
	case int:
		return strconv.FormatInt(int64(n), 10)
	case int8:
		return strconv.FormatInt(int64(n), 10)
	case int16:
		return strconv.FormatInt(int64(n), 10)
	case int32:
		return strconv.FormatInt(int64(n), 10)
	case int64:
		return strconv.FormatInt(n, 10)
	case uint:
		return strconv.FormatUint(uint64(n), 10)
	case uint8:
		return strconv.FormatUint(uint64(n), 10)
	case uint16:
		return strconv.FormatUint(uint64(n), 10)
	case uint32:
		return strconv.FormatUint(uint64(n), 10)
	case uint64:
		return strconv.FormatUint(n, 10)
	case float32:
		return strconv.FormatFloat(float64(n), 'g', -1, 32)
	case float64:
		return strconv.FormatFloat(n, 'g', -1, 64)
	case bool:
		return strconv.FormatBool(n)
	}
	return fmt.Sprintf("%v", v)
}

// parseDefault 解析列默认值。数据库侧的表达式默认值（如 CURRENT_TIMESTAMP）在内存层
// 没有对应语义，退化为类型零值。
func parseDefault(col Column, raw interface{}) interface{} {
	switch col.Type {
	case ColumnInt:
		if n, err := toInt64(raw); err == nil {
			return n
		}
		return col.Zero()
	case ColumnFloat:
		if f, err := toFloat64(raw); err == nil {
			return f
		}
		return col.Zero()
	case ColumnBool:
		if b, err := toBool(raw); err == nil {
			return b
		}
		return col.Zero()
	case ColumnTime:
		return col.Zero()
	}
	return raw
}

func validateTypes(schema *Schema, data map[string]interface{}) error {
	for name, val := range data {
		col, ok := schema.Column(name)
		if !ok {
			return fmt.Errorf("%w: %s.%s", ErrColumnNotFound, schema.Name, name)
		}
		if err := checkType(col, val); err != nil {
			return err
		}
	}
	return nil
}

func checkType(col Column, val interface{}) error {
	if val == nil {
		if !col.Nullable {
			return fmt.Errorf("%w: column %s is not nullable", ErrInvalidCondition, col.Name)
		}
		return nil
	}
	switch col.Type {
	case ColumnInt, ColumnFloat:
		if !isNumericKind(reflectKind(val)) {
			return typeError(col, val)
		}
	case ColumnBool:
		if _, ok := val.(bool); !ok {
			return typeError(col, val)
		}
	case ColumnTime:
		switch val.(type) {
		case time.Time, *time.Time, int64:
		default:
			return typeError(col, val)
		}
	case ColumnBytes:
		switch val.(type) {
		case []byte, string:
		default:
			return typeError(col, val)
		}
	case ColumnString:
		switch val.(type) {
		case string, []byte:
		default:
			return typeError(col, val)
		}
	}
	return nil
}

func typeError(col Column, val interface{}) error {
	return fmt.Errorf("memdb: value %v (%T) does not match column %s type %s", val, val, col.Name, col.Type)
}

func checkWritable(schema *Schema, updates map[string]interface{}) error {
	for col := range updates {
		column, ok := schema.Column(col)
		if !ok {
			return fmt.Errorf("%w: %s.%s", ErrColumnNotFound, schema.Name, col)
		}
		if column.PrimaryKey {
			return fmt.Errorf("%w: cannot update primary key %s", ErrInvalidCondition, col)
		}
		if !column.Writable {
			return fmt.Errorf("%w: %s", ErrReadOnly, col)
		}
	}
	return nil
}

func checkFields(schema *Schema, fields []string) error {
	for _, f := range fields {
		if !schema.HasColumn(f) {
			return fmt.Errorf("%w: %s.%s", ErrColumnNotFound, schema.Name, f)
		}
	}
	return nil
}

func project(data map[string]interface{}, fields []string) map[string]interface{} {
	if len(fields) == 0 {
		return copyRow(data)
	}
	out := make(map[string]interface{}, len(fields))
	for _, f := range fields {
		if val, ok := data[f]; ok {
			out[f] = val
		}
	}
	return out
}

func copyRow(data map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(data))
	for k, v := range data {
		out[k] = v
	}
	return out
}
