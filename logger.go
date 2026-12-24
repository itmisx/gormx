package gormx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	logger "gorm.io/gorm/logger"
	"gorm.io/gorm/utils"

	"github.com/ajitpratap0/GoSQLX/pkg/fingerprint"
	"github.com/itmisx/logx"
)

var LocalDebug bool

// Colors
const (
	Reset       = "\033[0m"
	Red         = "\033[31m"
	Green       = "\033[32m"
	Yellow      = "\033[33m"
	Blue        = "\033[34m"
	Magenta     = "\033[35m"
	Cyan        = "\033[36m"
	White       = "\033[37m"
	BlueBold    = "\033[34;1m"
	MagentaBold = "\033[35;1m"
	RedBold     = "\033[31;1m"
	YellowBold  = "\033[33;1m"
)

type LogLevel int

func init() {
	// 判断是否在 IDE 调试：只看当前目录一层即可
	// 不能用 filepath.Walk 递归整个工作目录——被 import 就会在进程启动时
	// 走完整棵目录树，容器里挂了大卷时启动会明显变慢；
	// 且 Walk 在根路径 stat 失败时会传入 nil 的 FileInfo，回调里直接解引用会 panic
	entries, err := os.ReadDir(".")
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() && strings.Contains(e.Name(), "debug_bin") {
			LocalDebug = true
			break
		}
	}
}

// SqlEvent 一条sql的执行结果，每条sql都会投递给Config.SqlHandler
//
// 耗时用time.Duration而不是毫秒：毫秒会把亚毫秒的查询截成0，
// 几百万次累加下来总耗时还是0，digest统计里最该看的那一类语句就没了
type SqlEvent struct {
	// sql指纹，不是可执行的sql：标识符引号已去掉、字面量换成?、
	// IN列表与批量VALUES折叠成单个?。相同形态的语句指纹一致，可直接做聚合的key
	Fingerprint string
	Elapsed     time.Duration // 耗时，含连接池等待与网络往返
	Rows        int64         // 影响/返回行数，-1表示该语句不适用
	Err         error         // 执行错误，可能是gorm.ErrRecordNotFound
	Line        string        // 发起调用的go代码位置
	At          time.Time     // 开始执行的时刻
	Mode        string        // 读写分离时为master/replica，未启用读写分离或在事务中为空
}

type mylogger struct {
	logger.Writer
	logger.Config
	infoStr, warnStr, errStr            string
	traceStr, traceErrStr, traceWarnStr string
	slowSqlHandler                      func(string, int64)
	sqlHandler                          func(SqlEvent)
}

// NewLogger 创建日志器
func NewLogger(writer logger.Writer, config logger.Config, slowSqlHandler func(string, int64), sqlHandler func(SqlEvent)) logger.Interface {
	var (
		infoStr      = "%s\n[info] "
		warnStr      = "%s\n[warn] "
		errStr       = "%s\n[error] "
		traceStr     = "%s\n[%.3fms] [rows:%v] %s"
		traceWarnStr = "%s %s\n[%.3fms] [rows:%v] %s"
		traceErrStr  = "%s %s\n[%.3fms] [rows:%v] %s"
	)

	if config.Colorful {
		infoStr = Green + "%s\n" + Reset + Green + "[info] " + Reset
		warnStr = BlueBold + "%s\n" + Reset + Magenta + "[warn] " + Reset
		errStr = Magenta + "%s\n" + Reset + Red + "[error] " + Reset
		traceStr = Green + "%s\n" + Reset + Yellow + "[%.3fms] " + BlueBold + "[rows:%v]" + Reset + " %s"
		traceWarnStr = Green + "%s " + Yellow + "%s\n" + Reset + RedBold + "[%.3fms] " + Yellow + "[rows:%v]" + Magenta + " %s" + Reset
		traceErrStr = RedBold + "%s " + MagentaBold + "%s\n" + Reset + Yellow + "[%.3fms] " + BlueBold + "[rows:%v]" + Reset + " %s"
	}
	return &mylogger{
		Writer:         writer,
		Config:         config,
		sqlHandler:     sqlHandler,
		infoStr:        infoStr,
		warnStr:        warnStr,
		errStr:         errStr,
		traceStr:       traceStr,
		traceWarnStr:   traceWarnStr,
		traceErrStr:    traceErrStr,
		slowSqlHandler: slowSqlHandler,
	}
}

