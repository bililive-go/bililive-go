package danmaku

import (
	"context"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/recorders/danmaku/huya"
)

// HuyaDanmakuRecorder 将虎牙弹幕和礼物写入 ASS 并广播到实时面板。
type HuyaDanmakuRecorder struct {
	baseRecorder
	client *huya.Client
	cancel context.CancelFunc
	done   chan struct{}
}

func NewHuyaDanmakuRecorder(presenterUID, outputFile string, cfg configs.DanmakuConfig, logger *logrus.Entry) *HuyaDanmakuRecorder {
	r := &HuyaDanmakuRecorder{
		baseRecorder: baseRecorder{outputFile: outputFile, cfg: cfg, logger: logger},
		client:       huya.NewClient(presenterUID, logger),
	}
	r.client.OnDanmaku = func(username, content string, color int) {
		r.addDanmaku(time.Now(), username, content, color)
	}
	if cfg.RecordHuyaGift != nil && *cfg.RecordHuyaGift {
		r.client.OnGift = func(username, giftName string, num int) {
			r.addGift(time.Now(), username, giftName, num, 0, "")
		}
	}
	return r
}

// Start 在后台连接弹幕服务器，避免连接耗时推迟视频拉流。
func (r *HuyaDanmakuRecorder) Start(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.startAt = time.Now()
	w, err := NewAssWriter(r.outputFile, r.startAt, r.cfg, "Huya Danmaku")
	if err != nil {
		return err
	}
	ctx, r.cancel = context.WithCancel(ctx)
	r.done = make(chan struct{})
	r.assWriter = w
	r.count = 0
	r.running = true
	go func() {
		r.client.Run(ctx)
		r.mu.Lock()
		defer r.mu.Unlock()
		w.Close()
		r.assWriter = nil
		r.running = false
		close(r.done)
		r.logger.Infof("虎牙弹幕录制已停止，共录制 %d 条弹幕", r.count)
	}()
	return nil
}

// Stop 可能由停止录制和拉流结束并发调用，所有调用方都要等字幕文件关闭后才能开始后处理。
func (r *HuyaDanmakuRecorder) Stop() {
	r.mu.Lock()
	cancel, done := r.cancel, r.done
	r.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}
