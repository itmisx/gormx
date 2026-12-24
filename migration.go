package gormx

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/itmisx/logx"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/plugin/dbresolver"
)

// 将Migration匿名嵌套到要迁移的结构体
// 通过AfterCreate,AfterUpdate,AfterDelete几个Hook进行双写
// 为避免匿名嵌套方法失效，原model定义避免使用afterCreate,afterUpdate,afterDelete几个方法
// 如果有可以命名为其他方法名称如 afterCreateOld afterUpdateOld afterDeleteOld，并在实例化migration时，通过参数传入，migration会自动执行他们
//
// 另加一个定时任务，进行历史数据的同步，为保证数据的一致性，同步时加锁
// 迁移表完成后，重命名原表为tableName.del 重命名临时表未原始表，采用原子操作

// type migrationTest struct {
// 	ID        int    `json:"id" gorm:"column:id;type:int(8);primaryKey;autoIncrement"`
// 	Name      string `json:"name" gorm:"column:name;type:varchar(20)"`
// 	Migration `gorm:"-"`
// }

// func (migrationTest) TableName() string {
// 	return "migration_test"
// }
// migration := NewMigration(
// 	db,
// 	"migration_test",
// 	nil, nil, nil,
// 	"alter table migration_test modify column c1 varchar(10)",
// )
// migration.Start()

type Migration struct {
	DB              *gorm.DB // gorm Engine
	Database        string   // 数据库名称
	TableName       string   // 原始表名称
	AfterCreateHook func(*gorm.DB) error
	AfterUpdateHook func(*gorm.DB) error
	AfterDeleteHook func(*gorm.DB) error
	AlterSQL        string // 执行变更的sql语句
}

type migrationLog struct {
	ID                 int64  `gorm:"column:id;type:bigint;primaryKey;autoIncrement;comment:主键"`
	OldTableName       string `gorm:"column:old_table_name;type:varchar(100);comment:原表名称"`
	NewTableName       string `gorm:"column:new_table_name;type:varchar(100);comment:新表名称"`
	OldTableBackupName string `gorm:"column:old_table_backup_name;type:varchar(100);comment:旧表归档备份名称"`
	StartID            int64  `gorm:"column:start_id;type:bigint;default:0;comment:开始同步的id"`
	EndID              int64  `gorm:"column:end_id;type:bigint;comment:结束同步的id"`
	TotalRecords       int64  `gorm:"column:total_records;type:bigint;comment:总的迁移条数"`
	CompletedRecords   int64  `gorm:"column:completed_records;type:bigint;comment:已完成的迁移条数"`
	Status             int    `gorm:"column:status;type:int;default:0;comment:迁移状态 0-未开始 1-进行中 2-已完成"`
	AlterSQL           string `gorm:"column:alter_sql;type:text;comment:执行的变更语句，用于判断是否为同一变更"`
	CreatedAt          int64  `gorm:"column:created_at;type:bigint;comment:创建时间"`
}

func (migrationLog) TableName() string {
	return "gorm_migration_log"
}

type migrationStatus int

const (
	migrationStatus_not_started = 0
	migrationStatus_in_progress = 1
	migrationStatus_completed   = 2
)

// 迁移表参数
// Hook 会在每次 DML 时并发读取本 map，而 NewMigration 可能在任意时刻写入，
// 无保护的 map 并发读写会让 runtime 直接抛 "concurrent map read and map write" 并终止进程
var (
	migrationParamsMu sync.RWMutex
	migrationParams   = make(map[string]*Migration)
)

func getMigrationParam(table string) *Migration {
	migrationParamsMu.RLock()
	defer migrationParamsMu.RUnlock()
	return migrationParams[table]
}

func setMigrationParam(table string, m *Migration) {
	migrationParamsMu.Lock()
	defer migrationParamsMu.Unlock()
	migrationParams[table] = m
}

// shadowQueryTimeout 写入时查询迁移状态的超时时间，避免连接池占满时一直等待
const shadowQueryTimeout = time.Second * 3

