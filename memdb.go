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
	mu   sync.RWMutex
	data map[string]interface{}
}

// Data 返回行的浅拷贝
func (r *Row) Data() map[string]interface{} {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return copyRow(r.data)
}

// Table 内存表，包含主键索引与唯一键索引
type Table struct {
	name   string
	schema *Schema
	mu     sync.RWMutex               // 保护表结构
	rows   []*Row                     // 全部行，按写入顺序
	pk     map[string]*Row            // 主键 -> 行
	unique map[string]map[string]*Row // 唯一键签名 -> 键 -> 行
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
	return &Table{
		name:   schema.Name,
		schema: schema,
		rows:   make([]*Row, 0),
		pk:     make(map[string]*Row),
		unique: make(map[string]map[string]*Row),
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

	parsed, err := parseConditions(table.schema, conds)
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
	for _, item := range matched {
		row := item.row
		row.mu.Lock()
		// 加锁后重新校验，避免并发修改导致误更新
		if !matchRow(row.data, parsed) {
			row.mu.Unlock()
			continue
		}
		for col, val := range updates {
			row.data[col] = val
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
		if item.key, err = keyOf(item.row.data, keys); err != nil {
			return 0, err
		}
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
			mergeRow(existing, item, skipColumns(keys, table.schema))
			affected++
			continue
		}

		table.mu.Lock()
		// 二次检查，避免并发插入同一唯一键
		if existing, ok = lookup(table, item.key, keys); ok {
			table.mu.Unlock()
			mergeRow(existing, item, skipColumns(keys, table.schema))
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
func mergeRow(dst *Row, src *indexedRow, skip map[string]struct{}) {
	dst.mu.Lock()
	defer dst.mu.Unlock()
	for col, val := range src.row.data {
		if _, ignored := skip[col]; ignored {
			continue
		}
		dst.data[col] = val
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
	parsed, err := parseConditions(table.schema, conds)
	if err != nil {
		return 0, err
	}

	matched := table.match(parsed)
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].pkKey < matched[j].pkKey })

	var deleted int64
	for _, item := range matched {
		table.mu.Lock()
		if row, ok := table.pk[item.pkKey]; ok && table.remove(item.pkKey, row) {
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
	conds, err := parseConditions(table.schema, spec.Conditions)
	if err != nil {
		return nil, err
	}
	if err := checkFields(table.schema, spec.Fields); err != nil {
		return nil, err
	}

	matched := table.match(conds)
	rows := make([]map[string]interface{}, 0, len(matched))
	for _, item := range matched {
		item.row.mu.RLock()
		rows = append(rows, project(item.row.data, spec.Fields))
		item.row.mu.RUnlock()
	}
	if err := sortRows(rows, spec.Order); err != nil {
		return nil, err
	}
	return paginate(rows, spec.Offset, spec.Limit), nil
}

// Count 统计满足条件的行数
func (db *DB) Count(tableName string, conds []Condition) (int64, error) {
	table, err := db.Table(tableName)
	if err != nil {
		return 0, err
	}
	parsed, err := parseConditions(table.schema, conds)
	if err != nil {
		return 0, err
	}
	return int64(len(table.match(parsed))), nil
}

// Exists 判断是否存在满足条件的行
func (db *DB) Exists(tableName string, conds []Condition) (bool, error) {
	table, err := db.Table(tableName)
	if err != nil {
		return false, err
	}
	parsed, err := parseConditions(table.schema, conds)
	if err != nil {
		return false, err
	}
	return len(table.match(parsed)) > 0, nil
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
	for _, col := range t.schema.Columns {
		if !col.Writable {
			continue
		}
		if val, ok := data[col.Name]; ok {
			row[col.Name] = val
			continue
		}
		if col.Default != nil {
			row[col.Name] = parseDefault(col, col.Default)
			continue
		}
		row[col.Name] = col.Zero()
	}
	if err := validateTypes(t.schema, row); err != nil {
		return nil, err
	}
	pk, err := compositeKey(row, t.schema.PrimaryKey())
	if err != nil {
		return nil, err
	}
	return &indexedRow{row: &Row{data: row}, pkKey: pk}, nil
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
		value, err := compositeKey(item.row.data, key)
		if err != nil {
			return err
		}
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
		value, err := compositeKey(item.row.data, key)
		if err != nil {
			continue
		}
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
		value, err := compositeKey(row.data, key)
		if err != nil {
			continue
		}
		if index, ok := t.unique[uniqueKeySignature(key)]; ok {
			if current, exists := index[value]; exists && current == row {
				delete(index, value)
			}
		}
	}
	row.mu.RUnlock()
	return true
}

func (t *Table) match(conds []Condition) []*indexedRow {
	t.mu.RLock()
	defer t.mu.RUnlock()

	candidates := make([]*indexedRow, 0, len(t.rows))
	// 存在等值条件时先走主键或唯一索引缩小扫描范围
	if index, values, ok := t.indexLookup(conds); ok {
		for _, value := range values {
			if row, exists := index[value]; exists {
				candidates = append(candidates, newIndexedRow(t, row))
			}
		}
	} else {
		for _, row := range t.rows {
			candidates = append(candidates, newIndexedRow(t, row))
		}
	}
	if len(conds) == 0 {
		return candidates
	}
	return filterRows(candidates, conds)
}

// newIndexedRow 绑定行与其主键，主键用于排序与删除定位
func newIndexedRow(t *Table, row *Row) *indexedRow {
	row.mu.RLock()
	pkKey, _ := compositeKey(row.data, t.schema.PrimaryKey())
	row.mu.RUnlock()
	return &indexedRow{row: row, pkKey: pkKey}
}

// indexLookup 尝试用主键或唯一索引做等值定位
func (t *Table) indexLookup(conds []Condition) (map[string]*Row, []string, bool) {
	keys := append([][]string{t.schema.PrimaryKey()}, t.schema.UniqueKeys()...)
	for _, key := range keys {
		values := make([]string, 0, len(key))
		matched := true
		for _, col := range key {
			value, ok := eqValueOf(conds, col)
			if !ok {
				matched = false
				break
			}
			values = append(values, value)
		}
		if !matched {
			continue
		}
		if isPrimaryKey(key, t.schema) {
			return t.pk, values, true
		}
		if index, ok := t.unique[uniqueKeySignature(key)]; ok {
			return index, values, true
		}
	}
	return nil, nil, false
}

func filterRows(candidates []*indexedRow, conds []Condition) []*indexedRow {
	out := make([]*indexedRow, 0, len(candidates))
	for _, item := range candidates {
		item.row.mu.RLock()
		ok := matchRow(item.row.data, conds)
		item.row.mu.RUnlock()
		if ok {
			out = append(out, item)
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

func keyOf(data map[string]interface{}, cols []string) (string, error) {
	return compositeKey(data, cols)
}

func compositeKey(data map[string]interface{}, cols []string) (string, error) {
	if len(cols) == 0 {
		return "", fmt.Errorf("%w: empty key", ErrNoPrimaryKey)
	}
	parts := make([]string, len(cols))
	for i, col := range cols {
		parts[i] = encodeKeyValue(data[col])
	}
	return strings.Join(parts, "|"), nil
}

func encodeKeyValue(v interface{}) string {
	switch n := v.(type) {
	case nil:
		return "\x00nil"
	case time.Time:
		return strconv.FormatInt(n.UnixNano(), 10)
	case []byte:
		return string(n)
	case string:
		return n
	}
	return fmt.Sprintf("%v", v)
}

func eqValueOf(conds []Condition, col string) (string, bool) {
	for _, cond := range conds {
		if cond.Field == col && cond.Op == OpEq {
			return encodeKeyValue(cond.Value), true
		}
	}
	return "", false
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

func parseConditions(schema *Schema, conds []Condition) ([]Condition, error) {
	out := make([]Condition, 0, len(conds))
	for _, cond := range conds {
		if !schema.HasColumn(cond.Field) {
			return nil, fmt.Errorf("%w: %s.%s", ErrColumnNotFound, schema.Name, cond.Field)
		}
		if cond.Op == "" {
			cond.Op = OpEq
		}
		if !cond.Op.valid() {
			return nil, fmt.Errorf("%w: %s %s", ErrInvalidCondition, cond.Op, cond.Field)
		}
		out = append(out, cond)
	}
	return out, nil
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

func paginate(rows []map[string]interface{}, offset, limit int) []map[string]interface{} {
	if offset > 0 {
		if offset >= len(rows) {
			return nil
		}
		rows = rows[offset:]
	}
	if limit > 0 && limit < len(rows) {
		rows = rows[:limit]
	}
	return rows
}
