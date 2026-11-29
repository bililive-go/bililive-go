package simplecache

import (
	"errors"
	"fmt"
	"sync"
	"testing"
)

func TestBasicCRUD(t *testing.T) {
	c := New[string, int]()

	if c.Len() != 0 {
		t.Fatalf("新建缓存 Len 期望 0，实际 %d", c.Len())
	}
	if c.Has("missing") {
		t.Fatal("不存在的键不应返回 Has=true")
	}
	if val, err := c.Get("missing"); !errors.Is(err, ErrKeyNotFound) || val != 0 {
		t.Fatalf("缺失键 Get 期望 (0, ErrKeyNotFound)，实际 (%v, %v)", val, err)
	}
	if c.Remove("missing") {
		t.Fatal("删除不存在的键应返回 false")
	}

	c.Set("a", 1)
	c.Set("b", 2)
	if c.Len() != 2 {
		t.Fatalf("写入两个键后 Len 期望 2，实际 %d", c.Len())
	}
	if !c.Has("a") || !c.Has("b") {
		t.Fatal("已写入的键应返回 Has=true")
	}
	if val, err := c.Get("a"); err != nil || val != 1 {
		t.Fatalf("Get(a) 期望 (1, nil)，实际 (%v, %v)", val, err)
	}

	// 覆盖写入
	c.Set("a", 42)
	if c.Len() != 2 {
		t.Fatalf("覆盖写入不应改变 Len，期望 2，实际 %d", c.Len())
	}
	if val, err := c.Get("a"); err != nil || val != 42 {
		t.Fatalf("覆盖后 Get(a) 期望 (42, nil)，实际 (%v, %v)", val, err)
	}

	// 删除
	if !c.Remove("a") {
		t.Fatal("删除已存在的键应返回 true")
	}
	if c.Remove("a") {
		t.Fatal("重复删除同一键应返回 false")
	}
	if c.Has("a") {
		t.Fatal("删除后 Has(a) 应返回 false")
	}
	if val, err := c.Get("a"); !errors.Is(err, ErrKeyNotFound) || val != 0 {
		t.Fatalf("删除后 Get(a) 期望 (0, ErrKeyNotFound)，实际 (%v, %v)", val, err)
	}
	if c.Len() != 1 {
		t.Fatalf("删除一个键后 Len 期望 1，实际 %d", c.Len())
	}
}

func TestZeroValueSafe(t *testing.T) {
	var c MapCache[string, string]

	if c.Len() != 0 {
		t.Fatalf("零值缓存 Len 期望 0，实际 %d", c.Len())
	}
	if c.Has("k") {
		t.Fatal("零值缓存 Has 应返回 false")
	}
	if c.Remove("k") {
		t.Fatal("零值缓存 Remove 应返回 false")
	}
	if val, err := c.Get("k"); !errors.Is(err, ErrKeyNotFound) || val != "" {
		t.Fatalf("零值缓存 Get 期望 (\"\", ErrKeyNotFound)，实际 (%q, %v)", val, err)
	}

	c.Set("k", "v")
	if val, err := c.Get("k"); err != nil || val != "v" {
		t.Fatalf("零值缓存首次写入后 Get 期望 (\"v\", nil)，实际 (%q, %v)", val, err)
	}
}

func TestStoreZeroAndNilValues(t *testing.T) {
	t.Run("零值整数", func(t *testing.T) {
		c := New[string, int]()
		c.Set("zero", 0)
		if !c.Has("zero") || c.Len() != 1 {
			t.Fatalf("零值写入后状态异常: Has=%v Len=%d", c.Has("zero"), c.Len())
		}
		if val, err := c.Get("zero"); err != nil || val != 0 {
			t.Fatalf("Get(zero) 期望 (0, nil)，实际 (%v, %v)", val, err)
		}
	})

	t.Run("空指针值", func(t *testing.T) {
		type item struct{}
		c := New[string, *item]()
		c.Set("nil-item", nil)
		if !c.Has("nil-item") || c.Len() != 1 {
			t.Fatalf("nil 指针写入后状态异常: Has=%v Len=%d", c.Has("nil-item"), c.Len())
		}
		if val, err := c.Get("nil-item"); err != nil || val != nil {
			t.Fatalf("Get(nil-item) 期望 (nil, nil)，实际 (%v, %v)", val, err)
		}
	})
}

type sampleKey interface {
	id() string
}

type ptrKey struct {
	name string
}

func (p *ptrKey) id() string { return p.name }

func TestInterfacePointerKeys(t *testing.T) {
	var c Cache[sampleKey, string] = New[sampleKey, string]()
	k1 := &ptrKey{name: "same-id"}
	k2 := &ptrKey{name: "same-id"}

	c.Set(k1, "first")
	c.Set(k2, "second")

	if c.Len() != 2 {
		t.Fatalf("不同指针实例应作为不同键存储，期望 Len=2，实际 %d", c.Len())
	}
	if v1, err := c.Get(k1); err != nil || v1 != "first" {
		t.Fatalf("Get(k1) 期望 (first, nil)，实际 (%q, %v)", v1, err)
	}
	if v2, err := c.Get(k2); err != nil || v2 != "second" {
		t.Fatalf("Get(k2) 期望 (second, nil)，实际 (%q, %v)", v2, err)
	}
	if !c.Remove(k1) || c.Has(k1) || !c.Has(k2) {
		t.Fatal("删除 k1 不应影响 k2")
	}
}

func TestConcurrentAccess(t *testing.T) {
	c := New[string, int]()
	const goroutines = 16
	const iterations = 200

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := range goroutines {
		go func(id int) {
			defer wg.Done()
			for i := range iterations {
				key := fmt.Sprintf("key-%d", i%32)
				switch (id + i) % 5 {
				case 0, 1:
					c.Set(key, id*iterations+i)
				case 2:
					_, err := c.Get(key)
					if err != nil && !errors.Is(err, ErrKeyNotFound) {
						t.Errorf("Get(%s) 返回意外错误: %v", key, err)
					}
				case 3:
					_ = c.Has(key)
					_ = c.Len()
				case 4:
					_ = c.Remove(key)
				}
			}
		}(g)
	}
	wg.Wait()
}