// shadowTableForWrite 供 Hook 判断本次写入是否需要双写，返回影子表名，空串表示没有迁移在进行
//
// 每次写入都直接查主库，因此其他实例发起或完成的迁移立即可见。
// 查询失败时返回错误，使本次写入失败，不能当作“没有迁移”而只写原表。
// 必须用独立的连接查询：业务事务的快照可能早于迁移登记，在事务内会查不到
func shadowTableForWrite(tx *gorm.DB) (string, error) {
	stmt := tx.Statement
	m := getMigrationParam(stmt.Table)
	if m == nil {
		return "", nil
	}
	// 批量写入时 Hook 会被逐行回调，只在第一行查询，其余行沿用结果
	const settingKey = "gormx:shadow_table"
	kind := stmt.ReflectValue.Kind()
	if (kind == reflect.Slice || kind == reflect.Array) && stmt.CurDestIndex > 0 {
		if v, ok := stmt.Settings.Load(settingKey); ok {
			return v.(string), nil
		}
	}
	ctx, cancel := context.WithTimeout(stmt.Context, shadowQueryTimeout)
	defer cancel()
	table, err := m.queryShadowTable(ctx, migrationStatus_in_progress)
	if err != nil {
		return "", fmt.Errorf("query migration state of %s failed: %w", stmt.Table, err)
	}
	stmt.Settings.Store(settingKey, table)
	return table, nil
}

func NewMigration(
	db *gorm.DB,
	tableName string,
	afterCreateHook func(*gorm.DB) error,
	afterUpdateHook func(*gorm.DB) error,
	afterDeleteHook func(*gorm.DB) error,
	alterSQL string,
) *Migration {
	m := &Migration{
		DB:              db,
		TableName:       tableName,
		AfterCreateHook: afterCreateHook,
		AfterUpdateHook: afterUpdateHook,
		AfterDeleteHook: afterDeleteHook,
		AlterSQL:        alterSQL,
	}
	setMigrationParam(tableName, m)
	return m
}

// 注意：Migration 是以匿名字段嵌入到业务 model 的（且标记了 gorm:"-"），
// gorm 通过 model 实例调用下面几个 Hook，所以方法内的 receiver m 永远是零值，
// m.DB / m.TableName / m.AfterXxxHook 全部不可用。
// Hook 内一律通过 migrationParams[stmt.Table] 取到 NewMigration 创建的真实实例。

// redirectTableSQL 把 UPDATE / DELETE 中的原表全部换成影子表，找不到原表时返回错误
//
// 只替换表名位置上的，因为列名可能与表名相同
func redirectTableSQL(rawSQL, oldTable, newTable string) (string, error) {
	if oldTable == "" || newTable == "" {
		return "", errors.New("empty table name, can not redirect sql")
	}
	oldQuoted, newQuoted := "`"+oldTable+"`", "`"+newTable+"`"
	newSQL := strings.NewReplacer(
		"UPDATE "+oldQuoted, "UPDATE "+newQuoted,
		"FROM "+oldQuoted, "FROM "+newQuoted,
		"JOIN "+oldQuoted, "JOIN "+newQuoted,
		oldQuoted+".", newQuoted+".",
	).Replace(rawSQL)
	if newSQL == rawSQL {
		// 定位不到原表就必须放弃，否则语句会打回原表造成重复执行
		return "", fmt.Errorf("can not locate table %s in sql: %s", oldTable, rawSQL)
	}
	return newSQL, nil
}

// 双写会话
// NewDB 保证拿到一个干净的 Statement（不继承外层已构建的 SQL 与 Vars），
// 同时 ConnPool 仍是外层的连接/事务，双写与业务写入保持在同一个事务内
func doubleWriteSession(tx *gorm.DB) *gorm.DB {
	return tx.Session(&gorm.Session{NewDB: true, SkipHooks: true})
}

// 创建Hook
func (m *Migration) AfterCreate(tx *gorm.DB) error {
	stmt := tx.Statement
	_m := getMigrationParam(stmt.Table)
	newTable, err := shadowTableForWrite(tx)
	if err != nil {
		return err
	}
	if newTable != "" {
		if _, ok := tx.Statement.Settings.Load("after_create_done"); ok {
			return nil
		}
		dest := tx.Statement.Dest
		err := doubleWriteSession(tx).
			Table(newTable).
			Create(dest).Error
		tx.Statement.Settings.Store("after_create_done", 1)
		if err != nil && !isTableNotExist(err) {
			return err
		}
		if _m.AfterCreateHook != nil {
			return _m.AfterCreateHook(tx)
		}
		return nil
	}
	return nil
}

