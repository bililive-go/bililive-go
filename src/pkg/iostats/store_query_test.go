package iostats

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestBuildDownsamplePlanUsesAutoForLongRange(t *testing.T) {
	plan := buildDownsamplePlan(0, 7*24*60*60*1000, "raw")
	if plan.applied != "auto" {
		t.Fatalf("expected auto aggregation for long range, got %q", plan.applied)
	}
	if plan.bucketMs == 0 {
		t.Fatal("expected non-zero bucket for long range")
	}
}

func TestQueryIOStatsGlobalAggregatesLiveSeries(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()
	timestamp := int64(1_000)

	err := store.SaveIOStats(ctx, []*IOStat{
		{Timestamp: timestamp, StatType: StatTypeDiskRecordWrite, LiveID: "live-a", Platform: "bili", Speed: 10, TotalBytes: 100},
		{Timestamp: timestamp, StatType: StatTypeDiskRecordWrite, LiveID: "live-b", Platform: "bili", Speed: 20, TotalBytes: 200},
		{Timestamp: timestamp, StatType: StatTypeDiskRecordWrite, LiveID: "", Platform: "", Speed: 30, TotalBytes: 300},
	})
	if err != nil {
		t.Fatalf("save io stats failed: %v", err)
	}

	resp, err := store.QueryIOStats(ctx, IOStatsQuery{
		StartTime: timestamp,
		EndTime:   timestamp,
		StatTypes: []StatType{StatTypeDiskRecordWrite},
	})
	if err != nil {
		t.Fatalf("query io stats failed: %v", err)
	}

	if len(resp.Stats) != 1 {
		t.Fatalf("expected 1 global point, got %d", len(resp.Stats))
	}
	if resp.Stats[0].Speed != 30 {
		t.Fatalf("expected merged speed 30, got %d", resp.Stats[0].Speed)
	}
	if resp.Stats[0].TotalBytes != 0 {
		t.Fatalf("expected global aggregated total_bytes 0, got %d", resp.Stats[0].TotalBytes)
	}
	if resp.Stats[0].LiveID != "" {
		t.Fatalf("expected global live_id, got %q", resp.Stats[0].LiveID)
	}
}

func TestQueryIOStatsGlobalKeepsNetworkSeries(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()
	timestamp := int64(2_000)

	err := store.SaveIOStats(ctx, []*IOStat{
		{Timestamp: timestamp, StatType: StatTypeNetworkDownload, LiveID: "", Platform: "", Speed: 40, TotalBytes: 400},
	})
	if err != nil {
		t.Fatalf("save io stats failed: %v", err)
	}

	resp, err := store.QueryIOStats(ctx, IOStatsQuery{
		StartTime: timestamp,
		EndTime:   timestamp,
		StatTypes: []StatType{StatTypeNetworkDownload},
	})
	if err != nil {
		t.Fatalf("query io stats failed: %v", err)
	}

	if len(resp.Stats) != 1 {
		t.Fatalf("expected 1 network point, got %d", len(resp.Stats))
	}
	if resp.Stats[0].Speed != 40 {
		t.Fatalf("expected network speed 40, got %d", resp.Stats[0].Speed)
	}
	if resp.Stats[0].TotalBytes != 400 {
		t.Fatalf("expected network total_bytes 400, got %d", resp.Stats[0].TotalBytes)
	}
}

func TestQueryIOStatsGlobalKeepsDiskSystemIOSeries(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()
	timestamp := int64(2_500)

	err := store.SaveIOStats(ctx, []*IOStat{
		{Timestamp: timestamp, StatType: StatTypeDiskSystemIO, LiveID: "", Platform: "", Speed: 88, TotalBytes: 880},
	})
	if err != nil {
		t.Fatalf("save io stats failed: %v", err)
	}

	// 显式指定 disk_system_io 查询
	resp, err := store.QueryIOStats(ctx, IOStatsQuery{
		StartTime: timestamp,
		EndTime:   timestamp,
		StatTypes: []StatType{StatTypeDiskSystemIO},
	})
	if err != nil {
		t.Fatalf("query disk_system_io failed: %v", err)
	}
	if len(resp.Stats) != 1 {
		t.Fatalf("expected 1 disk_system_io point, got %d", len(resp.Stats))
	}
	if resp.Stats[0].Speed != 88 || resp.Stats[0].TotalBytes != 880 {
		t.Fatalf("unexpected disk_system_io stat: %+v", resp.Stats[0])
	}

	// 不指定 stat_types 时也应包含 disk_system_io
	allResp, err := store.QueryIOStats(ctx, IOStatsQuery{
		StartTime: timestamp,
		EndTime:   timestamp,
	})
	if err != nil {
		t.Fatalf("query default stat_types failed: %v", err)
	}
	if len(allResp.Stats) != 1 || allResp.Stats[0].StatType != StatTypeDiskSystemIO {
		t.Fatalf("expected default global query to include disk_system_io, got %+v", allResp.Stats)
	}
}

