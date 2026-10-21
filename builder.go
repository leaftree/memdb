package memdb

import (
	"fmt"
)

// QueryBuilder 泛型查询构造器，提供链式调用风格。
// T 为模型结构体类型，表名默认由 TableName() 方法推导。
type QueryBuilder[T any] struct {
	db     *DB
	table  string
	conds  []Condition
	order  []string
	fields []string
	limit  int
	offset int
}

// NewQueryBuilder 以表名创建查询构造器
func NewQueryBuilder[T any](db *DB, tableName string) *QueryBuilder[T] {
	return &QueryBuilder[T]{db: db, table: tableName}
}

// ModelOf 创建查询构造器，表名由模型推导
func ModelOf[T any](db *DB, model interface{}) *QueryBuilder[T] {
	return NewQueryBuilder[T](db, TableNameOf(model))
}

// Where 追加查询条件
func (q *QueryBuilder[T]) Where(conds ...Condition) *QueryBuilder[T] {
	q.conds = append(q.conds, conds...)
	return q
}

// Order 追加排序，desc 为 true 表示降序
func (q *QueryBuilder[T]) Order(field string, desc bool) *QueryBuilder[T] {
	if desc {
		q.order = append(q.order, field+" desc")
	} else {
		q.order = append(q.order, field+" asc")
	}
	return q
}

// Limit 限制返回条数
func (q *QueryBuilder[T]) Limit(limit int) *QueryBuilder[T] {
	q.limit = limit
	return q
}

// Offset 设置偏移量
func (q *QueryBuilder[T]) Offset(offset int) *QueryBuilder[T] {
	q.offset = offset
	return q
}

// Select 指定投影字段
func (q *QueryBuilder[T]) Select(fields ...string) *QueryBuilder[T] {
	q.fields = append(q.fields, fields...)
	return q
}

func (q *QueryBuilder[T]) spec() Spec {
	return Spec{
		Conditions: q.conds,
		Order:      q.order,
		Limit:      q.limit,
		Offset:     q.offset,
		Fields:     q.fields,
	}
}

// Find 查询并转换为模型切片
func (q *QueryBuilder[T]) Find() ([]T, error) {
	rows, err := q.db.Query(q.table, q.spec())
	if err != nil {
		return nil, err
	}
	schema, err := q.schema()
	if err != nil {
		return nil, err
	}
	out := make([]T, 0, len(rows))
	for i := range rows {
		var item T
		if err := Scan(schema, rows[i], &item); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

// FindPtr 查询并转换为模型指针切片
func (q *QueryBuilder[T]) FindPtr() ([]*T, error) {
	items, err := q.Find()
	if err != nil {
		return nil, err
	}
	out := make([]*T, 0, len(items))
	for i := range items {
		item := items[i]
		out = append(out, &item)
	}
	return out, nil
}

// First 查询第一条记录，无记录时返回 ErrRecordNotFound
func (q *QueryBuilder[T]) First() (T, error) {
	q.limit = 1
	items, err := q.Find()
	if err != nil {
		var zero T
		return zero, err
	}
	if len(items) == 0 {
		var zero T
		return zero, fmt.Errorf("%w: %s", ErrRecordNotFound, q.table)
	}
	return items[0], nil
}

// Count 统计满足条件的行数
func (q *QueryBuilder[T]) Count() (int64, error) {
	return q.db.Count(q.table, q.conds)
}

// Exists 判断是否存在满足条件的行
func (q *QueryBuilder[T]) Exists() (bool, error) {
	return q.db.Exists(q.table, q.conds)
}

// Update 按当前条件更新列，返回受影响行数
func (q *QueryBuilder[T]) Update(updates map[string]interface{}) (int64, error) {
	return q.db.UpdateWhere(q.table, q.conds, updates)
}

// Delete 按当前条件删除记录，返回删除行数
func (q *QueryBuilder[T]) Delete() (int64, error) {
	return q.db.DeleteWhere(q.table, q.conds)
}

// Create 插入模型
func (q *QueryBuilder[T]) Create(model interface{}) error {
	schema, err := q.schema()
	if err != nil {
		return err
	}
	row, err := RowOf(schema, model)
	if err != nil {
		return err
	}
	return q.db.Insert(q.table, row)
}

// Save 按主键写入模型（存在则更新）
func (q *QueryBuilder[T]) Save(model interface{}) error {
	_, err := q.SaveBy(nil, model)
	return err
}

// SaveBy 按唯一键写入模型，返回受影响行数
func (q *QueryBuilder[T]) SaveBy(keyCols []string, models ...interface{}) (int64, error) {
	schema, err := q.schema()
	if err != nil {
		return 0, err
	}
	rows := make([]map[string]interface{}, 0, len(models))
	for _, model := range models {
		row, err := RowOf(schema, model)
		if err != nil {
			return 0, err
		}
		rows = append(rows, row)
	}
	return q.db.UpsertBy(q.table, keyCols, rows...)
}

func (q *QueryBuilder[T]) schema() (*Schema, error) {
	table, err := q.db.Table(q.table)
	if err != nil {
		return nil, err
	}
	return table.schema, nil
}
