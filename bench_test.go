package memdb

import (
	"fmt"
	"testing"
	"time"
)

// benchmarkDB 构造一张含 n 行的表，避免把写入成本计入查询基准。
func benchmarkDB(b *testing.B, n int) (*DB, *Schema) {
	b.Helper()
	db := New()
	schema, err := SchemaOf(&memUser{})
	if err != nil {
		b.Fatal(err)
	}
	if _, err := db.AutoMigrate(&memUser{}); err != nil {
		b.Fatal(err)
	}
	rows := make([]map[string]interface{}, 0, n)
	for i := int64(1); i <= int64(n); i++ {
		rows = append(rows, map[string]interface{}{
			"id":         i,
			"name":       fmt.Sprintf("user-%d", i),
			"email":      fmt.Sprintf("u%d@example.com", i),
			"age":        int32(i % 100),
			"score":      float64(i) / 10,
			"active":     i%2 == 0,
			"created_at": time.Unix(i, 0),
		})
	}
	if err := db.Insert("mem_users", rows...); err != nil {
		b.Fatal(err)
	}
	return db, schema
}

func BenchmarkQueryScan(b *testing.B) {
	db, _ := benchmarkDB(b, 2000)
	spec := Spec{
		Conditions: []Condition{Gt("age", int64(30)), Eq("active", true)},
		Order:      []string{"score desc"},
		Limit:      10,
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := db.Query("mem_users", spec); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkQueryIndexed(b *testing.B) {
	db, _ := benchmarkDB(b, 2000)
	spec := Spec{Conditions: []Condition{Eq("id", int64(1000))}}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := db.Query("mem_users", spec); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCount(b *testing.B) {
	db, _ := benchmarkDB(b, 2000)
	conds := []Condition{Gt("age", int64(30)), Eq("active", true)}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := db.Count("mem_users", conds); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExists(b *testing.B) {
	db, _ := benchmarkDB(b, 2000)
	conds := []Condition{Eq("name", "user-1999")}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := db.Exists("mem_users", conds); err != nil {
			b.Fatal(err)
		}
	}
}