func TestQueryIOStatsGlobalMixedTotalBytesSemantics(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()

	// 同一分钟内写入多个直播间录制写入点与全局网络下载点
	err := store.SaveIOStats(ctx, []*IOStat{
		{Timestamp: 0, StatType: StatTypeDiskRecordWrite, LiveID: "live-a", Platform: "bili", Speed: 100, TotalBytes: 1000},
		{Timestamp: 0, StatType: StatTypeDiskRecordWrite, LiveID: "live-b", Platform: "bili", Speed: 200, TotalBytes: 2000},
		{Timestamp: 5000, StatType: StatTypeDiskRecordWrite, LiveID: "live-a", Platform: "bili", Speed: 100, TotalBytes: 1500},
		{Timestamp: 0, StatType: StatTypeNetworkDownload, LiveID: "", Platform: "", Speed: 300, TotalBytes: 5000},
		{Timestamp: 5000, StatType: StatTypeNetworkDownload, LiveID: "", Platform: "", Speed: 100, TotalBytes: 5500},
	})
	if err != nil {
		t.Fatalf("save io stats failed: %v", err)
	}

	resp, err := store.QueryIOStats(ctx, IOStatsQuery{
		StartTime:   0,
		EndTime:     5000,
		StatTypes:   []StatType{StatTypeDiskRecordWrite, StatTypeNetworkDownload},
		Aggregation: "minute",
	})
	if err != nil {
		t.Fatalf("query io stats failed: %v", err)
	}

	byType := make(map[StatType]IOStat, len(resp.Stats))
	for _, st := range resp.Stats {
		byType[st.StatType] = st
	}

	diskStat, ok := byType[StatTypeDiskRecordWrite]
	if !ok {
		t.Fatalf("missing disk_record_write stat in %+v", resp.Stats)
	}
	// t=0: 100+200=300, t=5000: 100 => AVG=200；跨直播间聚合 total_bytes 应为 0
	if diskStat.Speed != 200 {
		t.Fatalf("expected avg disk speed 200, got %d", diskStat.Speed)
	}
	if diskStat.TotalBytes != 0 {
		t.Fatalf("expected global disk_record_write total_bytes 0, got %d", diskStat.TotalBytes)
	}

	netStat, ok := byType[StatTypeNetworkDownload]
	if !ok {
		t.Fatalf("missing network_download stat in %+v", resp.Stats)
	}
	// t=0: 300, t=5000: 100 => AVG=200；全局网络序列保留桶内最新 total_bytes 5500
	if netStat.Speed != 200 {
		t.Fatalf("expected avg network speed 200, got %d", netStat.Speed)
	}
	if netStat.TotalBytes != 5500 {
		t.Fatalf("expected global network_download latest total_bytes 5500, got %d", netStat.TotalBytes)
	}
}

func TestQueryMemoryStatsKeepsFlatStatsForCompatibility(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()
	timestamp := int64(3_000)

	err := store.SaveMemoryStats(ctx, []*MemoryStat{
		{Timestamp: timestamp, Category: MemoryCategorySelf, RSS: 100, VMS: 200},
		{Timestamp: timestamp, Category: MemoryCategoryTotal, RSS: 300, VMS: 400},
	})
	if err != nil {
		t.Fatalf("save memory stats failed: %v", err)
	}

	resp, err := store.QueryMemoryStats(ctx, MemoryStatsQuery{
		StartTime: timestamp,
		EndTime:   timestamp,
	})
	if err != nil {
		t.Fatalf("query memory stats failed: %v", err)
	}

	if len(resp.GroupedStats) != 2 {
		t.Fatalf("expected 2 grouped categories, got %d", len(resp.GroupedStats))
	}
	if _, exists := resp.GroupedStats[MemoryCategorySelf]; !exists {
		t.Fatal("expected self category in grouped stats")
	}
	if len(resp.Stats) != 2 {
		t.Fatalf("expected 2 flat stats for compatibility, got %d", len(resp.Stats))
	}
}

