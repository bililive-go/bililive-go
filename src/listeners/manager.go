package listeners

import (
	"context"
	"errors"
	"sync"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/instance"
	"github.com/bililive-go/bililive-go/src/interfaces"
	"github.com/bililive-go/bililive-go/src/live"
	"github.com/bililive-go/bililive-go/src/pkg/events"
	"github.com/bililive-go/bililive-go/src/types"
)

// for test
var newListener = NewListener

func NewManager(ctx context.Context) Manager {
	lm := &manager{
		savers:     make(map[types.LiveID]Listener),
		saverLives: make(map[types.LiveID]live.Live),
		closing:    make(map[types.LiveID]chan struct{}),
	}
	instance.GetInstance(ctx).ListenerManager = lm
	return lm
}

type Manager interface {
	interfaces.Module
	AddListener(ctx context.Context, live live.Live) error
	RemoveListener(ctx context.Context, liveId types.LiveID) error
	GetListener(ctx context.Context, liveId types.LiveID) (Listener, error)
	HasListener(ctx context.Context, liveId types.LiveID) bool
}

// ConditionalRemover 支持按 Live 实例归属条件移除监听器，避免旧对象清理时误删同 LiveID 新房间的监听器。
type ConditionalRemover interface {
	RemoveListenerIfMatch(ctx context.Context, liveId types.LiveID, match func(live.Live) bool) error
}

