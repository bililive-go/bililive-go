package instance

import "sync"

type roomLockEntry struct {
	mu   sync.Mutex
	refs int
}

var roomLocks = struct {
	sync.Mutex
	entries map[string]*roomLockEntry
}{entries: make(map[string]*roomLockEntry)}

// LockRoomKeys 按一组房间标识（如 url:xxx、id:xxx）加互斥锁。
// 多个别名键指向同一房间时会合并落到同一把锁上，供添加房间、删除房间、配置热更新与别名冲突清理共用，
// 防止同 URL 的增删与冲突清理交错导致状态撕裂。
func LockRoomKeys(keys ...string) func() {
	if len(keys) == 0 {
		return func() {}
	}
	roomLocks.Lock()
	var entry *roomLockEntry
	for _, key := range keys {
		if key == "" {
			continue
		}
		if current := roomLocks.entries[key]; current != nil {
			entry = current
			break
		}
	}
	if entry == nil {
		entry = &roomLockEntry{}
	}
	for _, key := range keys {
		if key == "" {
			continue
		}
		if current := roomLocks.entries[key]; current == nil || current == entry {
			roomLocks.entries[key] = entry
		}
	}
	entry.refs++
	roomLocks.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		roomLocks.Lock()
		entry.refs--
		if entry.refs == 0 {
			for key, current := range roomLocks.entries {
				if current == entry {
					delete(roomLocks.entries, key)
				}
			}
		}
		roomLocks.Unlock()
	}
}
