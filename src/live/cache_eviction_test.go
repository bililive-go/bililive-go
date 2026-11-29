package live

import (
	"context"
	"errors"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/pkg/livelogger"
	"github.com/bililive-go/bililive-go/src/pkg/simplecache"
	"github.com/bililive-go/bililive-go/src/types"
)

type handoverMockLive struct {
	Live
	rawURL    string
	liveID    types.LiveID
	opts      *Options
	logger    *livelogger.LiveLogger
	onGetInfo func()
}

func (m *handoverMockLive) GetLiveId() types.LiveID           { return m.liveID }
func (m *handoverMockLive) GetRawUrl() string                 { return m.rawURL }
func (m *handoverMockLive) GetPlatformCNName() string         { return "测试平台" }
func (m *handoverMockLive) GetOptions() *Options              { return m.opts }
func (m *handoverMockLive) GetLogger() *livelogger.LiveLogger { return m.logger }
func (m *handoverMockLive) GetInfo() (*Info, error) {
	if m.onGetInfo != nil {
		m.onGetInfo()
	}
	return &Info{Live: m, HostName: "新主播", RoomName: "新房间", Status: true}, nil
}

// TestWrappedLiveEvictCachePreventsReinsertAfterHandover 验证初始化交接期间在 GetInfo 内部
// 同步调用 EvictCache 后，外层 WrappedLive.GetInfo 返回时不会把已废弃的旧包装器重新写回缓存。
func TestWrappedLiveEvictCachePreventsReinsertAfterHandover(t *testing.T) {
	cache := simplecache.New[Live, *Info]()
	inner := &handoverMockLive{
		rawURL: "https://live.bilibili.com/10001",
		liveID: types.LiveID("live-handover-10001"),
		opts:   MustNewOptions(),
		logger: livelogger.New(1024, nil),
	}
	wrapped := NewWrappedLive(context.Background(), inner, cache).(*WrappedLive)
	defer wrapped.Close()

	// 先写入一条初始占位缓存
	cache.Set(wrapped, &Info{Live: wrapped, HostName: "旧占位", Initializing: true})
	require.True(t, cache.Has(wrapped))

	// 模拟 InitializingLive.GetInfo 在返回前同步派发初始化完成回调并驱逐旧包装器缓存
	inner.onGetInfo = func() {
		wrapped.EvictCache()
	}

	info, err := wrapped.GetInfo()
	require.NoError(t, err)
	require.NotNil(t, info)

	assert.False(t, cache.Has(wrapped), "交接驱逐后，旧 WrappedLive 不得重新写回缓存")
	assert.Equal(t, 0, cache.Len(), "缓存中不应残留已驱逐的旧包装器条目")

	// 后续 updateCachedInfo 也应为空操作
	wrapped.updateCachedInfo(func(i *Info) {
		i.HostName = "不应写回"
	})
	assert.False(t, cache.Has(wrapped))
}

type flakyInitLive struct {
	Live
	rawURL   string
	liveID   types.LiveID
	opts     *Options
	logger   *livelogger.LiveLogger
	attempts atomic.Int32
	failTill int32
}

func (f *flakyInitLive) GetLiveId() types.LiveID           { return f.liveID }
func (f *flakyInitLive) GetRawUrl() string                 { return f.rawURL }
func (f *flakyInitLive) GetPlatformCNName() string         { return "测试平台" }
func (f *flakyInitLive) GetOptions() *Options              { return f.opts }
func (f *flakyInitLive) GetLogger() *livelogger.LiveLogger { return f.logger }
func (f *flakyInitLive) UpdateLiveOptionsbyConfig(context.Context, *configs.LiveRoom) error {
	return nil
}
func (f *flakyInitLive) GetInfo() (*Info, error) {
	if f.attempts.Add(1) <= f.failTill {
		return nil, errors.New("平台暂不可用")
	}
	return &Info{Live: f, HostName: "恢复后主播", RoomName: "恢复后房间", Status: true}, nil
}

type flakyBuilder struct {
	live *flakyInitLive
}

func (b *flakyBuilder) Build(*url.URL) (Live, error) {
	return b.live, nil
}

