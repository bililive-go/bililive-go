package listeners

import (
	"context"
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
		savers: make(map[types.LiveID]Listener),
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

type manager struct {
	lock              sync.RWMutex
	savers            map[types.LiveID]Listener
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
		if info.CustomLiveId != "" {
			originalLive.SetLiveIdByString(info.CustomLiveId)
		}
		inst := instance.GetInstance(ctx)
		logger := originalLive.GetLogger()

		// 将原始 Live 包装为 WrappedLive（使用全局缓存）
		// 传入 ctx 以便调度器可以被统一取消
		oldLiveId := initializingLive.GetLiveId()
		wrappedLive := live.NewWrappedLive(ctx, originalLive, inst.Cache)

		// 原子地替换 Lives map 中的条目（删除旧 InitializingLive，添加新 wrappedLive）
		inst.Lives.ReplaceKey(oldLiveId, wrappedLive.GetLiveId(), wrappedLive)
		// 禁用旧包装器后续缓存写入并立即清理，防止同步交接返回后旧 WrappedLive.GetInfo() 将旧键重新写回
		live.EvictLiveCache(inst.Cache, initializingLive)

		// 将已有的 info 注入新的 WrappedLive，避免 listener 交接后立即重复请求平台，
		// 同时让新调度器从本次成功请求开始计算下一轮间隔。
		info.Live = wrappedLive
		if err := wrappedLive.(*live.WrappedLive).SeedInfo(info); err != nil {
			logger.WithError(err).Warn("failed to cache info for new live")
		}

		cfg := configs.GetCurrentConfig()
		room, err := cfg.GetLiveRoomByUrl(wrappedLive.GetRawUrl())
		if err != nil {
			logger.WithFields(map[string]any{
				"room": wrappedLive.GetRawUrl(),
			}).Error(err)
			panic(err)
		}
		configs.SetLiveRoomId(wrappedLive.GetRawUrl(), wrappedLive.GetLiveId())
		if room.IsListening {
			if err := m.replaceListener(ctx, initializingLive, wrappedLive, info); err != nil {
				logger.WithFields(map[string]any{
					"url": wrappedLive.GetRawUrl(),
				}).Error(err)
			}
		}
	}))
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
	for id, listener := range m.savers {
		listener.Close()
		delete(m.savers, id)
	}
	if m.blocksMainProcess {
		m.blocksMainProcess = false
		instance.GetInstance(ctx).WaitGroup.Done()
	}
}

func (m *manager) AddListener(ctx context.Context, live live.Live) error {
	m.lock.Lock()
	defer m.lock.Unlock()

	if _, ok := m.savers[live.GetLiveId()]; ok {
		return ErrListenerExist
	}
	listener := newListener(ctx, live)
	m.savers[live.GetLiveId()] = listener
	return listener.Start()
}

func (m *manager) RemoveListener(ctx context.Context, liveId types.LiveID) error {
	m.lock.Lock()
	defer m.lock.Unlock()
	listener, ok := m.savers[liveId]
	if !ok {
		return ErrListenerNotExist
	}
	listener.Close()
	delete(m.savers, liveId)
	return nil
}

func (m *manager) replaceListener(ctx context.Context, oldLive live.Live, newLive live.Live, info *live.Info) error {
	m.lock.Lock()
	defer m.lock.Unlock()
	oldLiveId := oldLive.GetLiveId()
	oldListener, ok := m.savers[oldLiveId]
	if !ok {
		return ErrListenerNotExist
	}
	// 必须等旧 ListenStop 的录制器清理完成后，才能让新 listener 发布 LiveStart。
	oldListener.CloseSync()
	newListener := newListener(ctx, newLive)
	if oldLiveId == newLive.GetLiveId() {
		m.savers[oldLiveId] = newListener
	} else {
		delete(m.savers, oldLiveId)
		m.savers[newLive.GetLiveId()] = newListener
	}
	return newListener.StartWithInfo(info)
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
