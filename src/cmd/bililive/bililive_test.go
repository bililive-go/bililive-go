package main

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/instance"
	"github.com/bililive-go/bililive-go/src/interfaces"
	"github.com/bililive-go/bililive-go/src/listeners"
	"github.com/bililive-go/bililive-go/src/live"
	"github.com/bililive-go/bililive-go/src/pkg/events"
	"github.com/bililive-go/bililive-go/src/pkg/simplecache"
	"github.com/bililive-go/bililive-go/src/recorders"
)

func setupStartupLifecycleTest(t *testing.T, cfg *configs.Config) (context.Context, context.CancelFunc, *instance.Instance, listeners.Manager, recorders.Manager, *interfaces.Logger) {
	t.Helper()

	oldCfg := configs.GetCurrentConfig()
	configs.SetCurrentConfig(cfg)
	t.Cleanup(func() {
		configs.SetCurrentConfig(oldCfg)
	})

	// 阻止测试期间 WrappedLive 触发真实平台 HTTP 请求
	live.SetPlatformReadinessChecker(func(string) (bool, string) {
		return false, "单元测试隔离外部网络"
	})
	t.Cleanup(func() {
		live.SetPlatformReadinessChecker(nil)
	})

	baseLogger := logrus.New()
	baseLogger.SetOutput(io.Discard)
	logger := &interfaces.Logger{Logger: baseLogger}

	inst := &instance.Instance{
		Cache: simplecache.New[live.Live, *live.Info](),
	}
	rootCtx, cancel := context.WithCancel(context.Background())
	ctx := context.WithValue(rootCtx, instance.Key, inst)
	inst.Ctx = ctx
	t.Cleanup(cancel)

	events.NewDispatcher(ctx)
	lm := listeners.NewManager(ctx)
	rm := recorders.NewManager(ctx)
	require.NoError(t, lm.Start(ctx))
	require.NoError(t, rm.Start(ctx))

	return ctx, cancel, inst, lm, rm, logger
}

func waitForWaitGroup(t *testing.T, inst *instance.Instance) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		inst.WaitGroup.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("等待主进程 WaitGroup 释放超时")
	}
}

func TestShouldExitWithoutBlocking(t *testing.T) {
	assert.True(t, shouldExitWithoutBlocking(nil, 0))
	assert.True(t, shouldExitWithoutBlocking(&configs.Config{RPC: configs.RPC{Enable: false}}, 0))
	assert.False(t, shouldExitWithoutBlocking(&configs.Config{RPC: configs.RPC{Enable: false}}, 1))
	assert.False(t, shouldExitWithoutBlocking(&configs.Config{RPC: configs.RPC{Enable: true}}, 0))
	assert.False(t, shouldExitWithoutBlocking(&configs.Config{RPC: configs.RPC{Enable: true}}, 1))
}

func TestRPCDisabledWithValidListeningRoomBlocksUntilShutdown(t *testing.T) {
	cfg := configs.NewConfig()
	cfg.RPC.Enable = false
	cfg.LiveRooms = []configs.LiveRoom{
		{Url: "https://live.bilibili.com/1", IsListening: true},
	}

	ctx, cancel, inst, lm, rm, logger := setupStartupLifecycleTest(t, cfg)
	result := initConfiguredLiveRooms(ctx, inst, cfg, lm, nil, logger, nil)

	assert.Equal(t, 1, inst.Lives.Len())
	assert.Equal(t, 1, result.startedListeners)
	assert.False(t, shouldExitWithoutBlocking(cfg, result.startedListeners))

	// 确定性验证 listener 与 recorder manager 均已向主 WaitGroup 注册（计数至少为 2）
	inst.WaitGroup.Add(-2)
	inst.WaitGroup.Add(2)

	waitDone := make(chan struct{})
	go func() {
		inst.WaitGroup.Wait()
		close(waitDone)
	}()

	cancel()
	lm.Close(ctx)
	rm.Close(ctx)

	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("关闭管理器后主进程 WaitGroup 未解除阻塞")
	}
}

