package gormx

import (
	"context"
	"log"
	"os"
	"strings"
	"time"

	"github.com/itmisx/logx"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	logger "gorm.io/gorm/logger"
	"gorm.io/plugin/dbresolver"
)

type Config struct {
	Username       string                          `mapstructure:"username" yaml:"username"`             // 用户名
	Password       string                          `mapstructure:"password" yaml:"password"`             // 密码
	Addrs          []string                        `mapstructure:"addrs" yaml:"addrs"`                   // 连接地址(host:port),多个以逗号分隔,Addrs[0]为master，其余为slave
	Database       string                          `mapstructure:"database" yaml:"database"`             // 要连接的数据库
	Charset        string                          `mapstructure:"charset" yaml:"charset"`               // 字符集
	Level          string                          `mapstructure:"level" yaml:"level"`                   // 日志等级,silent/error/warn/info,debug等同于info,默认error
	MaxOpenConns   int                             `mapstructure:"max_open_conns" yaml:"max_open_conns"` // 设置数据库的最大打开连接数
	MaxLifetime    int                             `mapstructure:"max_lifetime" yaml:"max_lifetime"`     // 设置连接可以重用的最长时间(单位：秒)
	MaxIdleConns   int                             `mapstructure:"max_idle_conns" yaml:"max_idle_conns"` // 设置空闲连接池中的最大连接数
	MaxIdleTime    int                             `mapstructure:"max_idle_time" yaml:"max_idle_time"`   // 设置空闲连接池中的最大连接数
	SlowSqlHandler func(sql string, elapsed int64) // 慢sql处理器,仅超过阈值时触发
	// 全量sql处理器,每条sql都触发,为nil时不产生任何额外开销。
	// SqlEvent.Fingerprint已归一化,可直接作为聚合的key
	SqlHandler func(e SqlEvent)
}

// New  new *gorm.DB
func New(cfg Config) (db *gorm.DB, err error) {
	var (
		replicas []gorm.Dialector
	)
	if cfg.Charset == "" {
		cfg.Charset = "utf8mb4"
	}

	// 自定义日志
	myLogger := NewLogger(
		log.New(os.Stdout, "\r\n", log.LstdFlags), // io writer（日志输出的目标，前缀和日志包含的内容——译者注）
		logger.Config{
			SlowThreshold:             time.Second,           // 慢 SQL 阈值
			LogLevel:                  parseLevel(cfg.Level), // 日志级别
			IgnoreRecordNotFoundError: true,                  // 忽略ErrRecordNotFound（记录未找到）错误
			Colorful:                  true,                  // 彩色打印
		},
		cfg.SlowSqlHandler,
		cfg.SqlHandler,
	)

	// 默认连接池为2
	if cfg.MaxIdleConns == 0 {
		cfg.MaxIdleConns = 2
	}

	// 默认连接最长重用5分钟
	// 为 0 时 database/sql 会永久复用连接，而服务端到点会主动断开
	// （MySQL 的 wait_timeout 默认 28800 秒），客户端再拿这条连接就会报
	// invalid connection。链路中间的负载均衡、代理往往还有更短的空闲超时，
	// 因此取一个足够小的值兜底
	if cfg.MaxLifetime == 0 {
		cfg.MaxLifetime = 300
	}

	// 默认空闲连接最长保留1分钟
	// 为 0 时空闲连接不会因闲置被回收，只能等 MaxLifetime 到期，
	// 低峰期每个实例都会一直占着服务端会话。
	// 该值需小于 MaxLifetime 才有意义，否则连接总是先因超过最长重用时间被回收
	if cfg.MaxIdleTime == 0 {
		cfg.MaxIdleTime = 60
	}

	if len(cfg.Addrs) == 0 {
		panic("database address is empty")
	}

	for index, host := range cfg.Addrs {
		dsn := cfg.Username + ":" + cfg.Password + "@tcp(" + host + ")/" + cfg.Database + "?" + "charset=" + cfg.Charset + "&parseTime=True&loc=Local&timeout=5s"
		// master
		if index == 0 {
			for {
				db, err = gorm.Open(mysql.Open(dsn), &gorm.Config{Logger: myLogger})
				if err != nil {
					logx.Error(context.Background(), "mysql connection failed,retry...", logx.Err(err))
					// 必须退避，否则数据库不可用时这里会变成忙循环，
					// 以每秒上万次的速度重连并刷日志
					time.Sleep(time.Second)
				} else {
					db = db.Session(&gorm.Session{})
					sqlDB, err := db.DB()
					if err != nil {
						return nil, err
					}
					sqlDB.SetConnMaxIdleTime(time.Second * time.Duration(cfg.MaxIdleTime))
					sqlDB.SetConnMaxLifetime(time.Second * time.Duration(cfg.MaxLifetime))
					sqlDB.SetMaxIdleConns(cfg.MaxIdleConns)
					sqlDB.SetMaxOpenConns(cfg.MaxOpenConns)
					break
				}
			}
		} else { // replicas
			replicas = append(replicas, mysql.Open(dsn))
		}
	}

	if len(replicas) > 0 {
		for {
			err := db.Use(
				dbresolver.Register(
					dbresolver.Config{
						Replicas:          replicas,                  // replicas
						Policy:            dbresolver.RandomPolicy{}, // 负载均衡策略
						TraceResolverMode: true,                      // 打印master/replicas mode 日志
					}).
					SetConnMaxIdleTime(time.Second * time.Duration(cfg.MaxIdleTime)).
					SetConnMaxLifetime(time.Second * time.Duration(cfg.MaxLifetime)).
					SetMaxIdleConns(cfg.MaxIdleConns).
					SetMaxOpenConns(cfg.MaxOpenConns),
			)
			if err != nil {
				logx.Error(context.Background(), "replicas connection failed,retry...", logx.Err(err))
				time.Sleep(time.Second)
			} else {
				break
			}
		}
	}
	return db, nil
}

// parseLevel 将配置的日志等级转换为gorm的日志等级
// 未配置或无法识别时，统一回落到error，避免误开全量sql日志
func parseLevel(level string) logger.LogLevel {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "silent":
		return logger.Silent
	case "warn":
		return logger.Warn
	case "info", "debug":
		return logger.Info
	default:
		return logger.Error
	}
}
