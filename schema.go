package memdb

import (
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"
	"unicode"
)

// ColumnType 列类型，决定值的比较与零值语义
type ColumnType string

const (
	ColumnInt    ColumnType = "int"
	ColumnFloat  ColumnType = "float"
	ColumnString ColumnType = "string"
	ColumnBool   ColumnType = "bool"
	ColumnTime   ColumnType = "time"
	ColumnBytes  ColumnType = "bytes"
)

// Column 定义表的一列
type Column struct {
	Name          string      // 列名
	Type          ColumnType  // 列类型
	PrimaryKey    bool        // 是否属于主键
	AutoIncrement bool        // 是否自增（内存实现不参与，仅记录元信息）
	Nullable      bool        // 是否可空，指针类型与非空约束反之
	Default       interface{} // 默认值
	Writable      bool        // 是否可写，gorm 的只读标记 -> 会置为 false
}

// Zero 返回列类型的零值
func (c Column) Zero() interface{} {
	switch c.Type {
	case ColumnInt:
		return int64(0)
	case ColumnFloat:
		return float64(0)
	case ColumnBool:
		return false
	case ColumnTime:
		return time.Time{}
	case ColumnBytes:
		return []byte(nil)
	}
	return ""
}

// Schema 表结构，包含列定义、主键与唯一键
type Schema struct {
	Name       string
	Columns    []Column
	primaryKey []string
	uniqueKeys [][]string
	positions  map[string]int
}

// ColumnNames 返回全部列名
func (s *Schema) ColumnNames() []string {
	names := make([]string, len(s.Columns))
	for i, c := range s.Columns {
		names[i] = c.Name
	}
	return names
}

// Column 返回指定列定义
func (s *Schema) Column(name string) (Column, bool) {
	if i, ok := s.positions[name]; ok {
		return s.Columns[i], true
	}
	return Column{}, false
}

// HasColumn 判断列是否存在
func (s *Schema) HasColumn(name string) bool {
	_, ok := s.positions[name]
	return ok
}

// PrimaryKey 返回主键列名
func (s *Schema) PrimaryKey() []string {
	return s.primaryKey
}

// UniqueKeys 返回全部唯一键（不含主键）
func (s *Schema) UniqueKeys() [][]string {
	return s.uniqueKeys
}

// validate 校验表结构合法性
func (s *Schema) validate() error {
	if len(s.positions) != len(s.Columns) {
		return fmt.Errorf("%w: duplicated column in table %s", ErrInvalidModel, s.Name)
	}
	if len(s.primaryKey) == 0 {
		return fmt.Errorf("%w: table %s", ErrNoPrimaryKey, s.Name)
	}
	for _, key := range s.uniqueKeys {
		if len(key) == 0 {
			return fmt.Errorf("%w: empty unique key in table %s", ErrInvalidModel, s.Name)
		}
		for _, name := range key {
			if !s.HasColumn(name) {
				return fmt.Errorf("%w: %s.%s", ErrColumnNotFound, s.Name, name)
			}
		}
	}
	return nil
}

// tableOption 表结构选项
type tableOption func(*Schema)

// WithUniqueKey 追加一个唯一键。内存层的 UpsertBy 依赖唯一键实现幂等写入，
// 例如 K 线以 (contract_code, timeframe, timestamp) 作为自然键。
func WithUniqueKey(columns ...string) tableOption {
	return func(s *Schema) {
		s.uniqueKeys = append(s.uniqueKeys, append([]string(nil), columns...))
	}
}

// WithTableName 覆盖表名，默认取模型的 TableName() 方法或结构体名的下划线形式
func WithTableName(name string) tableOption {
	return func(s *Schema) {
		s.Name = name
	}
}

var schemaCache sync.Map // reflect.Type -> *Schema

// SchemaOf 解析结构体对应的表结构，兼容 gorm 的 column/primaryKey/not null/default 标签。
// 解析结果按类型缓存。
func SchemaOf(model interface{}, opts ...tableOption) (*Schema, error) {
	typ, err := structType(model)
	if err != nil {
		return nil, err
	}

	base, ok := schemaCache.Load(typ)
	if !ok {
		parsed, err := parseSchema(typ)
		if err != nil {
			return nil, err
		}
		base, _ = schemaCache.LoadOrStore(typ, parsed)
	}

	// 逐次复制，避免调用方的选项污染缓存
	origin := base.(*Schema)
	schema := &Schema{
		Name:       origin.Name,
		Columns:    append([]Column(nil), origin.Columns...),
		primaryKey: origin.primaryKey,
		positions:  make(map[string]int, len(origin.positions)),
	}
	for i, c := range schema.Columns {
		schema.positions[c.Name] = i
	}
	schema.uniqueKeys = make([][]string, 0, len(origin.uniqueKeys))
	for _, key := range origin.uniqueKeys {
		schema.uniqueKeys = append(schema.uniqueKeys, append([]string(nil), key...))
	}
	for _, opt := range opts {
		opt(schema)
	}
	if err := schema.validate(); err != nil {
		return nil, err
	}
	return schema, nil
}

