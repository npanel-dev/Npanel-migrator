//go:build e2e

package writer

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/npanel-dev/NPanel-backend/ent"

	"npanel-migrator/internal/data/canonical"
	"npanel-migrator/internal/data/checkpoint"
)

// TestBulkSubscriptionTimeGuardE2E 在真实 MySQL 上验证：
// 源端给出零值 / 越界时间时，批量写入不再触发
// Error 1292 (22007) Incorrect datetime value。
//
// 运行方式（需要一个可写的空库）：
//
//	CREATE DATABASE np_e2e;
//	NPM_E2E_DSN='root:root@tcp(127.0.0.1:33399)/np_e2e' \
//	  go test -tags e2e ./internal/data/writer/ -run TestBulkSubscriptionTimeGuardE2E -v
func TestBulkSubscriptionTimeGuardE2E(t *testing.T) {
	dsn := os.Getenv("NPM_E2E_DSN")
	if dsn == "" {
		t.Skip("NPM_E2E_DSN 未设置")
	}
	cfg, err := parseE2EDSN(dsn)
	if err != nil {
		t.Fatalf("解析 NPM_E2E_DSN 失败: %v", err)
	}

	ctx := context.Background()
	if err := EnsureSchema(ctx, cfg); err != nil {
		t.Fatalf("初始化目标库失败: %v", err)
	}
	runtime, err := OpenRuntime(ctx, cfg)
	if err != nil {
		t.Fatalf("连接目标库失败: %v", err)
	}
	defer runtime.Close()

	if _, err := runtime.DB.ExecContext(ctx, "DELETE FROM `user_subscribe`"); err != nil {
		t.Fatalf("清理 user_subscribe 失败: %v", err)
	}

	store := checkpoint.New(runtime.DB)
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatalf("初始化 checkpoint 表失败: %v", err)
	}
	jobID := fmt.Sprintf("e2e-time-guard-%d", time.Now().UnixNano())
	anchor := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	if err := store.CreateJob(ctx, checkpoint.Job{
		ID: jobID, SourceKey: "e2e", TargetKey: "e2e", OptionsHash: "e2e",
		TrialAnchorTime: anchor,
		Status:          "running", Phase: "subscriptions",
		LeaseOwner: "e2e-owner",
	}); err != nil {
		t.Fatalf("创建迁移任务失败: %v", err)
	}

	if err := store.AcquireJob(ctx, jobID, "e2e-owner"); err != nil {
		t.Fatalf("获取迁移任务租约失败: %v", err)
	}

	plan, err := runtime.Client.ProxySubscribe.Create().SetName("e2e-plan").Save(ctx)
	if err != nil {
		t.Fatalf("创建套餐失败: %v", err)
	}

	sourceMap := canonical.NewSourceMap()
	sourceMap.UserIDs[17] = 1
	sourceMap.UserIDs[18] = 2
	sourceMap.UserIDs[19] = 3
	sourceMap.UserIDs[20] = 4
	sourceMap.PlanIDs[100] = plan.ID

	zero := time.Time{}
	broken := time.Date(0, 1, 1, 1, 25, 38, 0, time.UTC) // 0000-00-00 01:25:38 这一类脏值
	subs := []*canonical.UserSubscription{
		{
			SourceID: 1, UserSourceID: 17, PlanSourceID: 100, Status: 1,
			StartTime: zero, CreatedAt: zero, ExpireTime: &zero,
		},
		{
			SourceID: 2, UserSourceID: 18, PlanSourceID: 100, Status: 1,
			StartTime: anchor, CreatedAt: anchor, ExpireTime: &broken,
		},
		{
			SourceID: 3, UserSourceID: 19, PlanSourceID: 100, Status: 1,
			StartTime: anchor, CreatedAt: anchor,
		},
		{
			// 源端永久订阅：只保留用户，不创建订阅。
			SourceID: 4, UserSourceID: 20, PlanSourceID: 100, Status: 1,
			StartTime: anchor, CreatedAt: anchor, Permanent: true,
		},
	}

	cp := &checkpoint.Checkpoint{JobID: jobID, Phase: "subscriptions"}
	written, failed, err := WriteSubscriptionsBulk(
		ctx, runtime, store, jobID, "e2e-owner", subs, sourceMap,
		TrialAssignment{SubscribeID: plan.ID, DurationUnit: "month", DurationValue: 1},
		anchor, map[int64]*ent.ProxySubscribe{}, cp,
	)
	if err != nil {
		t.Fatalf("批量写入应成功，实际失败: %v", err)
	}
	wantWritten := len(subs) - 1 // 永久订阅被跳过
	if written != wantWritten || failed != 0 {
		t.Fatalf("written=%d failed=%d, want %d/0", written, failed, wantWritten)
	}

	rows, err := runtime.DB.QueryContext(ctx,
		"SELECT user_id, start_time, expire_time FROM `user_subscribe` ORDER BY user_id")
	if err != nil {
		t.Fatalf("查询结果失败: %v", err)
	}
	defer rows.Close()

	expect := map[int64]time.Time{
		1: anchor,                  // 零值 start_time/expire_time → 锚点（永久订阅 +1 个月）
		2: migrationTimeFloor,      // 0000-00-00 01:25:38 → 下界（保持“早已过期”）
		3: anchor.AddDate(0, 1, 0), // 永久订阅 expire_time = 锚点 + 1 个月
	}
	seen := 0
	for rows.Next() {
		var (
			userID   int64
			start    time.Time
			expireAt time.Time
		)
		if err := rows.Scan(&userID, &start, &expireAt); err != nil {
			t.Fatalf("扫描结果失败: %v", err)
		}
		seen++
		if !start.Equal(anchor) {
			t.Errorf("user %d start_time = %s, want %s", userID, start, anchor)
		}
		if want, ok := expect[userID]; ok && !expireAt.Equal(want) {
			t.Errorf("user %d expire_time = %s, want %s", userID, expireAt, want)
		}
	}
	if seen != wantWritten {
		t.Fatalf("写入行数 = %d, want %d（永久订阅不应写入）", seen, wantWritten)
	}

	var skipped int64
	if err := runtime.DB.QueryRowContext(ctx,
		"SELECT target_id FROM `npanel_migrator_entity_map` WHERE source_id = 4 AND entity_type = 'subscription'",
	).Scan(&skipped); err != nil {
		t.Fatalf("查询永久订阅映射失败: %v", err)
	}
	if skipped != 0 {
		t.Errorf("永久订阅应记录 SourceID→0 的映射，得到 %d", skipped)
	}
}

func parseE2EDSN(dsn string) (NPanelConfig, error) {
	parsed, err := mysql.ParseDSN(dsn)
	if err != nil {
		return NPanelConfig{}, err
	}
	host, port, err := net.SplitHostPort(parsed.Addr)
	if err != nil {
		return NPanelConfig{}, err
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil {
		return NPanelConfig{}, err
	}
	return NPanelConfig{
		Host:     host,
		Port:     portNumber,
		Database: parsed.DBName,
		Username: parsed.User,
		Password: parsed.Passwd,
	}, nil
}
