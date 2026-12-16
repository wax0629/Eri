package web

import (
	"container/list"
	"sync"
	"time"
)

type cachedPage struct {
	FinalURL    string
	Title       string
	ContentType string
	Text        string
	TotalBytes  int
}

type cacheItem struct {
	key       string
	page      cachedPage
	sizeBytes int
	expiresAt time.Time
}

// pageCache is a concurrency-safe bounded LRU+TTL cache for extracted web pages.
type pageCache struct {
	mu            sync.Mutex
	maxEntries    int
	maxEntryBytes int
	maxTotalBytes int
	ttl           time.Duration
	now           func() time.Time

	lru        *list.List
	items      map[string]*list.Element
	totalBytes int
}

func newPageCache(maxEntries, maxEntryBytes, maxTotalBytes int, ttl time.Duration, now func() time.Time) *pageCache {
	if now == nil {
		now = time.Now
	}
	return &pageCache{
		maxEntries:    maxEntries,
		maxEntryBytes: maxEntryBytes,
		maxTotalBytes: maxTotalBytes,
		ttl:           ttl,
		now:           now,
		lru:           list.New(),
		items:         make(map[string]*list.Element),
	}
}

func (c *pageCache) Get(key string) (cachedPage, bool) {
	if c == nil || c.maxEntries <= 0 || c.ttl <= 0 {
		return cachedPage{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	elem, ok := c.items[key]
	if !ok {
		return cachedPage{}, false
	}
	item := elem.Value.(*cacheItem)
	if !c.now().Before(item.expiresAt) {
		c.removeElementLocked(elem)
		return cachedPage{}, false
	}
	c.lru.MoveToFront(elem)
	return item.page, true
}

func (c *pageCache) Put(key string, page cachedPage) {
	if c == nil || c.maxEntries <= 0 || c.ttl <= 0 || key == "" {
		return
	}
	size := cachedPageSize(key, page)

	c.mu.Lock()
	defer c.mu.Unlock()

	if (c.maxEntryBytes > 0 && size > c.maxEntryBytes) || (c.maxTotalBytes > 0 && size > c.maxTotalBytes) {
		if elem, ok := c.items[key]; ok {
			c.removeElementLocked(elem)
		}
		return
	}

	now := c.now()
	expiresAt := now.Add(c.ttl)

	if elem, ok := c.items[key]; ok {
		item := elem.Value.(*cacheItem)
		c.totalBytes -= item.sizeBytes
		item.page = page
		item.sizeBytes = size
		item.expiresAt = expiresAt
		c.totalBytes += size
		c.lru.MoveToFront(elem)
		c.evictLocked(now)
		return
	}

	elem := c.lru.PushFront(&cacheItem{
		key:       key,
		page:      page,
		sizeBytes: size,
		expiresAt: expiresAt,
	})
	c.items[key] = elem
	c.totalBytes += size
	c.evictLocked(now)
}

func (c *pageCache) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lru.Init()
	clear(c.items)
	c.totalBytes = 0
}

func (c *pageCache) evictLocked(now time.Time) {
	// First prune expired entries from the oldest tail.
	for elem := c.lru.Back(); elem != nil; {
		prev := elem.Prev()
		item := elem.Value.(*cacheItem)
		if !now.Before(item.expiresAt) {
			c.removeElementLocked(elem)
		}
		elem = prev
	}
	for len(c.items) > c.maxEntries || (c.maxTotalBytes > 0 && c.totalBytes > c.maxTotalBytes) {
		back := c.lru.Back()
		if back == nil {
			break
		}
		c.removeElementLocked(back)
	}
}

func (c *pageCache) removeElementLocked(elem *list.Element) {
	item := elem.Value.(*cacheItem)
	c.lru.Remove(elem)
	delete(c.items, item.key)
	c.totalBytes -= item.sizeBytes
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
}

func cachedPageSize(key string, p cachedPage) int {
	return len(key) + len(p.FinalURL) + len(p.Title) + len(p.ContentType) + len(p.Text)
}