type testInitializingLive struct {
	Live
	original Live
}

func (t *testInitializingLive) GetInfo() (*Info, error) {
	info, err := t.original.GetInfo()
	if err != nil {
		return &Info{
			Live:         t,
			RoomName:     t.original.GetRawUrl(),
			Initializing: true,
			LastError:    err.Error(),
		}, nil
	}
	return info, nil
}

func (t *testInitializingLive) UpdateLiveOptionsbyConfig(ctx context.Context, room *configs.LiveRoom) error {
	return t.original.UpdateLiveOptionsbyConfig(ctx, room)
}

type testInitializingBuilder struct{}

func (b *testInitializingBuilder) Build(original Live, _ *url.URL) (Live, error) {
	return &testInitializingLive{Live: original, original: original}, nil
}

// TestNewFallbackDoesNotLeakInnerWrappedLiveCache 验证 live.New() 首次三次请求失败降级到
// InitializingLive 后，不会保留双层 WrappedLive；平台恢复并删除房间清理外层后，缓存中不应有任何残留条目。
func TestNewFallbackDoesNotLeakInnerWrappedLiveCache(t *testing.T) {
	const testHost = "fallback-cache-test.example.invalid"

	prevBuilder, hadBuilder := m[testHost]
	prevInitBuilder := InitializingLiveBuilderInstance
	prevRetryDelay := newLiveRetryDelay
	t.Cleanup(func() {
		if hadBuilder {
			m[testHost] = prevBuilder
		} else {
			delete(m, testHost)
		}
		InitializingLiveBuilderInstance = prevInitBuilder
		newLiveRetryDelay = prevRetryDelay
	})

	newLiveRetryDelay = 0
	flaky := &flakyInitLive{
		rawURL:   "https://" + testHost + "/room/42",
		liveID:   types.LiveID("fallback-42"),
		opts:     MustNewOptions(),
		logger:   livelogger.New(1024, nil),
		failTill: 4, // 前 3 次重试 + 降级后的首次占位请求失败，第 5 次起恢复成功
	}
	Register(testHost, &flakyBuilder{live: flaky})
	InitializingLiveBuilderInstance = &testInitializingBuilder{}

	cache := simplecache.New[Live, *Info]()
	room := &configs.LiveRoom{Url: flaky.rawURL}

	created, err := New(context.Background(), room, cache)
	require.NoError(t, err)
	defer created.Close()

	outer, ok := created.(*WrappedLive)
	require.True(t, ok, "New 返回值应为 *WrappedLive")
	initLive, ok := outer.Live.(*testInitializingLive)
	require.True(t, ok, "降级路径应包装 InitializingLive")
	_, innerIsWrapped := initLive.original.(*WrappedLive)
	assert.False(t, innerIsWrapped, "InitializingLive 内部不应再嵌套一层 WrappedLive")

	assert.Equal(t, 1, cache.Len(), "降级初始化后缓存应仅含外层包装器 1 条记录")
	assert.True(t, cache.Has(created))

	// 模拟平台恢复后并发触发 GetInfo()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			info, getErr := created.GetInfo()
			assert.NoError(t, getErr)
			assert.NotNil(t, info)
		}()
	}
	wg.Wait()

	assert.Equal(t, 1, cache.Len(), "平台恢复后缓存仍应仅含外层 1 条记录，无内层键泄漏")
	assert.True(t, cache.Has(created))

	// 模拟删除房间清理缓存
	EvictLiveCache(cache, created)
	assert.Equal(t, 0, cache.Len(), "清理外层后缓存应完全清空")
	assert.False(t, cache.Has(created))

	// 驱逐后即使再触发 GetInfo 也不得重新写入缓存
	_, err = created.GetInfo()
	require.NoError(t, err)
	assert.Equal(t, 0, cache.Len(), "驱逐后再次 GetInfo 不得回写缓存")
}