// 更新Hook
func (m *Migration) AfterUpdate(tx *gorm.DB) error {
	stmt := tx.Statement
	_m := getMigrationParam(stmt.Table)
	newTable, err := shadowTableForWrite(tx)
	if err != nil {
		return err
	}
	if newTable != "" {
		// 这里不能用 Table(newTable)，Exec 执行的是原始 SQL 文本，不会读取 Statement.Table
		sql, err := redirectTableSQL(stmt.SQL.String(), stmt.Table, newTable)
		if err != nil {
			return err
		}
		// 用 Vars 绑定参数，不要用 Dialector.Explain 插值（Explain 仅供日志使用，对二进制、时间精度有损）
		if err := doubleWriteSession(tx).Exec(sql, stmt.Vars...).Error; err != nil && !isTableNotExist(err) {
			return err
		}
		if _m.AfterUpdateHook != nil {
			return _m.AfterUpdateHook(tx)
		}
		return nil
	}
	return nil
}

// 删除Hook
func (m *Migration) AfterDelete(tx *gorm.DB) error {
	stmt := tx.Statement
	_m := getMigrationParam(stmt.Table)
	newTable, err := shadowTableForWrite(tx)
	if err != nil {
		return err
	}
	if newTable != "" {
		sql, err := redirectTableSQL(stmt.SQL.String(), stmt.Table, newTable)
		if err != nil {
			return err
		}
		if err := doubleWriteSession(tx).Exec(sql, stmt.Vars...).Error; err != nil && !isTableNotExist(err) {
			return err
		}
		if _m.AfterDeleteHook != nil {
			return _m.AfterDeleteHook(tx)
		}
		return nil
	}
	return nil
}

// 获取迁移临时表
// 必须按 old_table_name 过滤，否则任意一张表处于迁移中，
// 都会让其他表的 Hook 误判为自己在迁移，把数据双写到别人的影子表
func (m *Migration) GetMigrateTempTable(status migrationStatus) string {
	if m == nil || m.DB == nil || m.TableName == "" {
		return ""
	}
	table, _ := m.queryShadowTable(context.Background(), status)
	return table
}

// queryShadowTable 查询该表最近一次处于指定状态的迁移所用的影子表名，没有则返回空串
func (m *Migration) queryShadowTable(ctx context.Context, status migrationStatus) (string, error) {
	record, err := m.queryMigrationLog(ctx, status)
	if err != nil || record == nil {
		return "", err
	}
	return record.NewTableName, nil
}

// queryMigrationLog 查询该表最近一条处于指定状态的迁移记录，没有则返回 nil
//
// 固定查主库，避免主从延迟。迁移记录表不存在说明从未迁移过，不算错误
func (m *Migration) queryMigrationLog(ctx context.Context, status migrationStatus) (*migrationLog, error) {
	// 用 Find 而不是 Take：没有迁移是常态，Take 会每次都打一条 record not found 日志
	var records []migrationLog
	err := m.DB.WithContext(ctx).Clauses(dbresolver.Write).
		Where("old_table_name = ?", m.TableName).
		Where("status = ?", int(status)).
		Order("id desc").
		Limit(1).
		Find(&records).Error
	if err != nil && !isTableNotExist(err) {
		return nil, err
	}
	if len(records) == 0 {
		return nil, nil
	}
	return &records[0], nil
}

// MySQL 在不支持所请求的 online ddl 算法时返回的错误码
const (
	erAlterOperationNotSupported       = 1845 // ALGORITHM=INPLACE is not supported for this operation
	erAlterOperationNotSupportedReason = 1846 // ALGORITHM=INPLACE is not supported. Reason: ...
)

// erNoSuchTable 表不存在
const erNoSuchTable = 1146

// isTableNotExist 判断错误是否为“表不存在”
//
// 切换工作表时，RENAME 与随后的状态更新之间存在一个极短的窗口：
// 影子表已经改名成正式表，但迁移记录还写着进行中，
// 此时的业务写入会尝试往已经不存在的影子表名双写。
// 这个窗口内跳过双写是安全的——写入本来就已经落在切换后的正式表（即原影子表）上
func isTableNotExist(err error) bool {
	var myErr *mysqldriver.MySQLError
	return errors.As(err, &myErr) && myErr.Number == erNoSuchTable
}

// isOnlineDDLUnsupported 判断错误是否为 MySQL 明确报出的“不支持该 online ddl 算法”
//
// 只有这类错误才应该回退到复制表迁移。语法错误(1064)、列不存在(1054)、
// 权限不足、锁等待超时等都必须直接返回给调用方，
// 否则 AlterSQL 里一处笔误就会静默触发整张表的复制迁移
func isOnlineDDLUnsupported(err error) bool {
	var myErr *mysqldriver.MySQLError
	if !errors.As(err, &myErr) {
		return false
	}
	return myErr.Number == erAlterOperationNotSupported ||
		myErr.Number == erAlterOperationNotSupportedReason
}

