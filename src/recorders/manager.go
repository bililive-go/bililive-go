package recorders

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/instance"
	"github.com/bililive-go/bililive-go/src/interfaces"
	"github.com/bililive-go/bililive-go/src/listeners"
	"github.com/bililive-go/bililive-go/src/live"
	"github.com/bililive-go/bililive-go/src/pkg/events"
	bilisentry "github.com/bililive-go/bililive-go/src/pkg/sentry"
	"github.com/bililive-go/bililive-go/src/types"
)

// BroadcastRecorderStatusFunc 是用于广播录制器状态的回调函数类型
type BroadcastRecorderStatusFunc func(liveId types.LiveID, status map[string]interface{})

// OnRecordingEndFunc 是录制结束时的回调函数类型
type OnRecordingEndFunc func(ctx context.Context)

// BroadcastDanmakuFunc 是用于广播弹幕消息的回调函数类型
type BroadcastDanmakuFunc func(liveId types.LiveID, msgType, username, content string, extra map[string]interface{})

var (
	// broadcastRecorderStatusFunc 全局广播函数，由 servers 包设置
	broadcastRecorderStatusFunc BroadcastRecorderStatusFunc
	// onRecordingEndFunc 录制结束时的回调函数，用于触发优雅更新检查
	onRecordingEndFunc OnRecordingEndFunc
	// broadcastDanmakuFunc 全局弹幕广播函数，由 servers 包设置
	broadcastDanmakuFunc BroadcastDanmakuFunc
)

// SetBroadcastRecorderStatusFunc 设置录制器状态广播函数
func SetBroadcastRecorderStatusFunc(fn BroadcastRecorderStatusFunc) {
	broadcastRecorderStatusFunc = fn
}

// SetOnRecordingEndFunc 设置录制结束回调函数
func SetOnRecordingEndFunc(fn OnRecordingEndFunc) {
	onRecordingEndFunc = fn
}

// SetBroadcastDanmakuFunc 设置弹幕广播函数
func SetBroadcastDanmakuFunc(fn BroadcastDanmakuFunc) {
	broadcastDanmakuFunc = fn
}

func NewManager(ctx context.Context) Manager {
	rm := &manager{
		savers:       make(map[types.LiveID]Recorder),
		statusStopCh: make(chan struct{}),
	}
	instance.GetInstance(ctx).RecorderManager = rm

	return rm
}

type Manager interface {
	interfaces.Module
	AddRecorder(ctx context.Context, live live.Live) error
	RemoveRecorder(ctx context.Context, liveId types.LiveID) error
	RestartRecorder(ctx context.Context, liveId live.Live) error
	GetRecorder(ctx context.Context, liveId types.LiveID) (Recorder, error)
	HasRecorder(ctx context.Context, liveId types.LiveID) bool
	// GetAllParserPIDs 获取所有活动录制器的 parser PID 列表
	GetAllParserPIDs() []int
	// GetRecorderStatus 获取指定直播间录制器的状态
	// 实现 iostats.RecorderStatusProvider 接口
	GetRecorderStatus(ctx context.Context, liveId types.LiveID) (map[string]interface{}, error)
	// GetActiveRecordingsCount 获取当前活跃的录制数量
	GetActiveRecordingsCount() int
	// WaitForNotifications 等待所有异步通知 goroutine 完成（关闭流程中使用）
	WaitForNotifications()
}

// for test
var (
	newRecorder = NewRecorder
)