func TestQueryMemoryStatsDownsampleAggregatesBuckets(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()

	err := store.SaveMemoryStats(ctx, []*MemoryStat{
		{Timestamp: 0, Category: MemoryCategorySelf, RSS: 100, VMS: 200, Alloc: 50, Sys: 80, NumGC: 3, NumGoroutine: 10},
		{Timestamp: 5000, Category: MemoryCategorySelf, RSS: 300, VMS: 400, Alloc: 150, Sys: 120, NumGC: 7, NumGoroutine: 20},
		{Timestamp: 60000, Category: MemoryCategorySelf, RSS: 500, VMS: 600, Alloc: 250, Sys: 220, NumGC: 9, NumGoroutine: 30},
		{Timestamp: 0, Category: MemoryCategoryTotal, RSS: 400, VMS: 800},
		{Timestamp: 5000, Category: MemoryCategoryTotal, RSS: 600, VMS: 1000},
	})
	if err != nil {
		t.Fatalf("save memory stats failed: %v", err)
	}

	resp, err := store.QueryMemoryStats(ctx, MemoryStatsQuery{
		StartTime:   0,
		EndTime:     60000,
		Aggregation: "minute",
	})
	if err != nil {
		t.Fatalf("query memory stats failed: %v", err)
	}

	if resp.AppliedAggregation != "minute" {
		t.Fatalf("expected applied_aggregation minute, got %q", resp.AppliedAggregation)
	}
	if resp.BucketMs != 60*1000 {
		t.Fatalf("expected bucket_ms 60000, got %d", resp.BucketMs)
	}
	if len(resp.Stats) != 3 {
		t.Fatalf("expected 3 downsampled memory stats, got %d", len(resp.Stats))
	}

	selfStats := resp.GroupedStats[MemoryCategorySelf]
	if len(selfStats) != 2 {
		t.Fatalf("expected 2 self buckets, got %d", len(selfStats))
	}
	if selfStats[0].Timestamp != 0 || selfStats[0].RSS != 200 || selfStats[0].VMS != 300 ||
		selfStats[0].Alloc != 100 || selfStats[0].Sys != 100 || selfStats[0].NumGC != 7 || selfStats[0].NumGoroutine != 15 {
		t.Fatalf("unexpected first self bucket: %+v", selfStats[0])
	}
	if selfStats[1].Timestamp != 60000 || selfStats[1].RSS != 500 || selfStats[1].NumGC != 9 || selfStats[1].NumGoroutine != 30 {
		t.Fatalf("unexpected second self bucket: %+v", selfStats[1])
	}

	totalStats := resp.GroupedStats[MemoryCategoryTotal]
	if len(totalStats) != 1 {
		t.Fatalf("expected 1 total bucket, got %d", len(totalStats))
	}
	if totalStats[0].Timestamp != 0 || totalStats[0].RSS != 500 || totalStats[0].VMS != 900 {
		t.Fatalf("unexpected total bucket: %+v", totalStats[0])
	}
}

func newTestSQLiteStore(t *testing.T) *SQLiteStore {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "iostats.db")
	store, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("create sqlite store failed: %v", err)
	}

	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Fatalf("close sqlite store failed: %v", err)
		}
	})

	return store
}

func TestBuildDownsamplePlanRawShortRange(t *testing.T) {
	// 短时间范围 + raw 请求：应返回 raw（无需聚合）
	plan := buildDownsamplePlan(0, 60*1000, "raw")
	if plan.applied != "raw" {
		t.Fatalf("expected raw for short range, got %q", plan.applied)
	}
	if plan.bucketMs != 0 {
		t.Fatalf("expected zero bucket for raw short range, got %d", plan.bucketMs)
	}
}