// 迁移准备阶段的互斥锁
const (
	migrateLockPrefix = "gormx:migrate:"
	// MySQL 对用户锁名的长度限制是 64
	migrateLockNameMaxLen = 64
)

// migrateLockWait 等待其他实例释放迁移锁的最长时间，超时返回 ErrMigrationInProgress
var migrateLockWait = time.Minute

// ErrMigrationInProgress 该表有其他变更正在执行，本次变更没有执行，需等其完成后再次调用 Start
var ErrMigrationInProgress = errors.New("another migration of this table is in progress")

func (m *Migration) migrateLockName() string {
	name := migrateLockPrefix + m.TableName
	if len(name) > migrateLockNameMaxLen {
		sum := sha256.Sum256([]byte(m.TableName))
		name = migrateLockPrefix + hex.EncodeToString(sum[:])[:32]
	}
	return name
}

// withMigrateLock 在跨实例互斥的保护下执行 fn
//
// 这里不能用事务做互斥：MySQL 的 CREATE/ALTER/DROP/RENAME TABLE 都会隐式提交，
// 第一条 DDL 一执行，事务连同 SELECT ... FOR UPDATE 持有的锁就一起失效了，
// 之后的语句实际都运行在自动提交模式下。
// 改用连接级的用户锁 GET_LOCK：不受隐式提交影响，跨会话跨实例有效，
// 且进程崩溃导致连接断开时由 MySQL 自动释放。
//
// GET_LOCK / RELEASE_LOCK 必须在同一条连接上执行，所以这里从 database/sql
// 层独占一条连接专门用于加解锁——不能用 gorm 的 Connection()，
// dbresolver 只对事务(gorm.TxCommitter)放行，会把 *sql.Conn 换成连接池里的其他连接。
// 被保护的操作本身走哪条连接都可以，只要锁在此期间一直被持有。
func (m *Migration) withMigrateLock(fn func() error) error {
	sqlDB, err := m.DB.DB()
	if err != nil {
		return fmt.Errorf("get sql.DB failed: %w", err)
	}
	ctx := context.Background()
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get dedicated connection failed: %w", err)
	}
	defer conn.Close()

	lockName := m.migrateLockName()
	var locked sql.NullInt64
	err = conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, ?)", lockName, int(migrateLockWait.Seconds())).Scan(&locked)
	if err != nil {
		return fmt.Errorf("acquire migrate lock %s failed: %w", lockName, err)
	}
	if !locked.Valid || locked.Int64 != 1 {
		return fmt.Errorf("start migration of %s failed: %w", m.TableName, ErrMigrationInProgress)
	}
	defer func() {
		var released sql.NullInt64
		if err := conn.QueryRowContext(ctx, "SELECT RELEASE_LOCK(?)", lockName).Scan(&released); err != nil {
			logx.Error(ctx, "release migrate lock "+lockName+" failed", logx.Err(err))
		}
	}()
	return fn()
}

// 复制表迁移依赖整型 id 作为回填游标（回填按 id >= ? AND id <= ? 分批推进），
// 这里前置校验表结构，避免等到切换工作表的那一刻才发现不满足要求
func (m *Migration) checkIDColumn(tx *gorm.DB) error {
	var dataTypes []string
	err := tx.Table("information_schema.COLUMNS").
		Where("TABLE_SCHEMA = DATABASE()").
		Where("TABLE_NAME = ?", m.TableName).
		Where("COLUMN_NAME = ?", "id").
		Pluck("DATA_TYPE", &dataTypes).Error
	if err != nil {
		return fmt.Errorf("check id column of %s failed: %w", m.TableName, err)
	}
	if len(dataTypes) == 0 {
		return fmt.Errorf("table %s has no id column, copy migration requires an integer id", m.TableName)
	}
	switch strings.ToLower(dataTypes[0]) {
	case "tinyint", "smallint", "mediumint", "int", "integer", "bigint":
		return nil
	default:
		return fmt.Errorf("table %s id column type is %s, copy migration requires an integer id", m.TableName, dataTypes[0])
	}
}

