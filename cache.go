package main

import (
	"container/list"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ------------------------------------------------------------------ 不可变海报 LRU 缓存

type imageEntry struct {
	key       string
	status    int
	headers   http.Header
	body      []byte
	etag      string
	expiresAt time.Time
}

type ImageCache struct {
	mu            sync.Mutex
	ll            *list.List
	items         map[string]*list.Element
	totalBytes    int
	maxBytes      int
	maxItems      int
	maxEntryBytes int
	ttl           time.Duration
}

func NewImageCache() *ImageCache {
	return &ImageCache{
		ll:            list.New(),
		items:         make(map[string]*list.Element),
		maxBytes:      32 * 1024 * 1024,
		maxItems:      256,
		maxEntryBytes: 512 * 1024,
		ttl:           30 * time.Minute,
	}
}

func (c *ImageCache) Get(key string) (imageEntry, bool) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return imageEntry{}, false
	}
	ent := el.Value.(*imageEntry)
	if now.After(ent.expiresAt) {
		c.removeElement(el)
		return imageEntry{}, false
	}
	c.ll.MoveToFront(el)
	return *ent, true
}

func (c *ImageCache) Put(key string, status int, hdrs http.Header, body []byte, etag string) {
	if len(body) == 0 || len(body) > c.maxEntryBytes {
		return
	}
	copiedBody := make([]byte, len(body))
	copy(copiedBody, body)
	copiedHdrs := hdrs.Clone()

	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.removeElement(el)
	}
	ent := &imageEntry{
		key:       key,
		status:    status,
		headers:   copiedHdrs,
		body:      copiedBody,
		etag:      etag,
		expiresAt: time.Now().Add(c.ttl),
	}
	el := c.ll.PushFront(ent)
	c.items[key] = el
	c.totalBytes += len(copiedBody)
	for len(c.items) > c.maxItems || c.totalBytes > c.maxBytes {
		back := c.ll.Back()
		if back == nil {
			break
		}
		c.removeElement(back)
	}
}

func (c *ImageCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ll.Init()
	c.items = make(map[string]*list.Element)
	c.totalBytes = 0
}

func (c *ImageCache) removeElement(el *list.Element) {
	c.ll.Remove(el)
	ent := el.Value.(*imageEntry)
	delete(c.items, ent.key)
	c.totalBytes -= len(ent.body)
}

// ------------------------------------------------------------------ 302 直链短时缓存

type cdnUrlEntry struct {
	key       string
	url       string
	expiresAt time.Time
}

type CdnUrlCache struct {
	mu       sync.Mutex
	ll       *list.List
	items    map[string]*list.Element
	maxItems int
	ttl      time.Duration
}

func NewCdnUrlCache() *CdnUrlCache {
	return &CdnUrlCache{
		ll:       list.New(),
		items:    make(map[string]*list.Element),
		maxItems: 16,
		ttl:      30 * time.Second,
	}
}

func (c *CdnUrlCache) Get(key string) (string, bool) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return "", false
	}
	ent := el.Value.(*cdnUrlEntry)
	if !now.Before(ent.expiresAt) {
		c.ll.Remove(el)
		delete(c.items, key)
		return "", false
	}
	c.ll.MoveToFront(el)
	return ent.url, true
}

func (c *CdnUrlCache) Put(key, rawURL string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		ent := el.Value.(*cdnUrlEntry)
		ent.url = rawURL
		ent.expiresAt = time.Now().Add(c.ttl)
		c.ll.MoveToFront(el)
		return
	}
	ent := &cdnUrlEntry{
		key:       key,
		url:       rawURL,
		expiresAt: time.Now().Add(c.ttl),
	}
	el := c.ll.PushFront(ent)
	c.items[key] = el
	for len(c.items) > c.maxItems {
		back := c.ll.Back()
		if back == nil {
			break
		}
		delete(c.items, back.Value.(*cdnUrlEntry).key)
		c.ll.Remove(back)
	}
}

