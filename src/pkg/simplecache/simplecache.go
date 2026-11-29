// Package simplecache 提供基于标准 Go map 与 sync.RWMutex 实现的并发安全泛型键值缓存。
package simplecache

import (
	"errors"
	"sync"
)

// ErrKeyNotFound 表示缓存中不存在指定的键。
var ErrKeyNotFound = errors.New("key not found")

// Cache 定义并发安全的泛型键值缓存接口。
//
// 键类型 K 满足 comparable 约束；若 K 为接口类型，存入的动态具体类型也必须可比较
// （例如指针类型），否则底层 map 访问会在运行时触发 panic。
type Cache[K comparable, V any] interface {
	// Get 根据键获取对应的缓存值；键不存在时返回类型 V 的零值与 ErrKeyNotFound。
	Get(key K) (V, error)
	// Set 写入或覆盖指定键对应的缓存值。
	Set(key K, value V)
	// Remove 删除指定键；若该键原本存在则返回 true，否则返回 false。
	Remove(key K) bool
	// Has 判断指定键是否存在于缓存中。
	Has(key K) bool
	// Len 返回当前缓存中的条目数量。
	Len() int
}

// MapCache 是基于 Go 内置 map 与 sync.RWMutex 实现的并发安全缓存。
// 零值可直接安全使用，首次写入时懒初始化内部 map。
type MapCache[K comparable, V any] struct {
	mu    sync.RWMutex
	store map[K]V
}

var _ Cache[string, any] = (*MapCache[string, any])(nil)

// New 创建一个新的并发安全泛型缓存实例。
func New[K comparable, V any]() *MapCache[K, V] {
	return &MapCache[K, V]{
		store: make(map[K]V),
	}
}

// Get 根据键获取对应的缓存值；若键不存在，返回 V 的零值与 ErrKeyNotFound。
func (c *MapCache[K, V]) Get(key K) (V, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	val, ok := c.store[key]
	if !ok {
		var zero V
		return zero, ErrKeyNotFound
	}
	return val, nil
}

// Set 写入或覆盖指定键对应的缓存值。
func (c *MapCache[K, V]) Set(key K, value V) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.store == nil {
		c.store = make(map[K]V)
	}
	c.store[key] = value
}

// Remove 删除指定键；若该键原本存在则返回 true，否则返回 false。
func (c *MapCache[K, V]) Remove(key K) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	if _, ok := c.store[key]; !ok {
		return false
	}
	delete(c.store, key)
	return true
}

// Has 判断指定键是否存在于缓存中。
func (c *MapCache[K, V]) Has(key K) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	_, ok := c.store[key]
	return ok
}

// Len 返回当前缓存中的条目数量。
func (c *MapCache[K, V]) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return len(c.store)
}