type manager struct {
	lock              sync.RWMutex
	savers            map[types.LiveID]Listener
	saverLives        map[types.LiveID]live.Live
	closing           map[types.LiveID]chan struct{}
	closed            bool
	blocksMainProcess bool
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
	ed.AddEventListener(RoomInitializingFinished, events.NewEventListener(func(event *events.Event) {
		param := event.Object.(live.InitializingFinishedParam)
		initializingLive := param.InitializingLive
		originalLive := param.Live
		info := param.Info
		inst := instance.GetInstance(ctx)
		logger := originalLive.GetLogger()
		rawURL := originalLive.GetRawUrl()
		oldLiveID := initializingLive.GetLiveId()

		// 先确认 LiveMap 中 oldLiveID 仍指向本次 initializingLive。
		// 若房间已被删除、或已被删除后按同 URL/同 ID 重新添加为新实例，
		// 直接按对象身份清理旧初始化实例并退出，绝不触碰新房间的配置、LiveMap 或 listener。
		if current, ok := inst.Lives.Get(oldLiveID); !ok || current != initializingLive {
			logger.Debug("直播间初始化完成时旧对象已不再有效，忽略迟到结果")
			m.discardInitializingLive(ctx, inst, oldLiveID, initializingLive)
			return
		}

		// GetInfo 可能在用户删除房间后才返回。先确认配置仍存在，避免迟到的初始化
		// 回调重新插入已删除的房间，更不能把这种正常竞态升级成 panic。
		cfg := configs.GetCurrentConfig()
		if _, err := getConfiguredRoom(cfg, rawURL); err != nil {
			logger.Debug("直播间初始化完成时配置已不存在，忽略迟到结果")
			m.discardInitializingLive(ctx, inst, oldLiveID, initializingLive)
			return
		}

		if info != nil && info.CustomLiveId != "" {
			originalLive.SetLiveIdByString(info.CustomLiveId)
		}

		// 将原始 Live 包装为 WrappedLive（使用全局缓存），并记录来源为 initializingLive，
		// 供并发删除时按血缘精准识别，不会误删同 URL 重新添加的新房间。
		wrappedLive := live.NewWrappedLiveFrom(ctx, originalLive, inst.Cache, initializingLive)

		// 复制 info 后注入新的 WrappedLive，避免就地修改共享指针触发数据竞争，
		// 也避免失败/冲突分支污染外层 InitializingLive.GetInfo() 返回的 info。
		var seededInfo *live.Info
		if info != nil {
			infoCopy := *info
			infoCopy.Live = wrappedLive
			seededInfo = &infoCopy
			if err := wrappedLive.(*live.WrappedLive).SeedInfo(seededInfo); err != nil {
				logger.WithError(err).Warn("failed to cache info for new live")
			}
		}

		// 只有 map 中仍是本次初始化对象时才允许交接：
		// - ReplaceKeyNotCurrent：已删除或已被新对象替换 -> 仅清理自身，绝不干扰新房间；
		// - ReplaceKeyConflict：别名 URL 解析到了已有 LiveID -> 明确移除该重复别名房间并清理缓存与 listener，避免系统停留在不一致状态。
		newLiveID := wrappedLive.GetLiveId()
		status, existingLive := inst.Lives.ReplaceKeyIfCurrentStatus(oldLiveID, newLiveID, initializingLive, wrappedLive)
		switch status {
		case instance.ReplaceKeyNotCurrent:
			logger.Debug("直播间初始化结果已过期，放弃状态交接")
			live.EvictLiveCache(inst.Cache, wrappedLive)
			wrappedLive.Close()
			m.discardInitializingLive(ctx, inst, oldLiveID, initializingLive)
			return
		case instance.ReplaceKeyConflict:
			logger.WithField("conflict_live_id", newLiveID).Warn("别名直播间初始化解析到已存在的 LiveID，移除重复房间")
			live.EvictLiveCache(inst.Cache, wrappedLive)
			wrappedLive.Close()
			// 与 addLiveImpl / removeLiveImpl 共用同 URL 房间锁，防止冲突清理与并发重新添加同 URL 交错，
			// 避免误删并发重新添加的新房间配置。
			unlock := instance.LockRoomKeys("url:"+rawURL, "id:"+string(oldLiveID))
			// 拿锁后二次确认 oldLiveID 仍指向本次 initializingLive，若已被并发删除/重加则不动配置。
			stillCurrent := false
			if current, ok := inst.Lives.Get(oldLiveID); ok && current == initializingLive {
				stillCurrent = true
			}
			m.discardInitializingLive(ctx, inst, oldLiveID, initializingLive)
			// 仅当本次 initializingLive 仍有效且占用 newLiveID 的已有房间与当前别名 URL 不同时才移除重复别名配置。
			if stillCurrent && (existingLive == nil || existingLive.GetRawUrl() != rawURL) {
				if _, err := configs.RemoveLiveRoomByUrl(rawURL); err != nil {
					logger.WithError(err).Debug("移除重复别名房间配置失败")
				}
			}
			unlock()
			return
		}

		// 禁用旧包装器后续缓存写入并立即清理，防止同步交接返回后旧 WrappedLive.GetInfo() 将旧键重新写回。
		live.EvictLiveCache(inst.Cache, initializingLive)

		// 配置可能在第一次检查与 map 交接之间被删除，再检查一次并回滚新对象。
		cfg = configs.GetCurrentConfig()
		if _, err := getConfiguredRoom(cfg, rawURL); err != nil {
			logger.Debug("直播间在初始化交接期间被删除，回滚迟到结果")
			inst.Lives.DeleteIfCurrent(newLiveID, wrappedLive)
			live.EvictLiveCache(inst.Cache, wrappedLive)
			wrappedLive.Close()
			m.discardInitializingLive(ctx, inst, oldLiveID, initializingLive)
			return
		}

		// 再次确认 LiveMap 中仍是本次 wrappedLive，防止在“删除后立即按同 URL 重新添加”窗口中
		// 覆盖新房间的 LiveId 或错误操作新房间的 listener。
		if current, ok := inst.Lives.Get(newLiveID); !ok || current != wrappedLive {
			logger.Debug("直播间在初始化交接后已被移除或替换，放弃后续交接")
			live.EvictLiveCache(inst.Cache, wrappedLive)
			wrappedLive.Close()
			m.discardInitializingLive(ctx, inst, oldLiveID, initializingLive)
			return
		}

		configs.SetLiveRoomId(rawURL, newLiveID)
		// 直接以 manager 锁内实际 listener 存在状态为准尝试交接，避免依赖配置快照导致
		// “刚点击开始监听但配置未落盘时遗漏交接”或“刚点击停止监听时误删已完成初始化的 Live”。
		if err := m.replaceListener(ctx, initializingLive, wrappedLive, seededInfo); err != nil {
			if errors.Is(err, ErrListenerNotExist) {
				// 区分“用户仅停止了监听（或本来未开启监听）”与“房间已被删除”：
				// 若配置和 LiveMap 中仍是本次 wrappedLive，保留已完成初始化的 wrappedLive。
				_, cfgErr := getConfiguredRoom(configs.GetCurrentConfig(), rawURL)
				current, inMap := inst.Lives.Get(newLiveID)
				if cfgErr == nil && inMap && current == wrappedLive {
					logger.Debug("初始化交接时旧 listener 不存在，保留已完成初始化的直播间")
					initializingLive.Close()
					return
				}
				// 否则说明房间在交接窗口内被删除，清理残留的 wrappedLive。
				inst.Lives.DeleteIfCurrent(newLiveID, wrappedLive)
				live.EvictLiveCache(inst.Cache, wrappedLive)
				wrappedLive.Close()
				m.discardInitializingLive(ctx, inst, oldLiveID, initializingLive)
				return
			}
			if errors.Is(err, ErrInitializingResultExpired) {
				logger.Debug("直播间在 listener 交接期间已失效，清理迟到结果")
				inst.Lives.DeleteIfCurrent(newLiveID, wrappedLive)
				live.EvictLiveCache(inst.Cache, wrappedLive)
				wrappedLive.Close()
				m.discardInitializingLive(ctx, inst, oldLiveID, initializingLive)
				return
			}
			// 仅当房间配置已不存在时才从 LiveMap 回滚删除；配置仍在时保留已完成初始化的直播间对象
			// （当前降级为未监听状态，避免配置存在但房间从列表消失，用户可手动重新开启监听）。
			if _, cfgErr := getConfiguredRoom(configs.GetCurrentConfig(), rawURL); cfgErr != nil {
				logger.WithError(err).Error("直播间初始化完成，但 listener 交接失败且配置已移除，已回滚直播间")
				inst.Lives.DeleteIfCurrent(newLiveID, wrappedLive)
				live.EvictLiveCache(inst.Cache, wrappedLive)
				wrappedLive.Close()
			} else {
				logger.WithError(err).Error("直播间初始化完成，但新 listener 启动失败，已降级保留直播间为未监听状态（可手动重新开启监听）")
			}
			m.discardInitializingLive(ctx, inst, oldLiveID, initializingLive)
			return
		}
		initializingLive.Close()
	}))
}

