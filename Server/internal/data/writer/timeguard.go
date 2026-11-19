package writer

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"npanel-migrator/internal/data/canonical"
)

// 目标库 datetime 列在 STRICT_TRANS_TABLES 下只接受
// 1000-01-01 00:00:00 ~ 9999-12-31 23:59:59 之间的完整日期时间；
// 0000-00-00、年份为 0 以及越界的值都会触发
// Error 1292 (22007) Incorrect datetime value。
//
// 源端老面板（ss-panel v3 等）常见两类越界值：
//   - 零值 time.Time：go-sql-driver 会直接发送 "0000-00-00"；
//   - 脏数据/解析失败产生的极早年份（如 0001-01-01）。
//
// 迁移时间下界取 1970-01-01 00:00:01，与 extractor 的 orEpoch 保持一致。
var (
	migrationTimeFloor   = time.Date(1970, 1, 1, 0, 0, 1, 0, time.UTC)
	migrationTimeCeiling = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
)

// isWritableTime 判断 t 能否安全写入目标库的 datetime 列。
func isWritableTime(t time.Time) bool {
	if t.IsZero() {
		return false
	}
	if year := t.Year(); year < 1000 || year > migrationTimeCeiling.Year() {
		return false
	}
	return !t.Before(migrationTimeFloor)
}

// writableTime 把越界时间替换为当前时间，
// 用于没有天然锚点的实体（用户/订单/套餐/节点等）。
func writableTime(t time.Time) time.Time {
	if isWritableTime(t) {
		return t
	}
	return time.Now()
}

// describeTime 以 MySQL 的写法描述时间，便于在错误信息里核对原值。
func describeTime(t time.Time) string {
	if t.IsZero() {
		return "0000-00-00 00:00:00"
	}
	return t.Format("2006-01-02 15:04:05")
}

// timeFix 记录一次被兜底替换的时间字段，用于把批量失败定位到源记录。
type timeFix struct {
	SourceID int64
	Field    string
	Original string
	Applied  time.Time
}

func (f timeFix) String() string {
	return fmt.Sprintf(
		"源记录 %d 的 %s=%q 不可写入目标库，已替换为 %s",
		f.SourceID, f.Field, f.Original, f.Applied.Format("2006-01-02 15:04:05"),
	)
}

// timeGuard 在写入前把越界时间收敛到合法区间，并累积修正记录。
type timeGuard struct {
	fixes []timeFix
}

// clampTime 把非零但越界的时间收敛到合法区间，
// 保留“极早=早已过期 / 极晚=很远未来”的原始语义。
func clampTime(t time.Time) time.Time {
	if t.Year() > migrationTimeCeiling.Year() {
		return migrationTimeCeiling
	}
	if t.Before(migrationTimeFloor) {
		return migrationTimeFloor
	}
	return t
}

// sanitize 返回可写入的时间并记录修正：
// 零值改用 fallback（无法判断真实值），非零越界值收敛到合法区间。
func (g *timeGuard) sanitize(sourceID int64, field string, t, fallback time.Time) time.Time {
	if isWritableTime(t) {
		return t
	}
	fixed := fallback
	if !t.IsZero() {
		fixed = clampTime(t)
	}
	if !isWritableTime(fixed) {
		fixed = migrationTimeFloor
	}
	g.fixes = append(g.fixes, timeFix{
		SourceID: sourceID,
		Field:    field,
		Original: describeTime(t),
		Applied:  fixed,
	})
	return fixed
}

// adjustSubscription 返回订阅可写入的 start_time / created_at / expire_time。
// expire_time 为 nil（源端永久）时按迁移锚点 +1 个月处理，与旧逻辑一致。
func (g *timeGuard) adjustSubscription(
	sub *canonical.UserSubscription,
	anchor time.Time,
) (start, created, expire time.Time) {
	start = g.sanitize(sub.SourceID, "start_time", sub.StartTime, anchor)
	created = g.sanitize(sub.SourceID, "created_at", sub.CreatedAt, start)
	expire = g.sanitize(
		sub.SourceID, "expire_time",
		importedSubscriptionExpireTime(sub.ExpireTime, anchor), anchor,
	)
	return start, created, expire
}

// summary 把修正记录拼成一行，供错误信息携带。
func (g *timeGuard) summary() string {
	if len(g.fixes) == 0 {
		return ""
	}
	parts := make([]string, 0, len(g.fixes))
	for _, fix := range g.fixes {
		parts = append(parts, fix.String())
	}
	return strings.Join(parts, "；")
}

// mysqlDataValueErrors 是能在单行层面稳定复现的“值越界/格式错误”错误码。
// 这类错误适合二分隔离到具体源记录；连接、锁冲突等错误不在其中。
var mysqlDataValueErrors = map[uint16]struct{}{
	1264: {}, // Out of range value for column
	1265: {}, // Data truncated for column
	1292: {}, // Incorrect datetime value 等
	1364: {}, // Field doesn't have a default value
	1365: {}, // Division by 0
	1366: {}, // Incorrect integer/string value
	1406: {}, // Data too long for column
	1411: {}, // Incorrect datetime value (function argument)
	1690: {}, // BIGINT UNSIGNED value is out of range
}

// isIncorrectValueError 判断错误是否为行级数据取值错误（可通过重试隔离）。
func isIncorrectValueError(err error) bool {
	var mysqlErr *mysql.MySQLError
	if !errors.As(err, &mysqlErr) {
		return false
	}
	_, ok := mysqlDataValueErrors[mysqlErr.Number]
	return ok
}

// subscriptionBulkError 把批量写入的取值错误翻译成带源记录清单的错误，
// 使二分隔离与最终报错都能指向具体的源订阅。
func subscriptionBulkError(
	err error,
	sources []*canonical.UserSubscription,
	guard *timeGuard,
) error {
	if !isIncorrectValueError(err) {
		return err
	}
	ids := make([]string, 0, len(sources))
	for _, source := range sources {
		ids = append(ids, fmt.Sprintf("%d", source.SourceID))
	}
	message := fmt.Sprintf(
		"批量写入订阅触发目标库数据校验错误（%v），本批源订阅 id: %s",
		err, strings.Join(ids, ","),
	)
	if fixed := guard.summary(); fixed != "" {
		message += "；已自动兜底的时间字段: " + fixed
	}
	return &batchDataError{message: message}
}
