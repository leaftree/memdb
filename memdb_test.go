package memdb

import (
	"errors"
	"sync"
	"testing"
	"time"
)

type memUser struct {
	ID        int64      `gorm:"column:id;primaryKey;autoIncrement:true"`
	Name      string     `gorm:"column:name;not null;default:guest"`
	Email     string     `gorm:"column:email"`
	Age       int32      `gorm:"column:age;not null;default:18"`
	Score     float64    `gorm:"column:score;not null;default:0.5"`
	Active    bool       `gorm:"column:active;not null;default:true"`
	Deleted   int32      `gorm:"column:deleted;not null;default:0"`
	Group     string     `gorm:"column:group_name;not null;default:{}"`
	CreatedAt time.Time  `gorm:"column:created_at;not null;default:CURRENT_TIMESTAMP"`
	ClosedAt  *time.Time `gorm:"column:closed_at"`
	Meta      []byte     `gorm:"column:meta"`
}

func (memUser) TableName() string { return "mem_users" }

func newTestDB(t *testing.T, opts ...tableOption) *DB {
	t.Helper()
	db := New()
	if _, err := db.AutoMigrate(&memUser{}, opts...); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	return db
}

func TestSchemaOf(t *testing.T) {
	schema, err := SchemaOf(&memUser{})
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	if schema.Name != "mem_users" {
		t.Errorf("table name = %s, want mem_users", schema.Name)
	}

	if got := schema.PrimaryKey(); len(got) != 1 || got[0] != "id" {
		t.Errorf("primary key = %v, want [id]", got)
	}

	cases := []struct {
		column   string
		typ      ColumnType
		nullable bool
	}{
		{"id", ColumnInt, false},
		{"name", ColumnString, false},
		{"age", ColumnInt, false},
		{"score", ColumnFloat, false},
		{"active", ColumnBool, false},
		{"created_at", ColumnTime, false},
		{"closed_at", ColumnTime, true},
		{"meta", ColumnBytes, true},
	}
	for _, c := range cases {
		col, ok := schema.Column(c.column)
		if !ok {
			t.Errorf("column %s not found", c.column)
			continue
		}
		if col.Type != c.typ {
			t.Errorf("column %s type = %s, want %s", c.column, col.Type, c.typ)
		}
		if col.Nullable != c.nullable {
			t.Errorf("column %s nullable = %v, want %v", c.column, col.Nullable, c.nullable)
		}
	}

	// 未提供 column 标签时回退到下划线命名
	if !schema.HasColumn("group_name") {
		t.Error("group tag should map to group_name")
	}
}

func TestSchemaOfRejectsNonStruct(t *testing.T) {
	if _, err := SchemaOf(42); !errors.Is(err, ErrInvalidModel) {
		t.Errorf("err = %v, want ErrInvalidModel", err)
	}
	if _, err := SchemaOf(map[string]interface{}{}); !errors.Is(err, ErrInvalidModel) {
		t.Errorf("err = %v, want ErrInvalidModel", err)
	}
}

func TestCreateTableConflict(t *testing.T) {
	db := newTestDB(t)
	schema, err := SchemaOf(&memUser{})
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	if err := db.CreateTable(schema); !errors.Is(err, ErrTableExists) {
		t.Errorf("err = %v, want ErrTableExists", err)
	}
	// EnsureTable 幂等
	if _, err := db.EnsureTable(schema); err != nil {
		t.Errorf("ensure table: %v", err)
	}
}

