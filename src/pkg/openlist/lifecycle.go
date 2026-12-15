package openlist

import (
	"context"

	"github.com/bililive-go/bililive-go/src/configs"
	bilisentry "github.com/bililive-go/bililive-go/src/pkg/sentry"
	"github.com/sirupsen/logrus"
)

// Run 按最新配置串行切换实例。启动期间仍能接收变更，旧实例释放端口和代理后再启动下一个。
func Run(ctx context.Context, updates <-chan struct{}) {
	var mgr *Manager
	var cancel context.CancelFunc
	var started <-chan error
	var done <-chan struct{}

	stop := func() {
		if mgr == nil {
			return
		}
		ClearGlobalManagerIf(mgr)
		cancel()
		if started != nil {
			<-started
			started = nil
		}
		mgr.Stop()
		mgr = nil
		done = nil
	}
	defer stop()

	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-updates:
			if !ok {
				return
			}
			if mgr.MatchesConfig(configs.GetCurrentConfig()) {
				continue
			}
		case err, ok := <-started:
			started = nil
			if !ok || err != nil {
				if err != nil && ctx.Err() == nil {
					logrus.WithError(err).Error("启动 OpenList 失败，云上传功能将不可用")
				}
				stop()
				continue
			}
			// 启动和配置通知可能同时完成，发布前重新检查一次目标。
			if ctx.Err() == nil && mgr.MatchesConfig(configs.GetCurrentConfig()) {
				done = mgr.done
				SetGlobalManager(mgr)
				continue
			}
		case <-done:
			stop()
			continue
		}

		stop()
		cfg := configs.GetCurrentConfig()
		if ctx.Err() == nil && cfg != nil && cfg.OnRecordFinished.CloudUpload.Enable {
			mgr = NewManagerFromConfig(cfg)
			cancel, started = mgr.startAsync(ctx)
		}
	}
}

func (m *Manager) startAsync(ctx context.Context) (context.CancelFunc, <-chan error) {
	ctx, cancel := context.WithCancel(ctx)
	started := make(chan error, 1)
	bilisentry.Go(func() {
		defer close(started)
		started <- m.Start(ctx)
	})
	return cancel, started
}