func TestBuildDownsamplePlanMinuteRequest(t *testing.T) {
	// minute 请求 + 短范围：应用 minute 聚合
	plan := buildDownsamplePlan(0, 60*60*1000, "minute")
	if plan.applied != "minute" {
		t.Fatalf("expected minute, got %q", plan.applied)
	}
	if plan.bucketMs != 60*1000 {
		t.Fatalf("expected 60000ms bucket, got %d", plan.bucketMs)
	}
}

func TestBuildDownsamplePlanAutoOverridesMinute(t *testing.T) {
	// 超长时间范围 + minute 请求：auto 应覆盖 minute
	plan := buildDownsamplePlan(0, 30*24*60*60*1000, "minute")
	if plan.applied != "auto" {
		t.Fatalf("expected auto to override minute for very long range, got %q", plan.applied)
	}
	if plan.bucketMs <= 60*1000 {
		t.Fatalf("expected bucket larger than minute, got %d", plan.bucketMs)
	}
}

func TestNormalizeAggregation(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"", "auto"},
		{"auto", "auto"},
		{"AUTO", "auto"},
		{"raw", "raw"},
		{"none", "raw"},
		{"minute", "minute"},
		{"hour", "hour"},
		{"invalid", "auto"},
		{"  auto  ", "auto"},
	}
	for _, tt := range tests {
		got := normalizeAggregation(tt.input)
		if got != tt.expected {
			t.Errorf("normalizeAggregation(%q) = %q, want %q", tt.input, got, tt.expected)
		}
	}
}

func TestQueryIOStatsLiveFiltered(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()
	timestamp := int64(4_000)

	err := store.SaveIOStats(ctx, []*IOStat{
		{Timestamp: timestamp, StatType: StatTypeDiskRecordWrite, LiveID: "live-a", Platform: "bili", Speed: 10, TotalBytes: 100},
		{Timestamp: timestamp, StatType: StatTypeDiskRecordWrite, LiveID: "live-b", Platform: "bili", Speed: 20, TotalBytes: 200},
		{Timestamp: timestamp, StatType: StatTypeDiskRecordWrite, LiveID: "", Platform: "", Speed: 30, TotalBytes: 300},
	})
	if err != nil {
		t.Fatalf("save io stats failed: %v", err)
	}

	resp, err := store.QueryIOStats(ctx, IOStatsQuery{
		StartTime: timestamp,
		EndTime:   timestamp,
		StatTypes: []StatType{StatTypeDiskRecordWrite},
		LiveID:    "live-a",
	})
	if err != nil {
		t.Fatalf("query io stats failed: %v", err)
	}

	if len(resp.Stats) != 1 {
		t.Fatalf("expected 1 point for live-a, got %d", len(resp.Stats))
	}
	if resp.Stats[0].Speed != 10 {
		t.Fatalf("expected speed 10, got %d", resp.Stats[0].Speed)
	}
	if resp.Stats[0].LiveID != "live-a" {
		t.Fatalf("expected live_id live-a, got %q", resp.Stats[0].LiveID)
	}
}

func TestQueryIOStatsDownsampleMergesBuckets(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()

	// 写入同一分钟内的多个数据点（间隔 5s）
	err := store.SaveIOStats(ctx, []*IOStat{
		{Timestamp: 0, StatType: StatTypeNetworkDownload, Speed: 100},
		{Timestamp: 5000, StatType: StatTypeNetworkDownload, Speed: 200},
		{Timestamp: 10000, StatType: StatTypeNetworkDownload, Speed: 300},
		{Timestamp: 55000, StatType: StatTypeNetworkDownload, Speed: 400},
	})
	if err != nil {
		t.Fatalf("save io stats failed: %v", err)
	}

	resp, err := store.QueryIOStats(ctx, IOStatsQuery{
		StartTime:   0,
		EndTime:     55000,
		StatTypes:   []StatType{StatTypeNetworkDownload},
		Aggregation: "minute",
	})
	if err != nil {
		t.Fatalf("query io stats failed: %v", err)
	}

	// 4 个点在 0~55000 范围内，minute bucket = 60000ms，应合并为 1 个桶
	if len(resp.Stats) != 1 {
		t.Fatalf("expected 1 bucket, got %d", len(resp.Stats))
	}
	// AVG(100, 200, 300, 400) = 250
	if resp.Stats[0].Speed != 250 {
		t.Fatalf("expected avg speed 250, got %d", resp.Stats[0].Speed)
	}
	if resp.AppliedAggregation != "minute" {
		t.Fatalf("expected applied_aggregation minute, got %q", resp.AppliedAggregation)
	}
}