// prepareCopyMigration 准备复制表迁移：建影子表 -> 在影子表上执行变更 -> 登记迁移记录
// 登记完成后双写即刻生效，历史数据由 Start 启动的协程回填
//
// 调用方必须先持有迁移锁（见 withMigrateLock）。这里刻意不套事务：
// 中间的 CREATE/ALTER/DROP TABLE 都会隐式提交，事务不但没有保护作用，
// 还会让人误以为失败可以回滚。DDL 无法回滚，只能在失败时显式清理影子表。
func (m *Migration) prepareCopyMigration() error {
	// 建影子表之前先校验表结构，不满足直接失败，不留任何中间产物
	if err := m.checkIDColumn(m.DB); err != nil {
		return err
	}
	// 获取原表的创建语句
	var oldResult map[string]interface{}
	if err := m.DB.Raw("SHOW CREATE TABLE " + m.TableName).Scan(&oldResult).Error; err != nil {
		return errors.New("show create table " + m.TableName + " failed")
	}
	oldTableDDL, ok := oldResult["Create Table"].(string)
	if !ok {
		return errors.New("unexpected show create table result of " + m.TableName)
	}
	// 创建新表，先复制原表结构
	newTableName := fmt.Sprintf(m.TableName+"_%d", time.Now().UnixMilli())
	copyTableDDL := strings.Replace(oldTableDDL, m.TableName, newTableName, 1)
	if err := m.DB.Exec(copyTableDDL).Error; err != nil {
		return fmt.Errorf("create new table %s failed: %w", newTableName, err)
	}
	// 此后任何一步失败都要清掉已经建好的影子表
	dropShadow := func() {
		if err := m.DB.Migrator().DropTable(newTableName); err != nil {
			logx.Error(context.Background(), "drop shadow table "+newTableName+" failed", logx.Err(err))
		}
	}
	// 新表执行alter
	alterSQL := strings.Replace(m.AlterSQL, m.TableName, newTableName, 1)
	if err := m.DB.Exec(alterSQL).Error; err != nil {
		dropShadow()
		return fmt.Errorf("new table %s alter failed: %w", newTableName, err)
	}
	// 确认新表是否真的发生结构变更，没有变更则不需要迁移
	var newResult map[string]interface{}
	if err := m.DB.Raw("SHOW CREATE TABLE " + newTableName).Scan(&newResult).Error; err != nil {
		dropShadow()
		return errors.New("show create new table " + newTableName + " failed")
	}
	newTableDDL, ok := newResult["Create Table"].(string)
	if !ok {
		dropShadow()
		return errors.New("unexpected show create table result of " + newTableName)
	}
	if strings.Replace(newTableDDL, newTableName, m.TableName, 1) == oldTableDDL {
		dropShadow()
		return errors.New("there is no need to migrate")
	}
	// 获取原表数据的总条数
	var total int64
	if err := m.DB.Table(m.TableName).Count(&total).Error; err != nil {
		dropShadow()
		return fmt.Errorf("count %s failed: %w", m.TableName, err)
	}
	// 登记迁移记录，双写从这一刻开始生效
	if err := m.DB.Create(&migrationLog{
		OldTableName:     m.TableName,
		NewTableName:     newTableName,
		Status:           migrationStatus_in_progress,
		StartID:          0,
		EndID:            endIDUndetermined,
		TotalRecords:     total,
		CompletedRecords: 0,
		AlterSQL:         m.normalizedAlterSQL(),
	}).Error; err != nil {
		dropShadow()
		return fmt.Errorf("create migration log failed: %w", err)
	}
	return nil
}

// endIDUndetermined 表示回填终点尚未确定，登记迁移时使用
const endIDUndetermined = -1

// determineEndID 确定历史数据的回填终点，即原表当前的最大 id
//
// 必须在登记迁移之后执行，并使用加锁读，这样每一行都有着落：
//   - 登记之后才检查迁移状态的写入，会双写
//   - 登记之前就检查过的写入，没有双写，但必然先执行了写入：
//     已提交的能直接读到，未提交的加锁读会等它结束
//
// 若在登记之前确定，两者之间插入的行既没有双写，也不在回填范围内，切换后就会丢失
func (m *Migration) determineEndID(tx *gorm.DB, logID int64) error {
	// 原表为空时没有记录，终点为 0
	var last []struct {
		ID int64 `gorm:"column:id"`
	}
	if err := tx.Table(m.TableName).
		Clauses(clause.Locking{Strength: "SHARE"}).
		Select("id").Order("id desc").Limit(1).
		Find(&last).Error; err != nil {
		return fmt.Errorf("get max id of %s failed: %w", m.TableName, err)
	}
	var endID int64
	if len(last) > 0 {
		endID = last[0].ID
	}
	return tx.Model(&migrationLog{}).Where("id = ?", logID).Update("end_id", endID).Error
}