func TestInsertAndGet(t *testing.T) {
	db := newTestDB(t)
	now := time.Now()

	rows, err := RowOf(mustSchema(t), &memUser{ID: 1, Name: "alice", Age: 30, CreatedAt: now})
	if err != nil {
		t.Fatalf("row: %v", err)
	}
	if err := db.Insert("mem_users", rows); err != nil {
		t.Fatalf("insert: %v", err)
	}

	got, err := db.Query("mem_users", Spec{Conditions: []Condition{Eq("id", int64(1))}})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("rows = %d, want 1", len(got))
	}
	if got[0]["name"] != "alice" {
		t.Errorf("name = %v, want alice", got[0]["name"])
	}
	// 结构体零值原样保留，列默认值只在缺列时生效
	if !equalValue(got[0]["score"], 0.0) {
		t.Errorf("score = %v, want 0", got[0]["score"])
	}

	var user memUser
	if err := Scan(mustSchema(t), got[0], &user); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if user.Name != "alice" || user.Age != 30 {
		t.Errorf("scan result = %+v", user)
	}
	if !user.CreatedAt.Equal(now) {
		t.Errorf("created_at = %s, want %s", user.CreatedAt, now)
	}

	// 主键冲突
	if err := db.Insert("mem_users", rows); !errors.Is(err, ErrDuplicateKey) {
		t.Errorf("err = %v, want ErrDuplicateKey", err)
	}
}

// TestInsertRawRowDefaults 缺列时按结构体标签中的默认值补齐
func TestInsertRawRowDefaults(t *testing.T) {
	db := newTestDB(t)

	row, err := RowOf(mustSchema(t), map[string]interface{}{"id": int64(1), "name": "alice"})
	if err != nil {
		t.Fatalf("row: %v", err)
	}
	if err := db.Insert("mem_users", row); err != nil {
		t.Fatalf("insert: %v", err)
	}

	got, err := db.Query("mem_users", Spec{Conditions: []Condition{Eq("id", int64(1))}})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("rows = %d, want 1", len(got))
	}
	cases := map[string]interface{}{
		"age":        int64(18),
		"score":      0.5,
		"active":     true,
		"group_name": "{}",
	}
	for col, want := range cases {
		if !equalValue(got[0][col], want) {
			t.Errorf("%s = %v, want %v", col, got[0][col], want)
		}
	}
	// CURRENT_TIMESTAMP 等表达式默认值在内存层退化为零值
	if !got[0]["created_at"].(time.Time).IsZero() {
		t.Errorf("created_at = %v, want zero time", got[0]["created_at"])
	}

	if _, err := RowOf(mustSchema(t), map[string]interface{}{"nope": 1}); !errors.Is(err, ErrColumnNotFound) {
		t.Errorf("err = %v, want ErrColumnNotFound", err)
	}
}

func mustSchema(t *testing.T) *Schema {
	t.Helper()
	schema, err := SchemaOf(&memUser{})
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	return schema
}

func TestUpsertByNaturalKey(t *testing.T) {
	db := newTestDB(t, WithUniqueKey("name", "email"))

	first, err := RowOf(mustSchema(t), &memUser{ID: 1, Name: "alice", Email: "a@x.com", Age: 30})
	if err != nil {
		t.Fatalf("row: %v", err)
	}
	// 同一自然键、不同主键与不同业务值
	second, err := RowOf(mustSchema(t), &memUser{ID: 2, Name: "alice", Email: "a@x.com", Age: 31})
	if err != nil {
		t.Fatalf("row: %v", err)
	}

	affected, err := db.UpsertBy("mem_users", []string{"name", "email"}, first)
	if err != nil || affected != 1 {
		t.Fatalf("upsert affected=%d err=%v", affected, err)
	}
	affected, err = db.UpsertBy("mem_users", []string{"name", "email"}, second)
	if err != nil || affected != 1 {
		t.Fatalf("upsert affected=%d err=%v", affected, err)
	}

	table, err := db.Table("mem_users")
	if err != nil {
		t.Fatalf("table: %v", err)
	}
	if table.Len() != 1 {
		t.Fatalf("rows = %d, want 1 (自然键幂等)", table.Len())
	}

	rows, err := db.Query("mem_users", Spec{Conditions: []Condition{Eq("id", int64(1))}})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows by id 1 = %d, want 1 (主键不被自然键写入改写)", len(rows))
	}
	if rows[0]["age"] != int64(31) {
		if !equalValue(rows[0]["age"], int64(31)) {
			t.Errorf("age = %v, want 31 (非键列被覆盖)", rows[0]["age"])
		}
	}
}