func TestQueryIOStatsDownsampleKeepsLatestTotalBytes(t *testing.T) {
	store := newTestSQLiteStore(t)
	ctx := context.Background()

	err := store.SaveIOStats(ctx, []*IOStat{
		{Timestamp: 0, StatType: StatTypeDiskRecordWrite, LiveID: "live-a", Platform: "bili", Speed: 100, TotalBytes: 900},
		{Timestamp: 5000, StatType: StatTypeDiskRecordWrite, LiveID: "live-a", Platform: "bili", Speed: 50, TotalBytes: 50},
	})
	if err != nil {
		t.Fatalf("save io stats failed: %v", err)
	}

	resp, err := store.QueryIOStats(ctx, IOStatsQuery{
		StartTime:   0,
		EndTime:     5000,
		StatTypes:   []StatType{StatTypeDiskRecordWrite},
		LiveID:      "live-a",
		Aggregation: "minute",
	})
	if err != nil {
		t.Fatalf("query io stats failed: %v", err)
	}

	if len(resp.Stats) != 1 {
		t.Fatalf("expected 1 bucket, got %d", len(resp.Stats))
	}
	if resp.Stats[0].TotalBytes != 50 {
		t.Fatalf("expected latest total_bytes 50, got %d", resp.Stats[0].TotalBytes)
	}
}

func TestNewSQLiteStoreRebuildsDirtyDatabase(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "iostats.db")
	store, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("create sqlite store failed: %v", err)
	}

	ctx := context.Background()
	err = store.SaveIOStats(ctx, []*IOStat{
		{Timestamp: 1_000, StatType: StatTypeNetworkDownload, Speed: 123, TotalBytes: 456},
	})
	if err != nil {
		t.Fatalf("save io stats failed: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close sqlite store failed: %v", err)
	}

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite failed: %v", err)
	}
	_, err = rawDB.Exec(`UPDATE schema_migrations SET dirty = 1`)
	if err != nil {
		rawDB.Close()
		t.Fatalf("mark dirty failed: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw sqlite failed: %v", err)
	}

	store, err = NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("reopen sqlite store failed: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Fatalf("close sqlite store failed: %v", err)
		}
	}()

	resp, err := store.QueryIOStats(ctx, IOStatsQuery{
		StartTime: 0,
		EndTime:   10_000,
		StatTypes: []StatType{StatTypeNetworkDownload},
	})
	if err != nil {
		t.Fatalf("query io stats failed: %v", err)
	}
	if len(resp.Stats) != 0 {
		t.Fatalf("expected rebuilt database to be empty, got %d points", len(resp.Stats))
	}

	matches, err := filepath.Glob(dbPath + ".dirty-*")
	if err != nil {
		t.Fatalf("glob dirty archive failed: %v", err)
	}
	if len(matches) == 0 {
		t.Fatal("expected dirty database archive to be created")
	}
}

func TestSplitGlobalStatTypesEmpty(t *testing.T) {
	globalOnly, aggregated := splitGlobalStatTypes(nil)
	// 空列表应 fallback 到所有可查询类型
	if len(globalOnly) == 0 && len(aggregated) == 0 {
		t.Fatal("expected non-empty results when passing nil stat types")
	}
	// network_download 与 disk_system_io 均应在 globalOnly 中
	expectedGlobal := map[StatType]bool{
		StatTypeNetworkDownload: false,
		StatTypeDiskSystemIO:    false,
	}
	for _, st := range globalOnly {
		if _, ok := expectedGlobal[st]; ok {
			expectedGlobal[st] = true
		}
	}
	for st, found := range expectedGlobal {
		if !found {
			t.Fatalf("expected %s in globalOnly types", st)
		}
	}
}