// LogMode log mode
func (l *mylogger) LogMode(level logger.LogLevel) logger.Interface {
	newlogger := *l
	newlogger.LogLevel = level
	return &newlogger
}

// Info print info
func (l mylogger) Info(ctx context.Context, msg string, data ...interface{}) {
	if l.LogLevel >= logger.Info {
		if LocalDebug {
			l.Printf(l.infoStr+msg, append([]interface{}{utils.FileWithLineNum()}, data...)...)
		} else {
			var strs []string
			for _, s := range data {
				if str, ok := s.(string); ok {
					strs = append(strs, str)
				}
			}
			logx.Info(ctx, msg, logx.String("line", utils.FileWithLineNum()), logx.StringSlice("detail", strs))
		}
	}
}

// Warn print warn messages
func (l mylogger) Warn(ctx context.Context, msg string, data ...interface{}) {
	if l.LogLevel >= logger.Warn {
		if LocalDebug {
			l.Printf(l.warnStr+msg, append([]interface{}{utils.FileWithLineNum()}, data...)...)
		} else {
			var strs []string
			for _, s := range data {
				if str, ok := s.(string); ok {
					strs = append(strs, str)
				}
			}
			logx.Warn(ctx, msg, logx.String("line", utils.FileWithLineNum()), logx.StringSlice("detail", strs))
		}
	}
}

// Error print error messages
func (l mylogger) Error(ctx context.Context, msg string, data ...interface{}) {
	if l.LogLevel >= logger.Error {
		if LocalDebug {
			l.Printf(l.errStr+msg, append([]interface{}{utils.FileWithLineNum()}, data...)...)
		} else {
			logx.Error(ctx, msg, logx.String("line", utils.FileWithLineNum()), logx.Any("detail", data))
		}
	}
}