// TestWrappedLiveEvictCacheCascadesToNestedWrapper 验证防御性嵌套场景下，
// 对外层 WrappedLive 调用 EvictLiveCache 也会级联清理并禁用内层 WrappedLive。
func TestWrappedLiveEvictCacheCascadesToNestedWrapper(t *testing.T) {
	cache := simplecache.New[Live, *Info]()
	base := &handoverMockLive{
		rawURL: "https://live.bilibili.com/10002",
		liveID: types.LiveID("live-nested-10002"),
		opts:   MustNewOptions(),
		logger: livelogger.New(1024, nil),
	}
	inner := NewWrappedLive(context.Background(), base, cache).(*WrappedLive)
	defer inner.Close()
	outer := NewWrappedLive(context.Background(), inner, cache).(*WrappedLive)
	defer outer.Close()

	_, err := outer.GetInfo()
	require.NoError(t, err)
	require.Equal(t, 2, cache.Len())

	EvictLiveCache(cache, outer)
	assert.Equal(t, 0, cache.Len(), "级联驱逐应同时清空内外层缓存")

	_, err = inner.GetInfo()
	require.NoError(t, err)
	_, err = outer.GetInfo()
	require.NoError(t, err)
	assert.Equal(t, 0, cache.Len(), "级联驱逐后内外层均不得再次写回缓存")
}

// TestEvictLiveCacheRemovesFromExternalCacheEvenWhenInnerCacheDiffers 验证当 WrappedLive
// 内部 cache 为 nil 或指向另一缓存实例时，EvictLiveCache 仍会从外部传入的 cache 中移除该条目。
func TestEvictLiveCacheRemovesFromExternalCacheEvenWhenInnerCacheDiffers(t *testing.T) {
	externalCache := simplecache.New[Live, *Info]()
	base := &handoverMockLive{
		rawURL: "https://live.bilibili.com/10003",
		liveID: types.LiveID("live-external-10003"),
		opts:   MustNewOptions(),
		logger: livelogger.New(1024, nil),
	}
	wrapped := NewWrappedLive(context.Background(), base, nil).(*WrappedLive)
	defer wrapped.Close()

	externalCache.Set(wrapped, &Info{Live: wrapped, HostName: "外部缓存主播"})
	require.True(t, externalCache.Has(wrapped))

	EvictLiveCache(externalCache, wrapped)
	assert.False(t, externalCache.Has(wrapped), "即使 WrappedLive 内部 cache 为 nil，也应从外部传入的 cache 中清除")
	assert.Equal(t, 0, externalCache.Len())
}

// TestWrappedLiveConcurrentCloseIsIdempotent 验证并发多次调用 WrappedLive.Close 不会触发 close(schedulerStop) panic。
func TestWrappedLiveConcurrentCloseIsIdempotent(t *testing.T) {
	base := &handoverMockLive{
		rawURL: "https://live.bilibili.com/10004",
		liveID: types.LiveID("live-close-10004"),
		opts:   MustNewOptions(),
		logger: livelogger.New(1024, nil),
	}
	wrapped := NewWrappedLive(context.Background(), base, simplecache.New[Live, *Info]())

	const goroutines = 32
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			<-start
			assert.NotPanics(t, func() {
				wrapped.Close()
			})
		}()
	}
	close(start)
	wg.Wait()
}

// TestIsHandedOffFromTracksInitializationLineage 验证初始化交接血缘匹配不会误命中独立新实例。
func TestIsHandedOffFromTracksInitializationLineage(t *testing.T) {
	base := &handoverMockLive{
		rawURL: "https://live.bilibili.com/10005",
		liveID: types.LiveID("live-lineage-10005"),
		opts:   MustNewOptions(),
		logger: livelogger.New(1024, nil),
	}
	initWrapped := NewWrappedLive(context.Background(), base, nil)
	defer initWrapped.Close()
	handedOff := NewWrappedLiveFrom(context.Background(), base, nil, initWrapped)
	defer handedOff.Close()
	readded := NewWrappedLive(context.Background(), base, nil)
	defer readded.Close()

	assert.True(t, IsHandedOffFrom(initWrapped, initWrapped))
	assert.True(t, IsHandedOffFrom(handedOff, initWrapped))
	assert.False(t, IsHandedOffFrom(readded, initWrapped))
	assert.False(t, IsHandedOffFrom(initWrapped, handedOff))
}
