# memdb

与业务无关的内存关系型存储引擎，用 Go 编写，无第三方依赖。

`memdb` 提供表、索引与行级别的读写能力：表结构直接来自 gorm 结构体标签，因此可以无缝复用 `gorm.io/gen` 生成的模型；写入路径支持主键索引与唯一键索引，`UpsertBy` 依赖唯一键实现幂等写入。

## 特性

- **零依赖**：仅使用标准库，`go get` 后即可使用。
- **模型即表结构**：解析 `gorm` 标签（`column` / `primaryKey` / `autoIncrement` / `not null` / `default` / `->` / `-`），支持 `TableName()` 方法指定表名。
- **结构体与行互转**：`RowOf` / `ChangesOf` / `Scan` / `ScanSlice` 负责模型与 `map[string]interface{}` 之间的转换。
- **并发安全**：表级读写锁 + 行级读写锁；写操作按主键排序加锁，避免死锁。
- **索引加速**：等值条件命中主键或唯一键时走索引定位，否则全表扫描。
- **链式查询**：`QueryBuilder[T]` 提供 `Where` / `Order` / `Limit` / `Offset` / `Select` 等链式调用。
- **可测试**：引擎层只负责表与行，仓储（repository）由业务侧在 `storage/dao` 中实现，引擎与 DAO 互不纠缠。

## 安装

```bash
go get github.com/leaftree/memdb
```

## 快速开始

### 定义模型

```go
type User struct {
	ID        int64     `gorm:"column:id;primaryKey;autoIncrement:true"`
	Name      string    `gorm:"column:name;not null;default:guest"`
	Email     string    `gorm:"column:email"`
	Age       int32     `gorm:"column:age;not null;default:18"`
	CreatedAt time.Time `gorm:"column:created_at"`
	ClosedAt  *time.Time `gorm:"column:closed_at"`
}

func (User) TableName() string { return "mem_users" }
```

### 建表与写入

```go
db := memdb.New()

// 自动建表；WithUniqueKey 声明业务唯一键，UpsertBy 依赖它实现幂等写入
if _, err := db.AutoMigrate(&User{}, memdb.WithUniqueKey("email")); err != nil {
	return err
}

schema, _ := memdb.SchemaOf(&User{})
row, _ := memdb.RowOf(schema, &User{ID: 1, Name: "alice", Age: 30})

if err := db.Insert("mem_users", row); err != nil {
	return err
}

// 按业务唯一键幂等写入：存在则更新其余列，不存在则插入
affected, err := db.UpsertBy("mem_users", []string{"email"}, row)
```

> 结构体的零值会被原样保留，列默认值仅在**缺列**时生效；`CURRENT_TIMESTAMP` 这类表达式默认值在内存层没有对应语义，退化为类型零值。

### 查询

```go
rows, err := db.Query("mem_users", memdb.Spec{
	Conditions: []memdb.Condition{
		memdb.Gt("age", int64(18)),
		memdb.In("id", int64(1), int64(2)),
	},
	Order:  []string{"age desc"},
	Limit:  10,
	Offset: 0,
	Fields: []string{"id", "name"},
})
```

`Spec` 字段说明：

| 字段 | 说明 |
| --- | --- |
| `Conditions` | 条件列表，等值条件命中主键/唯一键时走索引 |
| `Order` | 排序，形如 `"column"` / `"column desc"` / `"column asc"` |
| `Limit` | 返回条数上限，`0` 表示不限制 |
| `Offset` | 跳过前 N 行 |
| `Fields` | 投影字段，为空表示返回全部列 |

### 链式查询

```go
users, err := memdb.NewQueryBuilder[User](db, "mem_users").
	Where(memdb.Gt("age", int64(18))).
	Order("age", true).
	Limit(10).
	Find()

first, err := memdb.NewQueryBuilder[User](db, "mem_users").
	Where(memdb.Eq("id", int64(1))).
	First()
```

### 更新与删除

```go
// 等值条件更新，返回受影响行数
affected, err := db.Update("mem_users",
	map[string]interface{}{"id": int64(1)},
	map[string]interface{}{"age": int64(31)})

// 条件删除，返回删除行数
deleted, err := db.Delete("mem_users", map[string]interface{}{"id": int64(1)})
```

主键不可更新；只读字段（gorm 标签中的 `->`）不可写。

## API 一览

### 表管理

| 方法 | 说明 |
| --- | --- |
| `New() *DB` | 创建内存数据库实例 |
| `CreateTable(schema *Schema) error` | 创建表，表已存在返回 `ErrTableExists` |
| `EnsureTable(schema *Schema) (*Table, error)` | 表不存在时创建，已存在时返回原表 |
| `AutoMigrate(model interface{}, opts ...tableOption) (*Table, error)` | 依据结构体建表 |
| `DropTable(name string) error` | 删除表 |
| `Table(name string) (*Table, error)` | 获取表 |
| `Tables() []string` | 全部表名（已排序） |
| `Truncate(tableName string) error` | 清空表数据 |