func TestUniqueKeyConflict(t *testing.T) {
	db := newTestDB(t, WithUniqueKey("name"))
	schema := mustSchema(t)

	first, _ := RowOf(schema, &memUser{ID: 1, Name: "alice"})
	second, _ := RowOf(schema, &memUser{ID: 2, Name: "alice"})

	if err := db.Insert("mem_users", first); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := db.Insert("mem_users", second); !errors.Is(err, ErrDuplicateKey) {
		t.Errorf("err = %v, want ErrDuplicateKey", err)
	}
}

func TestUpdateAndDelete(t *testing.T) {
	db := newTestDB(t)
	schema := mustSchema(t)

	for i := int64(1); i <= 3; i++ {
		row, err := RowOf(schema, &memUser{ID: i, Name: "user"})
		if err != nil {
			t.Fatalf("row: %v", err)
		}
		if err := db.Insert("mem_users", row); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}

	affected, err := db.UpdateWhere("mem_users",
		[]Condition{Eq("name", "user")}, map[string]interface{}{"age": int64(40)})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if affected != 3 {
		t.Errorf("affected = %d, want 3", affected)
	}

	// 不允许更新主键
	if _, err := db.Update("mem_users", map[string]interface{}{"id": int64(1)},
		map[string]interface{}{"id": int64(9)}); err == nil {
		t.Error("updating primary key should fail")
	}

	deleted, err := db.Delete("mem_users", map[string]interface{}{"id": int64(2)})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if deleted != 1 {
		t.Errorf("deleted = %d, want 1", deleted)
	}

	count, err := db.Count("mem_users", nil)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 2 {
		t.Errorf("count = %d, want 2", count)
	}

	// 唯一键索引在删除后要同步清理
	row, _ := RowOf(schema, &memUser{ID: 4, Name: "reused"})
	if err := db.Insert("mem_users", row); err != nil {
		t.Fatalf("insert after delete: %v", err)
	}
	ok, err := db.Exists("mem_users", []Condition{Eq("id", int64(4))})
	if err != nil || !ok {
		t.Errorf("exists = %v, %v; want true", ok, err)
	}
}

