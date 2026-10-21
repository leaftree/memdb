package memdb

import "errors"

// 内存数据库引擎的哨兵错误，调用方应使用 errors.Is 判断
var (
	// ErrTableNotFound 表不存在
	ErrTableNotFound = errors.New("memdb: table not found")
	// ErrTableExists 表已存在
	ErrTableExists = errors.New("memdb: table already exists")
	// ErrColumnNotFound 列不存在
	ErrColumnNotFound = errors.New("memdb: column not found")
	// ErrNoPrimaryKey 表未定义主键
	ErrNoPrimaryKey = errors.New("memdb: primary key not defined")
	// ErrDuplicateKey 主键或唯一键冲突
	ErrDuplicateKey = errors.New("memdb: duplicate key")
	// ErrRecordNotFound 记录不存在
	ErrRecordNotFound = errors.New("memdb: record not found")
	// ErrInvalidModel 模型不是结构体或结构体指针
	ErrInvalidModel = errors.New("memdb: model must be a struct or pointer to struct")
	// ErrUnsupportedField 字段类型不受支持
	ErrUnsupportedField = errors.New("memdb: unsupported field type")
	// ErrInvalidCondition 查询或更新条件非法
	ErrInvalidCondition = errors.New("memdb: invalid condition")
	// ErrReadOnly 字段不可写
	ErrReadOnly = errors.New("memdb: field is read only")
)