func getConfiguredRoom(cfg *configs.Config, rawURL string) (*configs.LiveRoom, error) {
	if cfg == nil {
		return nil, errors.New("配置尚未初始化")
	}
	return cfg.GetLiveRoomByUrl(rawURL)
}

func (m *manager) discardInitializingLive(ctx context.Context, inst *instance.Instance, id types.LiveID, initializingLive live.Live) {
	// 按对象身份条件移除 listener，避免同 LiveID 重新添加的新房间 listener 被旧回调误杀。
	_ = m.RemoveListenerIfMatch(ctx, id, func(owner live.Live) bool {
		return owner == nil || owner == initializingLive
	})
	inst.Lives.DeleteIfCurrent(id, initializingLive)
	live.EvictLiveCache(inst.Cache, initializingLive)
	initializingLive.Close()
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
	return nil
}

func (m *manager) Close(ctx context.Context) {
	m.lock.Lock()
	defer m.lock.Unlock()
	m.closed = true
	for id, listener := range m.savers {
		listener.Close()
		delete(m.savers, id)
		delete(m.saverLives, id)
	}
	if m.blocksMainProcess {
		m.blocksMainProcess = false
		instance.GetInstance(ctx).WaitGroup.Done()
	}
}

func (m *manager) AddListener(ctx context.Context, l live.Live) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for {
		m.lock.Lock()
		if err := ctx.Err(); err != nil {
			m.lock.Unlock()
			return err
		}
		if m.closed {
			m.lock.Unlock()
			return context.Canceled
		}

		// 若存在 Instance，必须在 LiveMap 中命中当前对象或其初始化交接后的新对象：
		// - 若调用方（如并发的 parseLiveAction("start")）持有旧初始化对象，自动切换到交接后的最新对象；
		// - 若对象已从 LiveMap 摘除（即使并发 removeLiveImpl 尚未走到 defer Close），立即拒绝启动，
		//   避免给即将/已经关闭的对象挂载永久卡死的僵尸 listener。
		targetLive := l
		if inst := instance.GetInstance(ctx); inst != nil {
			if current, ok := inst.Lives.Get(targetLive.GetLiveId()); ok && live.IsHandedOffFrom(current, targetLive) {
				targetLive = current
			} else {
				var handedOff live.Live
				inst.Lives.Range(func(_ types.LiveID, candidate live.Live) bool {
					if live.IsHandedOffFrom(candidate, targetLive) {
						handedOff = candidate
						return false
					}
					return true
				})
				if handedOff == nil {
					m.lock.Unlock()
					return ErrInitializingResultExpired
				}
				targetLive = handedOff
			}
		}
		if closedChecker, ok := targetLive.(interface{ IsClosed() bool }); ok && closedChecker.IsClosed() {
			m.lock.Unlock()
			return ErrInitializingResultExpired
		}

		liveID := targetLive.GetLiveId()
		if done, ok := m.closing[liveID]; ok {
			m.lock.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if _, ok := m.savers[liveID]; ok {
			m.lock.Unlock()
			return ErrListenerExist
		}
		if m.savers == nil {
			m.savers = make(map[types.LiveID]Listener)
		}
		if m.saverLives == nil {
			m.saverLives = make(map[types.LiveID]live.Live)
		}
		listener := newListener(ctx, targetLive)
		m.savers[liveID] = listener
		m.saverLives[liveID] = targetLive
		err := listener.Start()
		if err != nil {
			delete(m.savers, liveID)
			delete(m.saverLives, liveID)
		}
		m.lock.Unlock()
		return err
	}
}