func TestRPCDisabledWithAllNonListeningRoomsExitsNaturally(t *testing.T) {
	cfg := configs.NewConfig()
	cfg.RPC.Enable = false
	cfg.LiveRooms = []configs.LiveRoom{
		{Url: "https://live.bilibili.com/1", IsListening: false},
	}

	ctx, cancel, inst, lm, rm, logger := setupStartupLifecycleTest(t, cfg)
	result := initConfiguredLiveRooms(ctx, inst, cfg, lm, nil, logger, nil)

	assert.Equal(t, 1, inst.Lives.Len())
	assert.Equal(t, 0, result.startedListeners)
	assert.Len(t, result.nonListeningRooms, 1)
	assert.True(t, shouldExitWithoutBlocking(cfg, result.startedListeners))

	cancel()
	assert.NotPanics(t, func() {
		lm.Close(ctx)
		rm.Close(ctx)
	})
	waitForWaitGroup(t, inst)
}

func TestRPCDisabledWithAllInvalidURLRoomsExitsNaturally(t *testing.T) {
	cfg := configs.NewConfig()
	cfg.RPC.Enable = false
	cfg.LiveRooms = []configs.LiveRoom{
		{Url: "https://unsupported.invalid/123", IsListening: true},
		{Url: "://invalid-url", IsListening: true},
	}

	ctx, cancel, inst, lm, rm, logger := setupStartupLifecycleTest(t, cfg)
	result := initConfiguredLiveRooms(ctx, inst, cfg, lm, nil, logger, nil)

	assert.Equal(t, 0, inst.Lives.Len())
	assert.Equal(t, 0, result.startedListeners)
	assert.True(t, shouldExitWithoutBlocking(cfg, result.startedListeners))

	// 所有监听房间均初始化失败时，主动关闭应安全撤销预登记的 WaitGroup 计数并自然退出
	cancel()
	assert.NotPanics(t, func() {
		lm.Close(ctx)
		rm.Close(ctx)
		lm.Close(ctx)
		rm.Close(ctx)
	})
	waitForWaitGroup(t, inst)
}

func TestRPCDisabledWithInvalidListeningAndValidNonListeningRoomsExitsNaturally(t *testing.T) {
	cfg := configs.NewConfig()
	cfg.RPC.Enable = false
	cfg.LiveRooms = []configs.LiveRoom{
		{Url: "https://unsupported.invalid/123", IsListening: true},
		{Url: "https://live.bilibili.com/1", IsListening: false},
	}

	ctx, cancel, inst, lm, rm, logger := setupStartupLifecycleTest(t, cfg)
	result := initConfiguredLiveRooms(ctx, inst, cfg, lm, nil, logger, nil)

	assert.Equal(t, 1, inst.Lives.Len())
	assert.Equal(t, 0, result.startedListeners)
	assert.Len(t, result.nonListeningRooms, 1)
	assert.True(t, shouldExitWithoutBlocking(cfg, result.startedListeners))

	cancel()
	assert.NotPanics(t, func() {
		lm.Close(ctx)
		rm.Close(ctx)
	})
	waitForWaitGroup(t, inst)
}

func TestRPCEnabledWithAllInvalidURLRoomsKeepsBlocking(t *testing.T) {
	cfg := configs.NewConfig()
	cfg.RPC.Enable = true
	cfg.LiveRooms = []configs.LiveRoom{
		{Url: "https://unsupported.invalid/123", IsListening: true},
	}

	ctx, cancel, inst, lm, rm, logger := setupStartupLifecycleTest(t, cfg)
	result := initConfiguredLiveRooms(ctx, inst, cfg, lm, nil, logger, nil)

	assert.Equal(t, 0, inst.Lives.Len())
	assert.Equal(t, 0, result.startedListeners)
	assert.False(t, shouldExitWithoutBlocking(cfg, result.startedListeners))

	inst.WaitGroup.Add(-2)
	inst.WaitGroup.Add(2)

	cancel()
	lm.Close(ctx)
	rm.Close(ctx)
	waitForWaitGroup(t, inst)
}
