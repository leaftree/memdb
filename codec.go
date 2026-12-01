package memdb

import (
	"fmt"
	"reflect"
	"strconv"
	"time"
)

var timeType = reflect.TypeOf(time.Time{})

// structValue 取出结构体值
func structValue(model interface{}) (reflect.Value, error) {
	if model == nil {
		return reflect.Value{}, ErrInvalidModel
	}
	v := reflect.ValueOf(model)
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return reflect.Value{}, ErrInvalidModel
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return reflect.Value{}, ErrInvalidModel
	}
	return v, nil
}

// ColumnNameOf 返回结构体字段对应的列名，字段被 gorm 忽略时返回 false
func ColumnNameOf(field reflect.StructField) (string, bool) {
	tag, ok := parseGormTag(field)
	if !ok {
		return "", false
	}
	return tag.column, true
}

// RowOf 将结构体完整转换为一行数据（零值字段同样保留），用于 Insert / Upsert。
// 传入 map[string]interface{} 时视为已组装好的行，仅校验列是否存在于表结构中，
// 缺失的列由 Insert 阶段按默认值或零值补齐。
func RowOf(schema *Schema, model interface{}) (map[string]interface{}, error) {
	if raw, ok := model.(map[string]interface{}); ok {
		return validateRawRow(schema, raw)
	}

	v, err := structValue(model)
	if err != nil {
		return nil, err
	}
	typ := v.Type()

	row := make(map[string]interface{}, len(schema.Columns))
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.PkgPath != "" && !field.Anonymous {
			continue
		}
		name, ok := ColumnNameOf(field)
		if !ok {
			continue
		}
		col, ok := schema.Column(name)
		if !ok {
			continue
		}
		raw := v.Field(i)
		if raw.Kind() == reflect.Ptr && raw.IsNil() {
			row[col.Name] = nil
			continue
		}
		row[col.Name] = raw.Interface()
	}
	return row, nil
}

func validateRawRow(schema *Schema, raw map[string]interface{}) (map[string]interface{}, error) {
	row := make(map[string]interface{}, len(raw))
	for col, val := range raw {
		if !schema.HasColumn(col) {
			return nil, fmt.Errorf("%w: %s.%s", ErrColumnNotFound, schema.Name, col)
		}
		row[col] = val
	}
	return row, nil
}

// ChangesOf 将结构体转换为增量数据，仅保留非零值字段，用于部分更新
func ChangesOf(schema *Schema, model interface{}) (map[string]interface{}, error) {
	v, err := structValue(model)
	if err != nil {
		return nil, err
	}
	typ := v.Type()

	changes := make(map[string]interface{})
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.PkgPath != "" && !field.Anonymous {
			continue
		}
		name, ok := ColumnNameOf(field)
		if !ok {
			continue
		}
		col, ok := schema.Column(name)
		if !ok || col.PrimaryKey {
			continue
		}
		raw := v.Field(i)
		if raw.Kind() == reflect.Ptr && raw.IsNil() {
			continue
		}
		if raw.IsZero() {
			continue
		}
		changes[col.Name] = raw.Interface()
	}
	return changes, nil
}

// Scan 将一行数据填充到 dest 指向的结构体
func Scan(schema *Schema, row map[string]interface{}, dest interface{}) error {
	v := reflect.ValueOf(dest)
	if v.Kind() != reflect.Ptr || v.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("%w: dest must be pointer to struct", ErrInvalidModel)
	}
	v = v.Elem()
	typ := v.Type()

	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.PkgPath != "" && !field.Anonymous {
			continue
		}
		name, ok := ColumnNameOf(field)
		if !ok {
			continue
		}
		raw, ok := row[name]
		if !ok || raw == nil {
			continue
		}
		target := v.Field(i)
		if !target.CanSet() {
			continue
		}
		if err := assign(target, raw); err != nil {
			return fmt.Errorf("memdb: scan column %s: %w", name, err)
		}
	}
	return nil
}

// ScanSlice 将多行数据填充到切片指针
func ScanSlice(schema *Schema, rows []map[string]interface{}, dest interface{}) error {
	slice := reflect.ValueOf(dest)
	if slice.Kind() != reflect.Ptr || slice.Elem().Kind() != reflect.Slice {
		return fmt.Errorf("%w: dest must be pointer to slice", ErrInvalidModel)
	}
	elemType := slice.Elem().Type()
	out := reflect.MakeSlice(elemType, 0, len(rows))
	for i := range rows {
		item := reflect.New(elemType)
		if err := Scan(schema, rows[i], item.Interface()); err != nil {
			return err
		}
		out = reflect.Append(out, item.Elem())
	}
	slice.Elem().Set(out)
	return nil
}