// normalizedAlterSQL 去掉首尾空白与分号，用于比较两次变更是否相同
func (m *Migration) normalizedAlterSQL() string {
	return strings.TrimRight(strings.TrimSpace(m.AlterSQL), "; \t\r\n")
}

// Start 开始迁移
//
// 返回 nil 表示变更已通过 online ddl 完成，或复制表迁移已在后台进行。
// 该表有其他变更正在执行时返回 ErrMigrationInProgress，本次变更不会执行
func (m *Migration) Start() error {
	// 迁移状态表，记录迁移中间表的名称，进行状态以及进度
	m.DB.Migrator().AutoMigrate(&migrationLog{})
	if m.AlterSQL == "" {
		return errors.New("no alter sql to exec")
	}
	return m.withMigrateLock(m.startLocked)
}

// startLocked 执行变更，调用方必须先持有迁移锁
func (m *Migration) startLocked() error {
	// 已有迁移时不能再执行变更：即使能走 online ddl，也会在切换后被旧结构的影子表覆盖
	record, err := m.queryMigrationLog(context.Background(), migrationStatus_in_progress)
	if err != nil {
		return fmt.Errorf("query in-progress migration of %s failed: %w", m.TableName, err)
	}
	if record != nil {
		// 不论是不是同一个变更都要续跑，否则中断的迁移永远不会结束
		go m.backfillLoop()
		if record.AlterSQL != m.normalizedAlterSQL() {
			return fmt.Errorf("start migration of %s failed: %w", m.TableName, ErrMigrationInProgress)
		}
		return nil
	}
	// 先判断是否支持online ddl，即不阻塞DML的操作
	// 如
	// ALTER TABLE users
	// ADD COLUMN age INT,
	// DROP COLUMN old_address,
	// CHANGE COLUMN username user_name VARCHAR(100),
	// ADD INDEX idx_email (email),ALGORITHM=INPLACE, LOCK=NONE;
	// 如果不支持online ddl，mysql会报错
	alterSql := m.normalizedAlterSQL()
	alterSqlLower := strings.ToLower(alterSql)
	if strings.Contains(alterSqlLower, "partition by") {
		if strings.Contains(alterSqlLower, "add ") ||
			strings.Contains(alterSqlLower, "drop ") ||
			strings.Contains(alterSqlLower, "modify ") ||
			strings.Contains(alterSqlLower, "change ") {
			alterSql = strings.Replace(alterSql, "partition by", ",ALGORITHM=INPLACE, LOCK=NONE partition by", 1)
			alterSql = strings.Replace(alterSql, "PARTITION BY", ",ALGORITHM=INPLACE, LOCK=NONE PARTITION BY", 1)
		} else {
			alterSql = strings.Replace(alterSql, m.TableName, m.TableName+" ALGORITHM=INPLACE, LOCK=NONE", 1)
		}
	} else {
		alterSql = alterSql + ",ALGORITHM=INPLACE,LOCK=NONE;"
	}

	err = m.DB.Exec(alterSql).Error
	if err == nil {
		return nil
	}
	// 只有 MySQL 明确报出“不支持该 online ddl 算法”时才回退到复制表迁移
	if !isOnlineDDLUnsupported(err) {
		return fmt.Errorf("online ddl of %s failed: %w", m.TableName, err)
	}
	if err := m.prepareCopyMigration(); err != nil {
		return err
	}
	go m.backfillLoop()
	return nil
}

// backfillMaxFailures 回填连续失败多少次后停止。等待时间从 100ms 起逐次加倍，合计约 50 秒
const backfillMaxFailures = 10

// backfillLoop 分批回填历史数据并切换工作表，直到迁移完成
//
// 出错时等待后重试，成功一次即重新计数。连续失败达到上限后停止，
// 此时迁移仍为进行中、双写继续，再次调用 Start 即可续跑
func (m *Migration) backfillLoop() {
	failures := 0
	for {
		done, err := m.backfillBatch()
		if err != nil {
			failures++
			logx.Error(context.Background(),
				fmt.Sprintf("backfill table %s failed (%d/%d)", m.TableName, failures, backfillMaxFailures),
				logx.Err(err))
			if failures >= backfillMaxFailures {
				return
			}
			time.Sleep(time.Millisecond * 100 << (failures - 1))
			continue
		}
		if done {
			return
		}
		failures = 0
	}
}

