package writer

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"npanel-migrator/internal/data/canonical"
)

func TestIsWritableTime(t *testing.T) {
	anchor := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		in   time.Time
		want bool
	}{
		{"零值", time.Time{}, false},
		{"年份 1", time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC), false},
		{"年份 1000", time.Date(1000, 1, 1, 0, 0, 0, 0, time.UTC), false},
		{"1970-01-01 00:00:00", time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC), false},
		{"1970-01-01 00:00:01", time.Date(1970, 1, 1, 0, 0, 1, 0, time.UTC), true},
		{"迁移锚点", anchor, true},
		{"2099 永久哨兵", time.Date(2099, 3, 26, 16, 5, 1, 0, time.UTC), true},
		{"3001 永久哨兵", time.Date(3001, 8, 13, 16, 43, 58, 0, time.UTC), true},
		{"9999 上界", time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC), true},
	}
	for _, tc := range cases {
		if got := isWritableTime(tc.in); got != tc.want {
			t.Errorf("%s: isWritableTime(%s) = %v, want %v", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestTimeGuardSanitizeRecordsFix(t *testing.T) {
	anchor := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	guard := &timeGuard{}

	got := guard.sanitize(7, "expire_time", time.Time{}, anchor)
	if !got.Equal(anchor) {
		t.Fatalf("零值应回退到锚点，得到 %s", got)
	}
	if len(guard.fixes) != 1 {
		t.Fatalf("应记录 1 条修正，得到 %d", len(guard.fixes))
	}
	if guard.fixes[0].Original != "0000-00-00 00:00:00" {
		t.Errorf("原始值描述不符: %s", guard.fixes[0].Original)
	}
	if summary := guard.summary(); summary == "" {
		t.Error("summary 不应为空")
	}

	// 合法值不应产生修正记录。
	guard.sanitize(8, "start_time", anchor, anchor)
	if len(guard.fixes) != 1 {
		t.Errorf("合法值不应记录修正，得到 %d 条", len(guard.fixes))
	}
}

func TestAdjustSubscription(t *testing.T) {
	anchor := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	guard := &timeGuard{}

	// 永久订阅：expire_time 为锚点 +1 个月。
	sub := &canonical.UserSubscription{SourceID: 17, StartTime: time.Time{}, CreatedAt: time.Time{}}
	start, created, expire := guard.adjustSubscription(sub, anchor)
	if !start.Equal(anchor) || !created.Equal(anchor) {
		t.Errorf("零值 start_time/created_at 应回退到锚点: %s %s", start, created)
	}
	if want := anchor.AddDate(0, 1, 0); !expire.Equal(want) {
		t.Errorf("永久订阅 expire_time = %s, want %s", expire, want)
	}

	// 非零但越界的过期时间收敛到下界（保留“早已过期”的语义）。
	bad := time.Date(0, 1, 1, 1, 25, 38, 0, time.UTC)
	sub2 := &canonical.UserSubscription{
		SourceID:   17,
		StartTime:  anchor,
		CreatedAt:  anchor,
		ExpireTime: &bad,
	}
	_, _, expire2 := guard.adjustSubscription(sub2, anchor)
	if !expire2.Equal(migrationTimeFloor) {
		t.Errorf("越界 expire_time 应收敛到下界，得到 %s", expire2)
	}
	if len(guard.fixes) == 0 {
		t.Error("应记录修正")
	}

	// 合法但很早的年份（如 2000 年）必须原样保留。
	early := time.Date(2000, 5, 1, 0, 0, 0, 0, time.UTC)
	sub3 := &canonical.UserSubscription{SourceID: 19, StartTime: anchor, CreatedAt: anchor, ExpireTime: &early}
	_, _, expire3 := guard.adjustSubscription(sub3, anchor)
	if !expire3.Equal(early) {
		t.Errorf("2000-05-01 应原样保留，得到 %s", expire3)
	}
}

func TestIsIncorrectValueError(t *testing.T) {
	if !isIncorrectValueError(&mysql.MySQLError{Number: 1292, Message: "Incorrect datetime value"}) {
		t.Error("1292 应判定为行级数据错误")
	}
	if isIncorrectValueError(&mysql.MySQLError{Number: 2003, Message: "connect refused"}) {
		t.Error("2003 不应判定为行级数据错误")
	}
	if isIncorrectValueError(errors.New("boom")) {
		t.Error("普通错误不应判定为行级数据错误")
	}
}

func TestSubscriptionBulkErrorDescribesSources(t *testing.T) {
	guard := &timeGuard{}
	guard.sanitize(42, "expire_time", time.Time{}, time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC))
	sources := []*canonical.UserSubscription{{SourceID: 42}, {SourceID: 43}}

	cause := &mysql.MySQLError{Number: 1292, Message: "Incorrect datetime value: '01:25:38' for column 'expire_time'"}
	err := subscriptionBulkError(cause, sources, guard)
	var dataErr *batchDataError
	if !errors.As(err, &dataErr) {
		t.Fatalf("应包装成 batchDataError 以便二分隔离，得到 %T", err)
	}
	msg := err.Error()
	for _, want := range []string{"42", "43", "1292", "expire_time"} {
		if !strings.Contains(msg, want) {
			t.Errorf("错误信息缺少 %q: %s", want, msg)
		}
	}

	// 非数据错误应原样返回，避免把连接故障误判为坏数据。
	infra := fmt.Errorf("connection reset by peer")
	if got := subscriptionBulkError(infra, sources, guard); got != infra {
		t.Errorf("基础设施错误应原样返回，得到 %v", got)
	}
}