type manager struct {
	lock              sync.RWMutex
	savers            map[types.LiveID]Recorder
	statusTicker      *time.Ticker
	statusStopCh      chan struct{}
	statusStopOnce    sync.Once
	statusWg          sync.WaitGroup // 用于等待广播 goroutine 退出
	notifyWg          sync.WaitGroup // 跟踪异步通知 goroutine（sendAccumulatedSummary），关闭时等待
	blocksMainProcess bool
	// restartingCount 追踪正在执行 CloseForRestart 的旧 recorder 数量。
	// RestartRecorder 在释放锁后才执行 oldRecorder.CloseForRestart()，
	// 此期间 map 中只有新 recorder，但旧 recorder 仍在收尾运行。
	// 如果此时 LiveEnd 删掉新 recorder，GetActiveRecordingsCount() 仅看 map
	// 会误判为"无活跃录制"导致优雅更新被提前触发。
	// 通过 restartingCount 将收尾中的旧 recorder 也计入活跃数量。
	restartingCount atomic.Int32
}

func shouldBlockMainProcess(cfg *configs.Config) bool {
	if cfg == nil {
		return false
	}
	if cfg.RPC.Enable {
		return true
	}
	for _, room := range cfg.LiveRooms {
		if room.IsListening {
			return true
		}
	}
	return false
}

func (m *manager) registryListener(ctx context.Context, ed events.Dispatcher) {
	ed.AddEventListener(listeners.LiveStart, events.NewEventListener(func(event *events.Event) {
		live := event.Object.(live.Live)

		// 如果房间配置为仅提醒模式，跳过自动录制
		if cfg := configs.GetCurrentConfig(); cfg != nil {
			if room, err := cfg.GetLiveRoomByUrl(live.GetRawUrl()); err == nil && room.NotifyOnly {
				live.GetLogger().Info("Room is notify-only, skipping auto-recording")
				return
			}
		}

		if err := m.AddRecorder(ctx, live); err != nil {
			live.GetLogger().Errorf("failed to add recorder, err: %v", err)
		}
	}))

	ed.AddEventListener(listeners.RoomNameChanged, events.NewEventListener(func(event *events.Event) {
		live := event.Object.(live.Live)
		if !m.HasRecorder(ctx, live.GetLiveId()) {
			return
		}
		if err := m.RestartRecorder(ctx, live); err != nil {
			live.GetLogger().Errorf("failed to cronRestart recorder, err: %v", err)
		}
	}))

	removeEvtListener := events.NewEventListener(func(event *events.Event) {
		live := event.Object.(live.Live)
		if !m.HasRecorder(ctx, live.GetLiveId()) {
			return
		}
		if err := m.RemoveRecorder(ctx, live.GetLiveId()); err != nil && !errors.Is(err, ErrRecorderNotExist) {
			live.GetLogger().Errorf("failed to remove recorder, err: %v", err)
		}
	})
	ed.AddEventListener(listeners.LiveEnd, removeEvtListener)
	ed.AddEventListener(listeners.ListenStop, removeEvtListener)
	// RecorderStopRequested 仅表示 recorder 自身遇到不可重试错误，需要被回收；
	// 它不具有 LiveEnd 的全局直播状态语义，避免错误结束仍在进行的直播会话。
	ed.AddEventListener(RecorderStopRequested, removeEvtListener)
}

func (m *manager) Start(ctx context.Context) error {
	inst := instance.GetInstance(ctx)
	m.lock.Lock()
	// manager 在直播间初始化前启动，因此先依据配置判断是否存在监听任务，
	// 不能使用此时仍为空的 Lives。若后续所有监听房间均初始化失败，会由启动流程主动关闭释放。
	if shouldBlockMainProcess(configs.GetCurrentConfig()) && !m.blocksMainProcess {
		m.blocksMainProcess = true
		inst.WaitGroup.Add(1)
	}
	m.lock.Unlock()
	m.registryListener(ctx, inst.EventDispatcher.(events.Dispatcher))

	// 启动定期广播录制器状态的 goroutine
	m.startStatusBroadcaster(ctx)

	return nil
}