// assign 将任意来源的值写入目标字段
func assign(target reflect.Value, src interface{}) error {
	if src == nil {
		return nil
	}
	if target.Kind() == reflect.Ptr {
		if target.IsNil() {
			target.Set(reflect.New(target.Type().Elem()))
		}
		return assign(target.Elem(), src)
	}

	if target.Type() == timeType {
		t, err := toTime(src)
		if err != nil {
			return err
		}
		target.Set(reflect.ValueOf(t))
		return nil
	}

	sv := reflect.ValueOf(src)
	if sv.Type().AssignableTo(target.Type()) {
		target.Set(sv)
		return nil
	}
	if convertibleKinds(target.Kind(), sv.Kind()) {
		target.Set(sv.Convert(target.Type()))
		return nil
	}

	switch target.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := toInt64(src)
		if err != nil {
			return err
		}
		target.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := toInt64(src)
		if err != nil {
			return err
		}
		target.SetUint(uint64(n))
	case reflect.Float32, reflect.Float64:
		f, err := toFloat64(src)
		if err != nil {
			return err
		}
		target.SetFloat(f)
	case reflect.Bool:
		b, err := toBool(src)
		if err != nil {
			return err
		}
		target.SetBool(b)
	case reflect.String:
		s, err := toString(src)
		if err != nil {
			return err
		}
		target.SetString(s)
	case reflect.Slice:
		if target.Type().Elem().Kind() == reflect.Uint8 {
			target.SetBytes(toBytes(src))
			return nil
		}
		return fmt.Errorf("%w: cannot assign %T to %s", ErrUnsupportedField, src, target.Type())
	default:
		return fmt.Errorf("%w: cannot assign %T to %s", ErrUnsupportedField, src, target.Type())
	}
	return nil
}

// convertibleKinds 判断是否允许隐式数值转换，避免 int -> string 之类的意外行为
func convertibleKinds(target, src reflect.Kind) bool {
	return isNumericKind(target) && isNumericKind(src)
}

func isNumericKind(k reflect.Kind) bool {
	switch k {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	}
	return false
}

func toInt64(v interface{}) (int64, error) {
	switch n := v.(type) {
	case int:
		return int64(n), nil
	case int32:
		return int64(n), nil
	case int64:
		return n, nil
	case uint32:
		return int64(n), nil
	case uint64:
		return int64(n), nil
	case float64:
		return int64(n), nil
	case bool:
		if n {
			return 1, nil
		}
		return 0, nil
	case string:
		return strconv.ParseInt(n, 10, 64)
	}
	return 0, fmt.Errorf("%w: cannot convert %T to int64", ErrUnsupportedField, v)
}

func toFloat64(v interface{}) (float64, error) {
	switch n := v.(type) {
	case float32:
		return float64(n), nil
	case float64:
		return n, nil
	case int:
		return float64(n), nil
	case int32:
		return float64(n), nil
	case int64:
		return float64(n), nil
	case string:
		return strconv.ParseFloat(n, 64)
	}
	return 0, fmt.Errorf("%w: cannot convert %T to float64", ErrUnsupportedField, v)
}

func toBool(v interface{}) (bool, error) {
	switch n := v.(type) {
	case bool:
		return n, nil
	case int:
		return n != 0, nil
	case int8:
		return n != 0, nil
	case int16:
		return n != 0, nil
	case int32:
		return n != 0, nil
	case int64:
		return n != 0, nil
	case uint:
		return n != 0, nil
	case uint8:
		return n != 0, nil
	case uint16:
		return n != 0, nil
	case uint32:
		return n != 0, nil
	case uint64:
		return n != 0, nil
	case float32:
		return n != 0, nil
	case float64:
		return n != 0, nil
	case string:
		return strconv.ParseBool(n)
	}
	return false, fmt.Errorf("%w: cannot convert %T to bool", ErrUnsupportedField, v)
}

func toString(v interface{}) (string, error) {
	switch n := v.(type) {
	case string:
		return n, nil
	case []byte:
		return string(n), nil
	case time.Time:
		return n.Format(time.RFC3339Nano), nil
	}
	return "", fmt.Errorf("%w: cannot convert %T to string", ErrUnsupportedField, v)
}

func toBytes(v interface{}) []byte {
	switch n := v.(type) {
	case []byte:
		return n
	case string:
		return []byte(n)
	}
	return nil
}

func toTime(v interface{}) (time.Time, error) {
	switch n := v.(type) {
	case time.Time:
		return n, nil
	case *time.Time:
		if n == nil {
			return time.Time{}, nil
		}
		return *n, nil
	case int64:
		return time.Unix(n, 0), nil
	case int:
		return time.Unix(int64(n), 0), nil
	case int8:
		return time.Unix(int64(n), 0), nil
	case int16:
		return time.Unix(int64(n), 0), nil
	case int32:
		return time.Unix(int64(n), 0), nil
	case uint:
		return time.Unix(int64(n), 0), nil
	case uint8:
		return time.Unix(int64(n), 0), nil
	case uint16:
		return time.Unix(int64(n), 0), nil
	case uint32:
		return time.Unix(int64(n), 0), nil
	case uint64:
		return time.Unix(int64(n), 0), nil
	case string:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02"} {
			if t, err := time.Parse(layout, n); err == nil {
				return t, nil
			}
		}
	}
	return time.Time{}, fmt.Errorf("%w: cannot convert %T to time", ErrUnsupportedField, v)
}