func TestQuarantineSQLiteFilesMovesSidecarsBeforeMainDB(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "iostats.db")
	allFiles := []string{
		dbPath,
		dbPath + "-wal",
		dbPath + "-shm",
		dbPath + "-journal",
	}
	for _, f := range allFiles {
		if err := os.WriteFile(f, []byte("data"), 0644); err != nil {
			t.Fatalf("write %s failed: %v", f, err)
		}
	}

	var renameOrder []string
	archivedPath, err := quarantineSQLiteFilesWithRenamer(dbPath, func(oldpath, newpath string) error {
		renameOrder = append(renameOrder, oldpath)
		return os.Rename(oldpath, newpath)
	})
	if err != nil {
		t.Fatalf("quarantineSQLiteFilesWithRenamer failed: %v", err)
	}

	wantOrder := []string{
		dbPath + "-wal",
		dbPath + "-shm",
		dbPath + "-journal",
		dbPath,
	}
	if !reflect.DeepEqual(renameOrder, wantOrder) {
		t.Fatalf("unexpected rename order: got %v, want %v", renameOrder, wantOrder)
	}
	if !strings.HasPrefix(archivedPath, dbPath+".dirty-") {
		t.Fatalf("unexpected archivedPath: %q", archivedPath)
	}
	for _, f := range allFiles {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Fatalf("expected original file %s to be moved, stat err=%v", f, err)
		}
		matches, err := filepath.Glob(f + ".dirty-*")
		if err != nil || len(matches) != 1 {
			t.Fatalf("expected 1 archived file for %s, got %v (err=%v)", f, matches, err)
		}
	}
}

func TestQuarantineSQLiteFilesRollsBackOnRenameFailure(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "iostats.db")
	allFiles := []string{
		dbPath,
		dbPath + "-wal",
		dbPath + "-shm",
		dbPath + "-journal",
	}
	for _, f := range allFiles {
		if err := os.WriteFile(f, []byte("data-"+filepath.Base(f)), 0644); err != nil {
			t.Fatalf("write %s failed: %v", f, err)
		}
	}

	injectedErr := errors.New("simulated rename failure")
	_, err := quarantineSQLiteFilesWithRenamer(dbPath, func(oldpath, newpath string) error {
		if oldpath == dbPath+"-shm" {
			return injectedErr
		}
		return os.Rename(oldpath, newpath)
	})
	if !errors.Is(err, injectedErr) {
		t.Fatalf("expected injected error, got %v", err)
	}

	// 之前已隔离的 -wal 应被回滚回原路径，且所有原文件保持完好
	for _, f := range allFiles {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("expected %s to remain after rollback, got err=%v", f, err)
		}
		matches, err := filepath.Glob(f + ".dirty-*")
		if err != nil || len(matches) != 0 {
			t.Fatalf("expected no dirty archive left for %s after rollback, got %v (err=%v)", f, matches, err)
		}
	}
}

func TestOpenSQLiteDBSetsWALAndBusyTimeout(t *testing.T) {
	store := newTestSQLiteStore(t)

	var journalMode string
	if err := store.db.QueryRow("PRAGMA journal_mode;").Scan(&journalMode); err != nil {
		t.Fatalf("query journal_mode failed: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("expected journal_mode=wal, got %q", journalMode)
	}

	var busyTimeout int
	if err := store.db.QueryRow("PRAGMA busy_timeout;").Scan(&busyTimeout); err != nil {
		t.Fatalf("query busy_timeout failed: %v", err)
	}
	if busyTimeout != 5000 {
		t.Fatalf("expected busy_timeout=5000, got %d", busyTimeout)
	}

	// reopenDB 后应继续保留 WAL 与 busy_timeout 设置
	if err := store.reopenDB(); err != nil {
		t.Fatalf("reopenDB failed: %v", err)
	}
	if err := store.db.QueryRow("PRAGMA busy_timeout;").Scan(&busyTimeout); err != nil {
		t.Fatalf("query busy_timeout after reopen failed: %v", err)
	}
	if busyTimeout != 5000 {
		t.Fatalf("expected busy_timeout=5000 after reopen, got %d", busyTimeout)
	}
}