// backfillBatch 回填一批数据，全部回填后切换工作表。
// done 表示已没有进行中的迁移
func (m *Migration) backfillBatch() (done bool, err error) {
	record, err := m.queryMigrationLog(context.Background(), migrationStatus_in_progress)
	if err != nil {
		return false, fmt.Errorf("query in-progress migration failed: %w", err)
	}
	if record == nil {
		return true, nil
	}
	// 启动迁移，事务保证数据完整性
	err = m.DB.Transaction(func(tx *gorm.DB) error {
		// 多个实例依次回填。只锁本表的这条记录，不影响其他表的迁移
		var migratitonDetail migrationLog
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", record.ID).
			Take(&migratitonDetail).Error; err != nil {
			return fmt.Errorf("lock migration log failed: %w", err)
		}
		if migratitonDetail.Status != migrationStatus_in_progress {
			// 等锁期间其他实例已经完成
			done = true
			return nil
		}
		switched, err := m.alreadySwitched(tx, &migratitonDetail)
		if err != nil {
			return err
		}
		if switched {
			// 上次切换后没来得及标记，补上即可
			done = true
			return markCompleted(tx, migratitonDetail.ID)
		}
		if migratitonDetail.EndID == endIDUndetermined {
			// 确定后立即提交、下一轮再回填，尽快释放锁
			return m.determineEndID(tx, migratitonDetail.ID)
		}
		// 获取新的200条
		// 加共享锁，避免以下时序导致影子表永久停留在旧值：
		// 回填读到旧值 -> 业务更新原表并双写影子表(此时行还没插入，影响 0 行)
		// -> 回填把刚读到的旧值插入影子表。
		// 业务事务会先持有源行的排他锁，加共享锁后这里会等它提交，读到的就是新值
		var oldRecords []map[string]interface{}
		err = tx.Table(m.TableName).
			Clauses(clause.Locking{Strength: "SHARE"}).
			Where("id >= ? AND id <= ?", migratitonDetail.StartID, migratitonDetail.EndID).
			Order("id asc").
			Limit(200).Find(&oldRecords).Error
		if err != nil {
			return fmt.Errorf("get old table records failed: %w", err)
		}
		// 本轮没有数据可回填即视为完成
		finished := len(oldRecords) == 0
		if !finished { // 迁移中
			// 批量插入新的200条数据
			tx1 := tx.Table(migratitonDetail.NewTableName).
				Clauses(clause.OnConflict{
					Columns:   []clause.Column{{Name: "id"}},
					DoUpdates: clause.Assignments(map[string]interface{}{"id": gorm.Expr("id")}),
				}).
				Create(&oldRecords)
			if tx1.Error != nil {
				return fmt.Errorf("migrate history records failed: %w", tx1.Error)
			}
			// 获取批次记录的最大id
			var maxID int64
			{
				val := reflect.ValueOf(oldRecords[len(oldRecords)-1]["id"])
				kind := val.Kind()
				if kind >= reflect.Int && kind <= reflect.Int64 {
					maxID = val.Int()
				} else if kind >= reflect.Uint && kind <= reflect.Uint64 {
					maxID = int64(val.Uint())
				}
			}
			if maxID <= migratitonDetail.StartID {
				// 游标无法继续推进，说明 [StartID, EndID] 区间内只剩已回填过的那一行
				// （典型场景是 EndID 对应的行在快照之后被删除）。
				// 此时若继续循环，每轮都会读到同一行、游标原地不动，
				// 迁移永远不会结束，只是以 100ms 为周期空转
				finished = true
			} else {
				// 更新已更新条数
				if err := tx.Model(&migrationLog{}).
					Where("id = ?", migratitonDetail.ID).
					Updates(map[string]interface{}{
						"start_id":          maxID,
						"completed_records": gorm.Expr("completed_records + ?", tx1.RowsAffected),
					}).Error; err != nil {
					return fmt.Errorf("update backfill progress failed: %w", err)
				}
			}
		}
		if finished { // 迁移完成
			// 切换前的兜底校验：原表有数据而影子表为空，
			// 说明回填从未真正执行，此时切换会让线上表瞬间变空。
			// 必须放在更新状态之前——RENAME 是 DDL，会隐式提交前面的更新，
			// 一旦走到那一步就回滚不掉了
			var srcCount, dstCount int64
			if err := tx.Table(m.TableName).Count(&srcCount).Error; err != nil {
				return fmt.Errorf("count %s failed: %w", m.TableName, err)
			}
			if err := tx.Table(migratitonDetail.NewTableName).Count(&dstCount).Error; err != nil {
				return fmt.Errorf("count %s failed: %w", migratitonDetail.NewTableName, err)
			}
			if srcCount > 0 && dstCount == 0 {
				return fmt.Errorf("refuse to switch table %s: source has %d rows but shadow table %s is empty",
					m.TableName, srcCount, migratitonDetail.NewTableName)
			}
			if srcCount != dstCount {
				// 不阻断切换：新增唯一索引等变更会合法地减少行数，
				// 但两边不一致值得记录下来供事后核对
				logx.Warn(context.Background(), fmt.Sprintf(
					"table %s row count mismatch before switch: source=%d shadow=%d",
					m.TableName, srcCount, dstCount,
				))
			}
			// 必须先切换工作表、再标记完成，顺序不能颠倒。
			//
			// RENAME 是 DDL，会先隐式提交前面的 DML，再去申请两张表的排他元数据锁，
			// 而这把锁要等所有正在写这两张表的事务提交后才能拿到。
			// 若先把状态改成已完成，那条 UPDATE 会随隐式提交立刻对外可见，
			// 于是这段等待期内的业务写入：语句仍然落在旧表（尚未改名），
			// Hook 却查到“已完成”而跳过双写 —— 这些更新只留在旧表里，
			// 旧表随即变成备份表，线上表就永久停留在旧值
			//
			// 备份表名则要先记下，它会随隐式提交一起生效，
			// 这样即使切换后崩溃，也能据此识别出已经切换，见 alreadySwitched。
			// 上次切换失败时沿用已记下的名字，避免多个实例互相覆盖
			oldTableBackupName := migratitonDetail.OldTableBackupName
			if oldTableBackupName == "" {
				oldTableBackupName = fmt.Sprintf("%s_old_%d", m.TableName, time.Now().UnixMilli())
				if err := tx.Model(&migrationLog{}).
					Where("id = ?", migratitonDetail.ID).
					Update("old_table_backup_name", oldTableBackupName).Error; err != nil {
					return fmt.Errorf("record backup table name failed: %w", err)
				}
			}
			switchSQL := fmt.Sprintf("RENAME TABLE `%s` TO `%s`, `%s` TO `%s`",
				m.TableName, oldTableBackupName,
				migratitonDetail.NewTableName, m.TableName,
			)
			if err := tx.Exec(switchSQL).Error; err != nil {
				return err
			}
			if err := markCompleted(tx, migratitonDetail.ID); err != nil {
				return err
			}
			done = true
		}
		// 休眠100ms
		time.Sleep(time.Millisecond * 100)
		return nil
	})
	return done, err
}