func (m *manager) RemoveListener(ctx context.Context, liveId types.LiveID) error {
	m.lock.Lock()
	listener, ok := m.savers[liveId]
	if !ok {
		m.lock.Unlock()
		return ErrListenerNotExist
	}
	if m.closing == nil {
		m.closing = make(map[types.LiveID]chan struct{})
	}
	done := make(chan struct{})
	m.closing[liveId] = done
	delete(m.savers, liveId)
	delete(m.saverLives, liveId)
	m.lock.Unlock()

	// 同步清理在全局锁外执行，避免阻塞其他房间，也允许事件处理器回调 manager。
	// 同一房间的 AddListener 会等待 done，再发布新的 LiveStart。
	defer func() {
		m.lock.Lock()
		delete(m.closing, liveId)
		close(done)
		m.lock.Unlock()
	}()
	listener.CloseSync()
	return nil
}

// RemoveListenerIfMatch 仅当 liveId 对应 listener 的所属 Live 满足 match 条件（或未登记所属对象）时才移除。
// 若该 liveId 当前属于另一个不匹配的 Live（例如删除后重新添加的新房间），则保持不动并返回 nil。
func (m *manager) RemoveListenerIfMatch(ctx context.Context, liveId types.LiveID, match func(live.Live) bool) error {
	m.lock.Lock()
	listener, ok := m.savers[liveId]
	if !ok {
		m.lock.Unlock()
		return ErrListenerNotExist
	}
	if owner, hasOwner := m.saverLives[liveId]; hasOwner && match != nil && !match(owner) {
		m.lock.Unlock()
		return nil
	}
	if m.closing == nil {
		m.closing = make(map[types.LiveID]chan struct{})
	}
	done := make(chan struct{})
	m.closing[liveId] = done
	delete(m.savers, liveId)
	delete(m.saverLives, liveId)
	m.lock.Unlock()

	defer func() {
		m.lock.Lock()
		if m.closing[liveId] == done {
			delete(m.closing, liveId)
		}
		close(done)
		m.lock.Unlock()
	}()
	listener.CloseSync()
	return nil
}