func TestQueryConditions(t *testing.T) {
	db := newTestDB(t)
	schema := mustSchema(t)
	base := mustTime(t, "2006-01-02 15:04:05", "2024-03-05 09:00:00")

	rows := []map[string]interface{}{}
	for i, user := range []memUser{
		{ID: 1, Name: "alice", Age: 20, Score: 1.5, Active: true, CreatedAt: base},
		{ID: 2, Name: "bob", Age: 30, Score: 2.5, Active: false, CreatedAt: base.Add(time.Hour)},
		{ID: 3, Name: "carol", Age: 40, Score: 3.5, Active: true, CreatedAt: base.Add(2 * time.Hour)},
	} {
		row, err := RowOf(schema, &user)
		if err != nil {
			t.Fatalf("row %d: %v", i, err)
		}
		rows = append(rows, row)
	}
	if err := db.Insert("mem_users", rows...); err != nil {
		t.Fatalf("insert: %v", err)
	}

	cases := []struct {
		name  string
		conds []Condition
		want  int
	}{
		{"eq", []Condition{Eq("name", "alice")}, 1},
		{"ne", []Condition{Ne("name", "alice")}, 2},
		{"gt", []Condition{Gt("age", int64(20))}, 2},
		{"gte", []Condition{Ge("age", int64(20))}, 3},
		{"lt", []Condition{Lt("age", int64(40))}, 2},
		{"lte", []Condition{Le("age", int64(40))}, 3},
		{"in", []Condition{In("id", int64(1), int64(3))}, 2},
		{"bool", []Condition{Eq("active", true)}, 2},
		{"float", []Condition{Gt("score", 2.5)}, 1},
		{"between", []Condition{Between("age", int64(20), int64(30))}, 2},
		{"and", []Condition{Eq("active", true), Gt("age", int64(20))}, 1},
		{"none", nil, 3},
		{"miss", []Condition{Eq("name", "nobody")}, 0},
	}
	for _, c := range cases {
		got, err := db.Count("mem_users", c.conds)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got != int64(c.want) {
			t.Errorf("%s count = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestQueryTimeConditions(t *testing.T) {
	db := newTestDB(t)
	schema := mustSchema(t)
	base := mustTime(t, "2006-01-02 15:04:05", "2024-03-05 09:00:00")

	for i, offset := range []time.Duration{0, time.Hour, 2 * time.Hour} {
		row, err := RowOf(schema, &memUser{ID: int64(i + 1), CreatedAt: base.Add(offset)})
		if err != nil {
			t.Fatalf("row: %v", err)
		}
		if err := db.Insert("mem_users", row); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}

	got, err := db.Count("mem_users", []Condition{
		Between("created_at", base.Add(30*time.Minute), base.Add(90*time.Minute)),
	})
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if got != 1 {
		t.Errorf("count = %d, want 1", got)
	}

	// 以 Unix 时间戳表示的时间列同样可比
	got, err = db.Count("mem_users", []Condition{
		Ge("created_at", base.Add(time.Hour).Unix()),
	})
	if err != nil {
		t.Fatalf("count by unix: %v", err)
	}
	if got != 2 {
		t.Errorf("count by unix = %d, want 2", got)
	}
}

func TestQueryOrderAndPaging(t *testing.T) {
	db := newTestDB(t)
	schema := mustSchema(t)

	for i := int64(1); i <= 5; i++ {
		row, err := RowOf(schema, &memUser{ID: i, Name: "user", Age: int32(10 - i)})
		if err != nil {
			t.Fatalf("row: %v", err)
		}
		if err := db.Insert("mem_users", row); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}

	rows, err := db.Query("mem_users", Spec{Order: []string{"age desc"}, Limit: 2})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(rows) != 2 || !equalValue(rows[0]["age"], 9) || !equalValue(rows[1]["age"], 8) {
		t.Fatalf("desc order limit 2 = %v", rows)
	}

	rows, err = db.Query("mem_users", Spec{Order: []string{"age asc"}, Offset: 3})
	if err != nil {
		t.Fatalf("query offset: %v", err)
	}
	// 升序为 5,6,7,8,9，跳过前 3 行
	if len(rows) != 2 || !equalValue(rows[0]["age"], 8) || !equalValue(rows[1]["age"], 9) {
		t.Fatalf("asc offset 3 = %v", rows)
	}

	if _, err := db.Query("mem_users", Spec{Order: []string{"age sideway"}}); !errors.Is(err, ErrInvalidCondition) {
		t.Errorf("err = %v, want ErrInvalidCondition", err)
	}
}

func TestQueryUnknownColumn(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.Query("mem_users", Spec{Conditions: []Condition{Eq("nope", 1)}}); !errors.Is(err, ErrColumnNotFound) {
		t.Errorf("err = %v, want ErrColumnNotFound", err)
	}
	if _, err := db.Query("nope_table", Spec{}); !errors.Is(err, ErrTableNotFound) {
		t.Errorf("err = %v, want ErrTableNotFound", err)
	}
}

func TestSchemaRejectsUnsupportedField(t *testing.T) {
	_, err := SchemaOf(&struct {
		ID     int64    `gorm:"column:id;primaryKey"`
		Values []string `gorm:"column:values"`
	}{})
	if !errors.Is(err, ErrUnsupportedField) {
		t.Errorf("err = %v, want ErrUnsupportedField", err)
	}

	if _, err := SchemaOf(&struct {
		Name string `gorm:"-"`
	}{}); !errors.Is(err, ErrNoPrimaryKey) {
		t.Errorf("err = %v, want ErrNoPrimaryKey", err)
	}
}

func TestConcurrentUpsert(t *testing.T) {
	db := newTestDB(t, WithUniqueKey("name"))
	schema := mustSchema(t)

	var wg sync.WaitGroup
	const workers = 8
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			row, err := RowOf(schema, &memUser{ID: int64(i + 1), Name: "same", Age: int32(i)})
			if err != nil {
				errs <- err
				return
			}
			if _, err := db.UpsertBy("mem_users", []string{"name"}, row); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent upsert: %v", err)
	}

	table, err := db.Table("mem_users")
	if err != nil {
		t.Fatalf("table: %v", err)
	}
	if table.Len() != 1 {
		t.Errorf("rows = %d, want 1", table.Len())
	}
}

func TestConcurrentReadWrite(t *testing.T) {
	db := newTestDB(t)
	schema := mustSchema(t)

	row, err := RowOf(schema, &memUser{ID: 1, Name: "counter", Age: 0})
	if err != nil {
		t.Fatalf("row: %v", err)
	}
	if err := db.Insert("mem_users", row); err != nil {
		t.Fatalf("insert: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			if _, err := db.Update("mem_users", map[string]interface{}{"id": int64(1)},
				map[string]interface{}{"age": int64(i)}); err != nil {
				t.Errorf("update: %v", err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			if _, err := db.Query("mem_users", Spec{Conditions: []Condition{Eq("id", int64(1))}}); err != nil {
				t.Errorf("query: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}

func TestTruncate(t *testing.T) {
	db := newTestDB(t)
	schema := mustSchema(t)
	row, _ := RowOf(schema, &memUser{ID: 1, Name: "alice"})
	if err := db.Insert("mem_users", row); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := db.Truncate("mem_users"); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	count, err := db.Count("mem_users", nil)
	if err != nil || count != 0 {
		t.Errorf("count = %d, %v; want 0", count, err)
	}
	// 主键索引应一并清空，可以重新插入
	if err := db.Insert("mem_users", row); err != nil {
		t.Errorf("insert after truncate: %v", err)
	}
}

func TestQueryBuilder(t *testing.T) {
	db := newTestDB(t)
	schema := mustSchema(t)
	for i := int64(1); i <= 3; i++ {
		row, _ := RowOf(schema, &memUser{ID: i, Name: "user", Age: int32(i * 10)})
		if err := db.Insert("mem_users", row); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}

	// 每段使用独立的构造器，条件是累加的
	list, err := NewQueryBuilder[memUser](db, "mem_users").
		Where(Gt("age", int64(10))).Order("age", true).Find()
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if len(list) != 2 || list[0].Age != 30 {
		t.Fatalf("find = %+v", list)
	}

	first, err := NewQueryBuilder[memUser](db, "mem_users").Where(Eq("id", int64(2))).First()
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	if first.Age != 20 {
		t.Errorf("first = %+v", first)
	}

	if _, err := NewQueryBuilder[memUser](db, "mem_users").Where(Eq("id", int64(99))).First(); !errors.Is(err, ErrRecordNotFound) {
		t.Errorf("err = %v, want ErrRecordNotFound", err)
	}

	count, err := NewQueryBuilder[memUser](db, "mem_users").Where(Gt("age", int64(10))).Count()
	if err != nil || count != 2 {
		t.Errorf("count = %d, %v; want 2", count, err)
	}

	affected, err := NewQueryBuilder[memUser](db, "mem_users").
		Update(map[string]interface{}{"name": "renamed"})
	if err != nil || affected != 3 {
		t.Fatalf("update affected=%d err=%v", affected, err)
	}
	rows, err := db.Query("mem_users", Spec{Conditions: []Condition{Eq("name", "renamed")}})
	if err != nil || len(rows) != 3 {
		t.Errorf("renamed rows = %d, %v; want 3", len(rows), err)
	}

	deleted, err := NewQueryBuilder[memUser](db, "mem_users").Delete()
	if err != nil || deleted != 3 {
		t.Fatalf("delete deleted=%d err=%v", deleted, err)
	}
	count, err = NewQueryBuilder[memUser](db, "mem_users").Count()
	if err != nil || count != 0 {
		t.Errorf("count after delete = %d, %v; want 0", count, err)
	}

	if err := NewQueryBuilder[memUser](db, "mem_users").Create(&memUser{ID: 9, Name: "new"}); err != nil {
		t.Errorf("create: %v", err)
	}
	exists, err := NewQueryBuilder[memUser](db, "mem_users").Where(Eq("id", int64(9))).Exists()
	if err != nil || !exists {
		t.Errorf("exists = %v, %v; want true", exists, err)
	}
}

func mustTime(t *testing.T, layout, value string) time.Time {
	t.Helper()
	ts, err := time.ParseInLocation(layout, value, time.Local)
	if err != nil {
		t.Fatalf("parse %s: %v", value, err)
	}
	return ts
}