func (m *manager) Close(ctx context.Context) {
	// 停止状态广播器（使用 sync.Once 保证重复关闭安全）
	m.statusStopOnce.Do(func() {
		if m.statusTicker != nil {
			m.statusTicker.Stop()
		}
		if m.statusStopCh != nil {
			close(m.statusStopCh)
			// 等待广播 goroutine 退出
			m.statusWg.Wait()
		}
	})

	m.lock.Lock()
	savers := make([]Recorder, 0, len(m.savers))
	for id, recorder := range m.savers {
		savers = append(savers, recorder)
		delete(m.savers, id)
	}
	shouldDone := m.blocksMainProcess
	m.blocksMainProcess = false
	m.lock.Unlock()
	for _, rec := range savers {
		rec.Close()
	}
	// 限时等待已启动且已停止的录制器完成收尾（例如将主动停止挽救的 FLV 持久化入队），
	// 避免应用关闭流程紧接着调用 PipelineManager.Close() 关闭数据库导致入队竞态失败。
	waitRecordersDone(savers, 5*time.Second)
	if shouldDone {
		instance.GetInstance(ctx).WaitGroup.Done()
	}
}

// waitRecordersDone 在指定超时上限内等待所有已启动且已停止的录制器退出 run()。
func waitRecordersDone(savers []Recorder, timeout time.Duration) {
	if len(savers) == 0 {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for _, rec := range savers {
		r, ok := rec.(*recorder)
		if !ok || r.done == nil || !r.started.Load() || !r.isUserStopped() {
			continue
		}
		select {
		case <-r.done:
		case <-timer.C:
			return
		}
	}
}

// WaitForNotifications 等待所有异步通知 goroutine 完成
// 应在 PipelineManager.Close 之后调用，确保所有 pipeline 回调触发的通知已完成
func (m *manager) WaitForNotifications() {
	m.notifyWg.Wait()
}

func (m *manager) AddRecorder(ctx context.Context, live live.Live) error {
	m.lock.Lock()
	defer m.lock.Unlock()
	return m.addRecorderLocked(ctx, live)
}

// addRecorderLocked 是 AddRecorder 的内部实现，调用者必须已持有 m.lock
func (m *manager) addRecorderLocked(ctx context.Context, live live.Live) error {
	if _, ok := m.savers[live.GetLiveId()]; ok {
		return ErrRecorderExist
	}
	rec, err := newRecorder(ctx, live)
	if err != nil {
		return err
	}
	// 设置通知 WaitGroup，使异步摘要发送 goroutine 可被关闭流程等待
	if recTyped, ok := rec.(*recorder); ok {
		recTyped.notifyWg = &m.notifyWg
	}
	m.savers[live.GetLiveId()] = rec

	if err := rec.Start(ctx); err != nil {
		// Start 失败时从 map 删除并异步 Close 新 recorder，防止泄漏/僵尸实例
		// 使用异步 Close 避免在持锁时执行耗时操作（如等待 ffmpeg 进程退出），
		// 防止长时间阻塞其他 manager 操作
		delete(m.savers, live.GetLiveId())
		bilisentry.Go(rec.Close)
		return err
	}
	cfg := configs.GetCurrentConfig()
	if cfg != nil {
		if maxDur := cfg.GetEffectiveConfigForRoom(live.GetRawUrl()).VideoSplitStrategies.MaxDuration; maxDur > 0 {
			bilisentry.GoWithContext(ctx, func(ctx context.Context) { m.cronRestart(ctx, live, rec) })
		}
	}
	return nil
}

func (m *manager) cronRestart(ctx context.Context, live live.Live, expected Recorder) {
	if ctx.Err() != nil {
		return
	}
	recorder, err := m.GetRecorder(ctx, live.GetLiveId())
	if err != nil || recorder != expected {
		return
	}
	cfg := configs.GetCurrentConfig()
	if cfg == nil {
		return
	}
	maxDuration := cfg.GetEffectiveConfigForRoom(live.GetRawUrl()).VideoSplitStrategies.MaxDuration
	if maxDuration <= 0 {
		return
	}
	if time.Since(recorder.StartTime()) < maxDuration {
		time.AfterFunc(time.Minute/4, func() {
			m.cronRestart(ctx, live, expected)
		})
		return
	}
	if err := m.restartRecorder(ctx, live, expected); err != nil {
		return
	}
}

func (m *manager) RestartRecorder(ctx context.Context, live live.Live) error {
	return m.restartRecorder(ctx, live, nil)
}

// expected 非空时，只重启启动该定时任务的录制器；比较和替换必须在同一把锁内。
func (m *manager) restartRecorder(ctx context.Context, live live.Live, expected Recorder) error {
	// 1. 在锁内完成 map 操作：取出旧 recorder，创建并放入新 recorder
	// 这样外部观察者（如 LiveEnd 事件处理器）始终能看到录制器存在，不会出现中间状态
	m.lock.Lock()
	if ctx.Err() != nil {
		m.lock.Unlock()
		return ctx.Err()
	}
	oldRecorder, ok := m.savers[live.GetLiveId()]
	if !ok {
		m.lock.Unlock()
		return ErrRecorderNotExist
	}
	if expected != nil && oldRecorder != expected {
		m.lock.Unlock()
		return nil
	}
	// 从 map 中移除旧 recorder 并立即添加新 recorder，保持锁贯穿整个替换操作
	delete(m.savers, live.GetLiveId())
	if err := m.addRecorderLocked(ctx, live); err != nil {
		// 添加新 recorder 失败，恢复旧 recorder 避免僵尸状态
		m.savers[live.GetLiveId()] = oldRecorder
		m.lock.Unlock()
		return err
	}
	newRec := m.savers[live.GetLiveId()]
	// 设置分段重启摘要屏障：阻止新 recorder 在 Pipeline 状态转移前发送摘要
	if newRecTyped, ok := newRec.(*recorder); ok {
		newRecTyped.transferWg = &sync.WaitGroup{}
		newRecTyped.transferWg.Add(1)
	}
	// restartingCount 必须在释放锁之前递增，否则 Unlock 到 Add(1) 之间
	// LiveEnd 可能移除新 recorder 并看到 restartingCount==0，
	// 导致 GetActiveRecordingsCount() 误判为"无活跃录制"触发优雅更新
	m.restartingCount.Add(1)
	m.lock.Unlock()

	// 2. 锁外执行耗时操作：关闭旧 recorder 并获取累积文件
	// restartingCount 保证 CloseForRestart 期间旧 recorder 仍被计入活跃数量
	defer func() {
		m.restartingCount.Add(-1)
		// 收尾完成后检查是否有等待中的优雅更新：
		// 如果 LiveEnd 在 CloseForRestart 期间移除了新 recorder，
		// 那次 CheckGracefulUpdate 会因 restartingCount>0 而跳过，
		// 此处递减后需要再触发一次检查，避免优雅更新永久卡住。
		if onRecordingEndFunc != nil {
			bilisentry.GoWithContext(ctx, func(ctx context.Context) { onRecordingEndFunc(ctx) })
		}
	}()
	oldFiles := oldRecorder.CloseForRestart()
	live.GetLogger().Infof("分段重启录制，携带 %d 个历史文件", len(oldFiles))

	// 3. 将旧文件传递给新 recorder（在锁下确认 recorder 仍存在且为预期实例）
	if len(oldFiles) > 0 {
		m.lock.RLock()
		currentRec, stillExists := m.savers[live.GetLiveId()]
		m.lock.RUnlock()
		if stillExists && currentRec == newRec {
			newRec.SetInitialRecordedFiles(oldFiles)
		} else {
			live.GetLogger().Warnf("分段重启时新 recorder 已被移除，跳过 %d 个历史文件传递", len(oldFiles))
		}
	}

	// 4. 转移 Pipeline 状态（确保旧分段的 Pipeline 结果不丢失）
	if newRecTyped, ok := newRec.(*recorder); ok {
		if oldRecTyped, ok := oldRecorder.(*recorder); ok {
			newRecTyped.TransferPipelineState(oldRecTyped)
		}
		// 释放摘要屏障：转移已完成（或无需转移），允许新 recorder 发送摘要
		newRecTyped.transferWg.Done()
	}

	return nil
}

func (m *manager) RemoveRecorder(ctx context.Context, liveId types.LiveID) error {
	m.lock.Lock()
	defer m.lock.Unlock()
	return m.removeRecorderLocked(ctx, liveId)
}

// removeRecorderLocked 是 RemoveRecorder 的内部实现，调用者必须已持有 m.lock
func (m *manager) removeRecorderLocked(ctx context.Context, liveId types.LiveID) error {
	recorder, ok := m.savers[liveId]
	if !ok {
		return ErrRecorderNotExist
	}
	recorder.Close()
	delete(m.savers, liveId)

	// 录制结束后，检查是否有等待中的优雅更新
	if onRecordingEndFunc != nil {
		bilisentry.GoWithContext(ctx, func(ctx context.Context) { onRecordingEndFunc(ctx) })
	}

	return nil
}

func (m *manager) GetRecorder(ctx context.Context, liveId types.LiveID) (Recorder, error) {
	m.lock.RLock()
	defer m.lock.RUnlock()
	r, ok := m.savers[liveId]
	if !ok {
		return nil, ErrRecorderNotExist
	}
	return r, nil
}

func (m *manager) HasRecorder(ctx context.Context, liveId types.LiveID) bool {
	m.lock.RLock()
	defer m.lock.RUnlock()
	_, ok := m.savers[liveId]
	return ok
}

// startStatusBroadcaster 启动定期广播录制器状态的 goroutine
func (m *manager) startStatusBroadcaster(ctx context.Context) {
	// 每5秒广播一次录制器状态
	m.statusTicker = time.NewTicker(5 * time.Second)

	m.statusWg.Add(1)
	bilisentry.Go(func() {
		defer m.statusWg.Done()
		// 使用回调函数避免循环依赖
		// 回调在 server 初始化时由 SetBroadcastRecorderStatusFunc 设置
		for {
			select {
			case <-m.statusStopCh:
				return
			case <-m.statusTicker.C:
				m.broadcastAllRecorderStatus(ctx)
			}
		}
	})
}

// broadcastAllRecorderStatus 广播所有录制器的状态
func (m *manager) broadcastAllRecorderStatus(ctx context.Context) {
	m.lock.RLock()
	defer m.lock.RUnlock()

	// 如果没有设置广播函数，直接返回
	if broadcastRecorderStatusFunc == nil {
		return
	}

	// 遍历所有录制器并广播状态
	for liveId, recorder := range m.savers {
		status, err := recorder.GetStatus()
		if err == nil && status != nil {
			broadcastRecorderStatusFunc(liveId, status)
		}
	}
}

// GetAllParserPIDs 获取所有活动录制器的 parser PID 列表
func (m *manager) GetAllParserPIDs() []int {
	m.lock.RLock()
	defer m.lock.RUnlock()

	pids := make([]int, 0, len(m.savers))
	for _, recorder := range m.savers {
		if pid := recorder.GetParserPID(); pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids
}

// GetRecorderStatus 获取指定直播间录制器的状态
// 实现 iostats.RecorderStatusProvider 接口
func (m *manager) GetRecorderStatus(ctx context.Context, liveId types.LiveID) (map[string]interface{}, error) {
	recorder, err := m.GetRecorder(ctx, liveId)
	if err != nil {
		return nil, err
	}
	return recorder.GetStatus()
}

// GetActiveRecordingsCount 获取当前活跃的录制数量
// 包含 map 中的录制器和正在执行 CloseForRestart 收尾的旧录制器
func (m *manager) GetActiveRecordingsCount() int {
	m.lock.RLock()
	defer m.lock.RUnlock()
	return len(m.savers) + int(m.restartingCount.Load())
}