func (m *manager) replaceListener(ctx context.Context, oldLive live.Live, newLive live.Live, info *live.Info) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if newLive == nil {
		return ErrInitializingResultExpired
	}
	newLiveId := newLive.GetLiveId()
	if inst := instance.GetInstance(ctx); inst != nil {
		if current, ok := inst.Lives.Get(newLiveId); !ok || current != newLive {
			return ErrInitializingResultExpired
		}
	}
	if oldLive == nil {
		return ErrListenerNotExist
	}
	oldLiveId := oldLive.GetLiveId()

	var (
		oldListener  Listener
		done         chan struct{}
		reserveNewID bool
		keepExisting bool
	)
	for {
		m.lock.Lock()
		if err := ctx.Err(); err != nil {
			m.lock.Unlock()
			return err
		}
		if m.closed {
			m.lock.Unlock()
			return context.Canceled
		}
		if inst := instance.GetInstance(ctx); inst != nil {
			if current, ok := inst.Lives.Get(newLiveId); !ok || current != newLive {
				m.lock.Unlock()
				return ErrInitializingResultExpired
			}
		}
		var ok bool
		oldListener, ok = m.savers[oldLiveId]
		if !ok {
			m.lock.Unlock()
			return ErrListenerNotExist
		}
		if owner, hasOwner := m.saverLives[oldLiveId]; hasOwner && owner != nil {
			if owner == newLive {
				// 初始化前后 LiveID 不变且原房间未监听时，用户可能在 LiveMap 替换为 newLive
				// 与 replaceListener 之间的窗口内启动了 newLive 的监听；该状态有效，直接保留。
				m.lock.Unlock()
				return nil
			}
			if owner != oldLive {
				m.lock.Unlock()
				return ErrInitializingResultExpired
			}
		}
		if newLiveId != oldLiveId {
			// 若目标 liveID 正在关闭，等待其关闭屏障解除后再重新校验旧 listener 状态。
			if waitCh, closing := m.closing[newLiveId]; closing {
				m.lock.Unlock()
				select {
				case <-waitCh:
					continue
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			// 在摘除并关闭旧 listener 前检查目标 liveID 是否已存在，
			// 避免旧 listener 已关闭后才因目标被占返回 ErrListenerExist。
			if _, exists := m.savers[newLiveId]; exists {
				if newOwner := m.saverLives[newLiveId]; newOwner == newLive {
					// newLive 已被并发启动监听，只需在锁外同步关闭残留的旧 listener 并保留新 listener。
					keepExisting = true
				} else {
					m.lock.Unlock()
					return ErrListenerExist
				}
			}
		}
		if m.closing == nil {
			m.closing = make(map[types.LiveID]chan struct{})
		}
		done = make(chan struct{})
		m.closing[oldLiveId] = done
		delete(m.savers, oldLiveId)
		delete(m.saverLives, oldLiveId)
		if newLiveId != oldLiveId && !keepExisting {
			m.closing[newLiveId] = done
			reserveNewID = true
		}
		m.lock.Unlock()
		break
	}

	// 必须在全局锁外调用 CloseSync，防止同步 ListenStop 处理器阻塞其他房间
	// 或反向调用 ListenerManager（如 GetListener/HasListener）导致死锁。
	released := false
	releaseBarriersLocked := func() {
		if released {
			return
		}
		released = true
		if m.closing[oldLiveId] == done {
			delete(m.closing, oldLiveId)
		}
		if reserveNewID && m.closing[newLiveId] == done {
			delete(m.closing, newLiveId)
		}
		close(done)
	}
	defer func() {
		if !released {
			m.lock.Lock()
			releaseBarriersLocked()
			m.lock.Unlock()
		}
	}()

	// 必须等旧 ListenStop 的录制器清理完成后，才能让新 listener 发布 LiveStart。
	oldListener.CloseSync()

	if keepExisting {
		return nil
	}

	m.lock.Lock()
	defer m.lock.Unlock()
	if err := ctx.Err(); err != nil {
		releaseBarriersLocked()
		return err
	}
	if m.closed {
		releaseBarriersLocked()
		return context.Canceled
	}
	if inst := instance.GetInstance(ctx); inst != nil {
		if current, ok := inst.Lives.Get(newLiveId); !ok || current != newLive {
			releaseBarriersLocked()
			return ErrInitializingResultExpired
		}
	}
	if _, exists := m.savers[newLiveId]; exists {
		releaseBarriersLocked()
		return ErrListenerExist
	}
	if m.savers == nil {
		m.savers = make(map[types.LiveID]Listener)
	}
	if m.saverLives == nil {
		m.saverLives = make(map[types.LiveID]live.Live)
	}
	newListener := newListener(ctx, newLive)
	m.savers[newLiveId] = newListener
	m.saverLives[newLiveId] = newLive
	err := newListener.StartWithInfo(info)
	if err != nil {
		newListener.Close()
		delete(m.savers, newLiveId)
		delete(m.saverLives, newLiveId)
	}
	// 先安装新 listener 再解除占位屏障，确保等待中的并发 AddListener 醒来后看到新实例。
	releaseBarriersLocked()
	return err
}

func (m *manager) GetListener(ctx context.Context, liveId types.LiveID) (Listener, error) {
	m.lock.RLock()
	defer m.lock.RUnlock()
	listener, ok := m.savers[liveId]
	if !ok {
		return nil, ErrListenerNotExist
	}
	return listener, nil
}

func (m *manager) HasListener(ctx context.Context, liveId types.LiveID) bool {
	m.lock.RLock()
	defer m.lock.RUnlock()
	_, ok := m.savers[liveId]
	return ok
}