// alreadySwitched 判断工作表是否已经切换、只是还没标记完成
//
// RENAME 是原子的：备份表已存在而影子表已消失，即说明切换成功
func (m *Migration) alreadySwitched(tx *gorm.DB, record *migrationLog) (bool, error) {
	if record.OldTableBackupName == "" {
		// 从未尝试过切换
		return false, nil
	}
	backupExists, err := tableExists(tx, record.OldTableBackupName)
	if err != nil || !backupExists {
		return false, err
	}
	shadowExists, err := tableExists(tx, record.NewTableName)
	return err == nil && !shadowExists, err
}

// tableExists 判断当前库中是否存在指定的表。不用 Migrator().HasTable，它会忽略查询错误
func tableExists(tx *gorm.DB, table string) (bool, error) {
	var count int64
	err := tx.Table("information_schema.TABLES").
		Where("TABLE_SCHEMA = DATABASE()").
		Where("TABLE_NAME = ?", table).
		Count(&count).Error
	if err != nil {
		return false, fmt.Errorf("check table %s failed: %w", table, err)
	}
	return count > 0, nil
}

// markCompleted 标记迁移完成，各实例随即停止双写
func markCompleted(tx *gorm.DB, logID int64) error {
	err := tx.Model(&migrationLog{}).
		Where("id = ?", logID).
		Update("status", migrationStatus_completed).Error
	if err != nil {
		return fmt.Errorf("change migration status failed: %w", err)
	}
	return nil
}