### 写入

| 方法 | 说明 |
| --- | --- |
| `Insert(tableName string, rows ...map[string]interface{}) error` | 插入，主键或唯一键冲突返回 `ErrDuplicateKey` |
| `Upsert(tableName string, rows ...map[string]interface{}) error` | 按主键写入，存在则更新 |
| `UpsertBy(tableName string, keyCols []string, rows ...map[string]interface{}) (int64, error)` | 按唯一键写入，`keyCols` 为空时退化为按主键写入 |
| `Update(tableName string, where, updates map[string]interface{}) (int64, error)` | 等值条件更新 |
| `UpdateWhere(tableName string, conds []Condition, updates map[string]interface{}) (int64, error)` | 条件更新 |
| `Delete(tableName string, where map[string]interface{}) (int64, error)` | 等值条件删除 |
| `DeleteWhere(tableName string, conds []Condition) (int64, error)` | 条件删除 |

### 查询

| 方法 | 说明 |
| --- | --- |
| `Query(tableName string, spec Spec) ([]map[string]interface{}, error)` | 查询，返回行的浅拷贝 |
| `Count(tableName string, conds []Condition) (int64, error)` | 统计行数 |
| `Exists(tableName string, conds []Condition) (bool, error)` | 判断是否存在 |

### 条件构造

`Eq`、`Ne`、`Gt`、`Ge`、`Lt`、`Le`、`In`、`Nin`、`Between` 构造 `Condition`，`Between` 为闭区间 `[from, to]`。

```go
memdb.Eq("name", "alice")
memdb.Ne("name", "alice")
memdb.Gt("age", int64(20))
memdb.Ge("age", int64(20))
memdb.Lt("age", int64(40))
memdb.Le("age", int64(40))
memdb.In("id", int64(1), int64(3))
memdb.Nin("id", int64(2))
memdb.Between("age", int64(20), int64(30))
```

### 结构体与行转换

| 方法 | 说明 |
| --- | --- |
| `SchemaOf(model interface{}, opts ...tableOption) (*Schema, error)` | 解析表结构，按类型缓存 |
| `TableNameOf(model interface{}) string` | 表名：`TableName()` 方法优先，其次为结构体名下划线形式 |
| `RowOf(schema *Schema, model interface{}) (map[string]interface{}, error)` | 结构体转整行数据（含零值字段） |
| `ChangesOf(schema *Schema, model interface{}) (map[string]interface{}, error)` | 结构体转增量数据（仅非零值字段），用于部分更新 |
| `Scan(schema *Schema, row map[string]interface{}, dest interface{}) error` | 行填充到结构体 |
| `ScanSlice(schema *Schema, rows []map[string]interface{}, dest interface{}) error` | 多行填充到切片 |
| `ColumnNameOf(field reflect.StructField) (string, bool)` | 字段对应的列名 |

### 表结构选项

| 选项 | 说明 |
| --- | --- |
| `WithUniqueKey(columns ...string)` | 追加业务唯一键，例如 K 线以 `(contract_code, timeframe, timestamp)` 作为自然键 |
| `WithTableName(name string)` | 覆盖表名 |

列类型由字段类型推断：整型 → `int`、浮点 → `float`、字符串 → `string`、布尔 → `bool`、`time.Time` → `time`、`[]byte` → `bytes`；指针类型视为可空。

## 错误

所有错误均为哨兵错误，使用 `errors.Is` 判断：

`ErrTableNotFound`、`ErrTableExists`、`ErrColumnNotFound`、`ErrNoPrimaryKey`、`ErrDuplicateKey`、`ErrRecordNotFound`、`ErrInvalidModel`、`ErrUnsupportedField`、`ErrInvalidCondition`、`ErrReadOnly`。

```go
if _, err := db.Query("nope", memdb.Spec{}); errors.Is(err, memdb.ErrTableNotFound) {
	// ...
}
```

## 并发与一致性

- 表结构由表级读写锁保护，行数据由行级读写锁保护。
- 更新与删除在拿到行锁后重新校验条件，避免并发修改导致的误更新。
- `UpsertBy` 先完成校验与键计算，再按唯一键排序写入，保证并发下不会死锁；插入前二次检查，避免并发插入同一唯一键。
- 查询返回的是行的浅拷贝，外部修改不会影响库内数据。

## 限制

- 纯内存实现，进程退出后数据丢失，不做持久化。
- 不支持 SQL、事务、连接池与外键约束。
- `autoIncrement` 只作为元信息记录，内存层不参与自增分配。
- 排序在内存中完成；使用 `Limit`/`Offset` 时通过 top-K 堆只保留分页所需的行，不必对全量结果排序。

## 测试

```bash
go test ./...
```