func (c *CdnUrlCache) Delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.ll.Remove(el)
		delete(c.items, key)
	}
}

func (c *CdnUrlCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ll.Init()
	c.items = make(map[string]*list.Element)
}

// ------------------------------------------------------------------ 文件头/尾短时 Range 缓存（加速 MKV Cues 索引与重复探测）

type rangeSegment struct {
	fileKey     string
	start       int64
	end         int64
	totalSize   int64
	contentType string
	etag        string
	data        []byte
	expiresAt   time.Time
}

type RangeCache struct {
	mu            sync.Mutex
	ll            *list.List
	byFile        map[string][]*list.Element
	knownSizes    map[string]int64
	totalBytes    int
	maxBytes      int
	maxItems      int
	maxEntryBytes int
	ttl           time.Duration
}

func NewRangeCache() *RangeCache {
	return &RangeCache{
		ll:            list.New(),
		byFile:        make(map[string][]*list.Element),
		knownSizes:    make(map[string]int64),
		maxBytes:      24 * 1024 * 1024,
		maxItems:      32,
		maxEntryBytes: 2 * 1024 * 1024,
		ttl:           90 * time.Second,
	}
}

func (c *RangeCache) MaxEntryBytes() int {
	return c.maxEntryBytes
}

// ParseByteRange 解析单段 HTTP Range: "bytes=start-end" 或 "bytes=start-"。
// 暂不缓存后缀范围 "bytes=-N" 或多段 Range。
func ParseByteRange(hdr string) (start int64, end int64, openEnded bool, ok bool) {
	hdr = strings.TrimSpace(hdr)
	if len(hdr) < 7 || !strings.EqualFold(hdr[:6], "bytes=") {
		return 0, 0, false, false
	}
	spec := strings.TrimSpace(hdr[6:])
	if spec == "" || strings.Contains(spec, ",") || strings.HasPrefix(spec, "-") {
		return 0, 0, false, false
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false, false
	}
	s, err := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
	if err != nil || s < 0 {
		return 0, 0, false, false
	}
	endPart := strings.TrimSpace(parts[1])
	if endPart == "" {
		return s, -1, true, true
	}
	e, err := strconv.ParseInt(endPart, 10, 64)
	if err != nil || e < s {
		return 0, 0, false, false
	}
	return s, e, false, true
}

// ParseContentRange 解析 "bytes start-end/total"。
func ParseContentRange(hdr string) (start, end, total int64, ok bool) {
	hdr = strings.TrimSpace(hdr)
	if len(hdr) < 7 || !strings.EqualFold(hdr[:6], "bytes ") {
		return 0, 0, 0, false
	}
	rest := strings.TrimSpace(hdr[6:])
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		return 0, 0, 0, false
	}
	rangePart := strings.TrimSpace(rest[:slash])
	totalPart := strings.TrimSpace(rest[slash+1:])
	if totalPart == "*" {
		return 0, 0, 0, false
	}
	t, err := strconv.ParseInt(totalPart, 10, 64)
	if err != nil || t <= 0 {
		return 0, 0, 0, false
	}
	dash := strings.IndexByte(rangePart, '-')
	if dash <= 0 {
		return 0, 0, 0, false
	}
	s, err1 := strconv.ParseInt(strings.TrimSpace(rangePart[:dash]), 10, 64)
	e, err2 := strconv.ParseInt(strings.TrimSpace(rangePart[dash+1:]), 10, 64)
	if err1 != nil || err2 != nil || s < 0 || e < s || e >= t {
		return 0, 0, 0, false
	}
	return s, e, t, true
}

type RangeHit struct {
	Start       int64
	End         int64
	TotalSize   int64
	ContentType string
	ETag        string
	Slice       []byte
}