// tableNamer 由 gorm.io/gen 生成的模型通过 TableName() 指定表名
type tableNamer interface{ TableName() string }

var tableNamerType = reflect.TypeOf((*tableNamer)(nil)).Elem()

// TableNameOf 返回模型对应的表名：优先使用 TableName() 方法，其次为结构体名的下划线形式
func TableNameOf(model interface{}) string {
	typ, err := structType(model)
	if err != nil {
		return ""
	}
	if reflect.PointerTo(typ).Implements(tableNamerType) {
		return reflect.New(typ).Interface().(tableNamer).TableName()
	}
	return snakeCase(typ.Name())
}

func structType(model interface{}) (reflect.Type, error) {
	if model == nil {
		return nil, ErrInvalidModel
	}
	typ := reflect.TypeOf(model)
	for typ.Kind() == reflect.Ptr {
		typ = typ.Elem()
	}
	if typ.Kind() != reflect.Struct {
		return nil, ErrInvalidModel
	}
	return typ, nil
}

func parseSchema(typ reflect.Type) (*Schema, error) {
	schema := &Schema{positions: map[string]int{}}

	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.PkgPath != "" && !field.Anonymous {
			continue // 非导出字段
		}
		tag, ok := parseGormTag(field)
		if !ok {
			continue // gorm:"-"
		}
		colType, nullable, err := columnTypeOf(field.Type)
		if err != nil {
			return nil, fmt.Errorf("%w: %s.%s (%s)", err, typ.Name(), field.Name, field.Type)
		}
		col := Column{
			Name:          tag.column,
			Type:          colType,
			PrimaryKey:    tag.primaryKey,
			AutoIncrement: tag.autoIncrement,
			Nullable:      nullable,
			Default:       tag.def,
			Writable:      tag.writable,
		}
		if _, dup := schema.positions[col.Name]; dup {
			return nil, fmt.Errorf("%w: duplicated column %s", ErrInvalidModel, col.Name)
		}
		schema.positions[col.Name] = len(schema.Columns)
		schema.Columns = append(schema.Columns, col)
		if col.PrimaryKey {
			schema.primaryKey = append(schema.primaryKey, col.Name)
		}
	}

	schema.Name = TableNameOf(reflect.New(typ).Interface())
	return schema, nil
}

type fieldTag struct {
	column        string
	primaryKey    bool
	autoIncrement bool
	writable      bool
	def           interface{}
}

// parseGormTag 解析 gorm 结构体标签，例如 `gorm:"column:contract_code;not null;default:perp"`
func parseGormTag(field reflect.StructField) (fieldTag, bool) {
	tag := fieldTag{column: field.Name, writable: true}

	raw, ok := field.Tag.Lookup("gorm")
	if !ok {
		return tag, true
	}
	for _, part := range strings.Split(raw, ";") {
		key, value, _ := strings.Cut(strings.TrimSpace(part), ":")
		switch key {
		case "-":
			return tag, false
		case "column":
			tag.column = value
		case "primaryKey", "primary_key":
			tag.primaryKey = true
		case "autoIncrement", "auto_increment":
			tag.autoIncrement = true
		case "->": // 只读字段
			tag.writable = false
		case "default":
			tag.def = value
		}
	}
	return tag, true
}

// columnTypeOf 推断列类型，指针类型视为可空
func columnTypeOf(typ reflect.Type) (ColumnType, bool, error) {
	nullable := false
	for typ.Kind() == reflect.Ptr {
		nullable = true
		typ = typ.Elem()
	}
	if typ == reflect.TypeOf(time.Time{}) {
		return ColumnTime, nullable, nil
	}
	switch typ.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return ColumnInt, nullable, nil
	case reflect.Float32, reflect.Float64:
		return ColumnFloat, nullable, nil
	case reflect.Bool:
		return ColumnBool, nullable, nil
	case reflect.String:
		return ColumnString, nullable, nil
	case reflect.Slice:
		// 字节切片以 nil 表示缺省，等价于可空
		if typ.Elem().Kind() == reflect.Uint8 {
			return ColumnBytes, true, nil
		}
	}
	return "", nullable, fmt.Errorf("%w: %s", ErrUnsupportedField, typ)
}

// snakeCase 将驼峰命名转换为下划线命名
func snakeCase(name string) string {
	var sb strings.Builder
	runes := []rune(name)
	for i, r := range runes {
		if unicode.IsUpper(r) {
			prevLower := i > 0 && (unicode.IsLower(runes[i-1]) || unicode.IsDigit(runes[i-1]))
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if i > 0 && (prevLower || nextLower) {
				sb.WriteRune('_')
			}
			sb.WriteRune(unicode.ToLower(r))
			continue
		}
		sb.WriteRune(r)
	}
	return sb.String()
}
