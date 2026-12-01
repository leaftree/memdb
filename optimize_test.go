package memdb

import (
	"fmt"
	"testing"
	"time"
)

func TestEncodeKeyValueFastPaths(t *testing.T) {
	cases := []struct {
		value interface{}
		want  string
	}{
		{nil, "\x00nil"},
		{"abc", "abc"},
		{[]byte("abc"), "abc"},
		{int(7), "7"},
		{int8(-8), "-8"},
		{int16(16), "16"},
		{int32(-32), "-32"},
		{int64(64), "64"},
		{uint(1), "1"},
		{uint8(8), "8"},
		{uint16(16), "16"},
		{uint32(32), "32"},
		{uint64(64), "64"},
		{float32(1.5), "1.5"},
		{float64(2.25), "2.25"},
		{true, "true"},
		{false, "false"},
	}
	for _, c := range cases {
		if got := encodeKeyValue(c.value); got != c.want {
			t.Errorf("encodeKeyValue(%T %v) = %q, want %q", c.value, c.value, got, c.want)
		}
	}
}

func TestCompiledConditionsNormalizeValues(t *testing.T) {
	db := newTestDB(t)
	schema := mustSchema(t)
	now := time.Now()
	row, err := RowOf(schema, &memUser{
		ID: 7, Name: "seed", Age: int32(3), Score: 1.25, Active: true, CreatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Insert("mem_users", row); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		conds []Condition
		want  int64
	}{
		{"不同整型宽度", []Condition{Eq("id", int32(7))}, 1},
		{"字符串数值转整型", []Condition{Eq("age", "3")}, 1},
		{"浮点条件", []Condition{Gt("score", float32(1.0))}, 1},
		{"布尔条件", []Condition{Eq("active", true)}, 1},
		{"数值布尔条件", []Condition{Eq("active", uint8(1))}, 1},
		{"In 预转换", []Condition{In("id", 6, 7, 8)}, 1},
		{"Nin 预转换", []Condition{Nin("id", "6", "8")}, 1},
		{"Between 预转换", []Condition{Between("age", "2", 4)}, 1},
		{"可空列为 nil", []Condition{Eq("closed_at", nil)}, 1},
		{"时间列用 Unix 秒", []Condition{Ge("created_at", now.Unix())}, 1},
		{"时间列用 int32 Unix 秒", []Condition{Lt("created_at", int32(now.Unix()+1))}, 1},
		{"不匹配", []Condition{Eq("age", 4)}, 0},
	}
	for _, c := range cases {
		got, err := db.Count("mem_users", c.conds)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s count = %d, want %d", c.name, got, c.want)
		}
		exists, err := db.Exists("mem_users", c.conds)
		if err != nil || exists != (c.want > 0) {
			t.Errorf("%s exists = %v, %v; want %v", c.name, exists, err, c.want > 0)
		}
	}
}

func TestIndexLookupWithConvertedValue(t *testing.T) {
	db := newTestDB(t, WithUniqueKey("name"))
	row, err := RowOf(mustSchema(t), &memUser{ID: 1, Name: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Insert("mem_users", row); err != nil {
		t.Fatal(err)
	}
	// 条件值先按列类型归一化，再编码成唯一键；[]byte 与 string 应命中同一索引项。
	got, err := db.Query("mem_users", Spec{Conditions: []Condition{Eq("name", []byte("alice"))}})
	if err != nil || len(got) != 1 {
		t.Fatalf("query by unique key = %v, %v; want 1 row", got, err)
	}
}

func TestQueryOrderTopKAndProjection(t *testing.T) {
	db := newTestDB(t)
	schema := mustSchema(t)
	for i := int64(1); i <= 50; i++ {
		row, err := RowOf(schema, &memUser{ID: i, Name: fmt.Sprintf("u%02d", i), Age: int32(i % 5)})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Insert("mem_users", row); err != nil {
			t.Fatal(err)
		}
	}

	// LIMIT 很小：走 top-K 堆，等值按原始行序稳定排序。
	rows, err := db.Query("mem_users", Spec{
		Order:  []string{"age desc", "id asc"},
		Limit:  3,
		Fields: []string{"id", "name"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("top-k rows = %d, want 3", len(rows))
	}
	for i, want := range []int64{4, 9, 14} {
		if !equalValue(rows[i]["id"], want) {
			t.Errorf("top-k row %d id = %v, want %d", i, rows[i]["id"], want)
		}
		if len(rows[i]) != 2 {
			t.Errorf("projection has %d columns, want 2: %v", len(rows[i]), rows[i])
		}
	}

	// OFFSET 靠后：保留行数过半，走全排序路径。
	rows, err = db.Query("mem_users", Spec{Order: []string{"id asc"}, Offset: 45, Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("paged rows = %d, want 3", len(rows))
	}
	for i, want := range []int64{46, 47, 48} {
		if !equalValue(rows[i]["id"], want) {
			t.Errorf("paged row %d id = %v, want %d", i, rows[i]["id"], want)
		}
	}
}

func TestIndexKeyEncodingCompatibility(t *testing.T) {
	type timeKey struct {
		At time.Time `gorm:"column:at;primaryKey"`
	}
	db := New()
	table, err := db.AutoMigrate(&timeKey{})
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Unix(1700000000, 0)
	if err := db.Insert(table.Name(), map[string]interface{}{"at": ts}); err != nil {
		t.Fatal(err)
	}
	// 兼容旧行为：时间列也允许直接存 Unix 秒，索引键沿用原始值的编码。
	if err := db.Insert(table.Name(), map[string]interface{}{"at": int64(1700000100)}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []Condition{Eq("at", ts), Eq("at", int64(1700000100))} {
		got, err := db.Query(table.Name(), Spec{Conditions: []Condition{c}})
		if err != nil || len(got) != 1 {
			t.Errorf("query %v = %v rows, %v; want 1", c.Value, len(got), err)
		}
	}
}

func TestCachedPrimaryKeyStableAfterUpdate(t *testing.T) {
	db := newTestDB(t)
	row, err := RowOf(mustSchema(t), &memUser{ID: 5, Name: "before", Age: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Insert("mem_users", row); err != nil {
		t.Fatal(err)
	}
	table, err := db.Table("mem_users")
	if err != nil {
		t.Fatal(err)
	}
	pk := table.rows[0].pkKey

	if _, err := db.Update("mem_users", map[string]interface{}{"id": int64(5)},
		map[string]interface{}{"name": "after", "age": int64(2)}); err != nil {
		t.Fatal(err)
	}
	if table.rows[0].pkKey != pk {
		t.Errorf("pkKey changed after update: %q -> %q", pk, table.rows[0].pkKey)
	}
	got, err := db.Query("mem_users", Spec{Conditions: []Condition{Eq("id", int64(5))}})
	if err != nil || len(got) != 1 || got[0]["name"] != "after" {
		t.Fatalf("query after update = %v, %v", got, err)
	}
	if deleted, err := db.Delete("mem_users", map[string]interface{}{"id": int64(5)}); err != nil || deleted != 1 {
		t.Fatalf("delete after update = %d, %v; want 1", deleted, err)
	}
}