func (c *RangeCache) Lookup(fileKey, rangeHdr string) (RangeHit, bool) {
	reqStart, reqEnd, openEnded, ok := ParseByteRange(rangeHdr)
	if !ok {
		return RangeHit{}, false
	}

	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()

	elems := c.byFile[fileKey]
	if len(elems) == 0 {
		return RangeHit{}, false
	}

	if openEnded {
		knownTotal, hasTotal := c.knownSizes[fileKey]
		if !hasTotal || knownTotal <= reqStart {
			return RangeHit{}, false
		}
		reqEnd = knownTotal - 1
	}

	if reqEnd-reqStart+1 > int64(c.maxEntryBytes) {
		return RangeHit{}, false
	}

	var expired []*list.Element
	for _, el := range elems {
		seg := el.Value.(*rangeSegment)
		if now.After(seg.expiresAt) {
			expired = append(expired, el)
			continue
		}
		if reqEnd >= seg.totalSize {
			continue
		}
		if seg.start <= reqStart && reqEnd <= seg.end {
			offStart := int(reqStart - seg.start)
			offEnd := int(reqEnd - seg.start + 1)
			out := make([]byte, offEnd-offStart)
			copy(out, seg.data[offStart:offEnd])
			c.ll.MoveToFront(el)
			return RangeHit{
				Start:       reqStart,
				End:         reqEnd,
				TotalSize:   seg.totalSize,
				ContentType: seg.contentType,
				ETag:        seg.etag,
				Slice:       out,
			}, true
		}
	}

	for _, el := range expired {
		c.removeElement(el)
	}
	return RangeHit{}, false
}

func (c *RangeCache) Put(fileKey string, start, end, totalSize int64, contentType, etag string, data []byte) {
	if len(data) == 0 || len(data) > c.maxEntryBytes {
		return
	}
	if int64(len(data)) != (end - start + 1) {
		return
	}

	copied := make([]byte, len(data))
	copy(copied, data)

	c.mu.Lock()
	defer c.mu.Unlock()

	c.knownSizes[fileKey] = totalSize

	// 替换完全相同或被当前段完全覆盖的旧缓存段
	for _, el := range append([]*list.Element(nil), c.byFile[fileKey]...) {
		seg := el.Value.(*rangeSegment)
		if start <= seg.start && seg.end <= end {
			c.removeElement(el)
		}
	}

	seg := &rangeSegment{
		fileKey:     fileKey,
		start:       start,
		end:         end,
		totalSize:   totalSize,
		contentType: contentType,
		etag:        etag,
		data:        copied,
		expiresAt:   time.Now().Add(c.ttl),
	}
	el := c.ll.PushFront(seg)
	c.byFile[fileKey] = append(c.byFile[fileKey], el)
	c.totalBytes += len(copied)

	for c.ll.Len() > c.maxItems || c.totalBytes > c.maxBytes {
		back := c.ll.Back()
		if back == nil {
			break
		}
		c.removeElement(back)
	}
}

func (c *RangeCache) InvalidateFile(fileKey string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, el := range append([]*list.Element(nil), c.byFile[fileKey]...) {
		c.removeElement(el)
	}
	delete(c.byFile, fileKey)
	delete(c.knownSizes, fileKey)
}

func (c *RangeCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ll.Init()
	c.byFile = make(map[string][]*list.Element)
	c.knownSizes = make(map[string]int64)
	c.totalBytes = 0
}

func (c *RangeCache) removeElement(el *list.Element) {
	c.ll.Remove(el)
	seg := el.Value.(*rangeSegment)
	c.totalBytes -= len(seg.data)
	listForFile := c.byFile[seg.fileKey]
	for i, item := range listForFile {
		if item == el {
			listForFile = append(listForFile[:i], listForFile[i+1:]...)
			break
		}
	}
	if len(listForFile) == 0 {
		delete(c.byFile, seg.fileKey)
	} else {
		c.byFile[seg.fileKey] = listForFile
	}
}

func FormatContentRange(start, end, total int64) string {
	return fmt.Sprintf("bytes %d-%d/%d", start, end, total)
}