// Trace print sql message
func (l mylogger) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	elapsed := time.Since(begin)

	slow := l.SlowThreshold != 0 && elapsed > l.SlowThreshold

	// 下面两个回调都是业务钩子，不受日志等级约束，silent下同样触发

	// 全量sql回调，为nil时连fc()都不调，没有任何额外开销
	if l.sqlHandler != nil {
		sql, rows := fc()
		mode, stripped := splitResolverMode(sql)
		// 不能命名为err，否则会遮蔽sql的执行错误，使SqlEvent.Err恒为nil
		normalized, normalizeErr := fingerprint.Normalize(stripped)
		if normalizeErr == nil {
			l.sqlHandler(SqlEvent{
				Fingerprint: normalized,
				Elapsed:     elapsed,
				Rows:        rows,
				Err:         err,
				Line:        utils.FileWithLineNum(),
				At:          begin,
				Mode:        mode,
			})
		}
	}

	// 慢sql回调。原先挂在下面的慢日志分支里，而该分支要求LogLevel>=warn，
	// 默认的error等级下永远不触发；且既慢又报错的sql会被error分支截走，
	// 同样漏掉
	if l.slowSqlHandler != nil && slow {
		sql, _ := fc()
		l.slowSqlHandler(removeEscapeCharacter(sql), elapsed.Milliseconds())
	}

	if l.LogLevel <= logger.Silent {
		return
	}
	switch {
	case err != nil && l.LogLevel >= logger.Error && (!errors.Is(err, logger.ErrRecordNotFound) || !l.IgnoreRecordNotFoundError):
		sql, rows := fc()
		sql = removeEscapeCharacter(sql)
		if rows == -1 {
			if LocalDebug {
				l.Printf(l.traceErrStr, utils.FileWithLineNum(), err, float64(elapsed.Nanoseconds())/1e6, "-", sql)
			} else {
				logx.Error(ctx,
					"sql error",
					logx.String("err", err.Error()),
					logx.String("line", utils.FileWithLineNum()),
					logx.Float64("elapsed[ms]", float64(elapsed.Nanoseconds())/1e6),
					logx.String("rows affected", "-"),
					logx.String("sql", sql))
			}
		} else {
			if LocalDebug {
				l.Printf(l.traceErrStr, utils.FileWithLineNum(), err, float64(elapsed.Nanoseconds())/1e6, rows, sql)
			} else {
				logx.Error(ctx,
					"sql error",
					logx.String("err", err.Error()),
					logx.String("line", utils.FileWithLineNum()),
					logx.Float64("elapsed[ms]", float64(elapsed.Nanoseconds())/1e6),
					logx.Int64("rows affected", rows),
					logx.String("sql", sql))
			}
		}
	case slow && l.LogLevel >= logger.Warn:
		sql, rows := fc()
		sql = removeEscapeCharacter(sql)
		slowLog := fmt.Sprintf("SLOW SQL >= %v", l.SlowThreshold)
		if rows == -1 {
			if LocalDebug {
				l.Printf(l.traceWarnStr, utils.FileWithLineNum(), slowLog, float64(elapsed.Nanoseconds())/1e6, "-", sql)
			} else {
				logx.Warn(ctx,
					"sql warn",
					logx.String("warn", slowLog),
					logx.String("line", utils.FileWithLineNum()),
					logx.Float64("elapsed[ms]", float64(elapsed.Nanoseconds())/1e6),
					logx.String("rows affected", "-"),
					logx.String("sql", sql))
			}
		} else {
			if LocalDebug {
				l.Printf(l.traceWarnStr, utils.FileWithLineNum(), slowLog, float64(elapsed.Nanoseconds())/1e6, rows, sql)
			} else {
				logx.Warn(ctx,
					"sql warn",
					logx.String("warn", slowLog),
					logx.String("line", utils.FileWithLineNum()),
					logx.Float64("elapsed[ms]", float64(elapsed.Nanoseconds())/1e6),
					logx.Int64("rows affected", rows),
					logx.String("sql", sql))
			}
		}
	case l.LogLevel == logger.Info:
		sql, rows := fc()
		sql = removeEscapeCharacter(sql)
		if rows == -1 {
			if LocalDebug {
				l.Printf(l.traceStr, utils.FileWithLineNum(), float64(elapsed.Nanoseconds())/1e6, "-", sql)
			} else {
				logx.Info(ctx,
					"sql info",
					logx.String("line", utils.FileWithLineNum()),
					logx.Float64("elapsed[ms]", float64(elapsed.Nanoseconds())/1e6),
					logx.String("rows affected", "-"),
					logx.String("sql", sql))
			}
		} else {
			if LocalDebug {
				l.Printf(l.traceStr, utils.FileWithLineNum(), float64(elapsed.Nanoseconds())/1e6, rows, sql)
			} else {
				logx.Info(ctx,
					"sql info",
					logx.String("line", utils.FileWithLineNum()),
					logx.Float64("elapsed[ms]", float64(elapsed.Nanoseconds())/1e6),
					logx.Int64("rows affected", rows),
					logx.String("sql", sql))
			}
		}
	}
}

// splitResolverMode 剥掉dbresolver加在sql前的[master]/[replica]前缀。
// dbresolver开启TraceResolverMode后会在Trace里给sql拼上这个前缀，
// 不剥掉的话同一条语句会按主从裂成两个digest，
// 而事务和未标记模式下又没有前缀，还会再裂出第三个。
// 只认这两个固定取值，避免误伤真的以[开头的sql
func splitResolverMode(sql string) (mode, rest string) {
	const (
		master  = "[master] "
		replica = "[replica] "
	)
	if strings.HasPrefix(sql, master) {
		return "master", sql[len(master):]
	}
	if strings.HasPrefix(sql, replica) {
		return "replica", sql[len(replica):]
	}
	return "", sql
}

// 去除转义字符
func removeEscapeCharacter(sql string) string {
	// remove \r
	sql = strings.ReplaceAll(sql, "\r", "")
	// remove \n
	sql = strings.ReplaceAll(sql, "\n", "")
	// remove \t
	sql = strings.ReplaceAll(sql, "\t", "")
	return sql
}
