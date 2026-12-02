// SPDX-FileCopyrightText: 2026 MonkFish IoT
// SPDX-License-Identifier: Apache-2.0

// routes.go —— 设备路由（device_id → 模板 code）的纯内存缓存层：
//
//   - 启动时从 cloudac 拉取全量快照（1000–3000 条），作为初始缓存；
//   - 未命中或缓存空闲老化后，按设备向上游 resolve 接口回源；
//   - 缓存采用 5 分钟滑动老化：5 分钟内无人访问才回收；
//   - cloudac 通过 HTTP 北向接口删除指定缓存，实现模板/归属变更秒级生效；
//   - 低频（默认 30 分钟）全量刷新作为兜底，纠正失效调用丢失导致的陈旧数据。
//
// 上游只读，本服务不持久化业务数据；所有事实以 cloudac 数据库为准。

package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxRoutes       = 1_000_000
	maxNegative     = 10_000
	maxInvalidate   = 100_000
	bodyLimit       = 4 << 20
	upstreamFetchTO = 15 * time.Second
	circuitFailures = 5
	circuitCooldown = 10 * time.Second
	sweepInterval   = time.Minute
)

// cacheEntry 单设备缓存项。lastAccess 用原子值，命中时无需写锁。
type cacheEntry struct {
	code       string
	source     string // pull | resolve
	lastAccess atomic.Int64
}

type routeInflight struct {
	done chan struct{}
	code string
	ok   bool
}

// routeCache 设备路由内存缓存。
type routeCache struct {
	log          *slog.Logger
	cfg          UpstreamConfig
	timeout      time.Duration
	fetchTimeout time.Duration
	interval     time.Duration
	idleTTL      time.Duration
	negTTL       time.Duration

	mu       sync.RWMutex
	routes   map[string]*cacheEntry
	negative map[string]time.Time
	inflight map[string]*routeInflight

	sem    chan struct{}
	client *http.Client

	lastSyncUnix    atomic.Int64
	lastResolveUnix atomic.Int64
	failStreak      atomic.Int32
	circuitUntil    atomic.Int64
	lastError       atomic.Value // string
	revision        atomic.Uint64
}

func newRouteCache(cfg UpstreamConfig, log *slog.Logger) *routeCache {
	parse := func(s string, def time.Duration) time.Duration {
		if strings.TrimSpace(s) == "" {
			return def
		}
		d, err := time.ParseDuration(s)
		if err != nil || d <= 0 {
			return def
		}
		return d
	}
	conc := cfg.Concurrency
	if conc <= 0 {
		conc = 32
	}
	c := &routeCache{
		log:          log,
		cfg:          cfg,
		timeout:      parse(cfg.Timeout, 800*time.Millisecond),
		fetchTimeout: parse(cfg.FetchTimeout, upstreamFetchTO),
		interval:     parse(cfg.Interval, 30*time.Minute),
		idleTTL:      parse(cfg.IdleTTL, 5*time.Minute),
		negTTL:       parse(cfg.NegativeTTL, 30*time.Second),
		routes:       make(map[string]*cacheEntry),
		negative:     make(map[string]time.Time),
		inflight:     make(map[string]*routeInflight),
		sem:          make(chan struct{}, conc),
		client:       &http.Client{},
	}
	c.lastError.Store("")
	return c
}

// ---------------------------------------------------------------------------
// 缓存读写
// ---------------------------------------------------------------------------

// lookup 查缓存；命中时刷新访问时间。空闲超过 idleTTL 的条目视为未命中并删除。
func (c *routeCache) lookup(deviceID string) (string, bool) {
	if deviceID == "" {
		return "", false
	}
	now := time.Now()
	c.mu.RLock()
	e := c.routes[deviceID]
	c.mu.RUnlock()
	if e == nil {
		return "", false
	}
	if now.Sub(time.Unix(0, e.lastAccess.Load())) > c.idleTTL {
		c.mu.Lock()
		if cur := c.routes[deviceID]; cur == e {
			delete(c.routes, deviceID)
			c.updateCountLocked()
		}
		c.mu.Unlock()
		return "", false
	}
	e.lastAccess.Store(now.UnixNano())
	return e.code, true
}

func (c *routeCache) put(deviceID, code, source string) {
	if deviceID == "" || code == "" {
		return
	}
	e := &cacheEntry{code: code, source: source}
	e.lastAccess.Store(time.Now().UnixNano())
	c.mu.Lock()
	c.routes[deviceID] = e
	c.updateCountLocked()
	c.mu.Unlock()
}

// setAll 用全量快照替换缓存（启动拉取与兜底刷新）。
func (c *routeCache) setAll(routes map[string]string, revision uint64) int {
	now := time.Now().UnixNano()
	m := make(map[string]*cacheEntry, len(routes))
	for dev, code := range routes {
		e := &cacheEntry{code: code, source: "pull"}
		e.lastAccess.Store(now)
		m[dev] = e
	}
	c.mu.Lock()
	c.routes = m
	c.updateCountLocked()
	c.mu.Unlock()
	c.revision.Store(revision)
	c.lastSyncUnix.Store(time.Now().Unix())
	routesRevision.Set(float64(revision))
	c.log.Info("路由快照已更新", "revision", revision, "routes", len(m))
	return len(m)
}

func (c *routeCache) delete(deviceID string) int {
	if deviceID == "" {
		return 0
	}
	c.mu.Lock()
	_, ok := c.routes[deviceID]
	if ok {
		delete(c.routes, deviceID)
		c.updateCountLocked()
	}
	c.mu.Unlock()
	return boolToInt(ok)
}

func (c *routeCache) deleteMany(deviceIDs []string) int {
	c.mu.Lock()
	n := 0
	for _, dev := range deviceIDs {
		if _, ok := c.routes[dev]; ok {
			delete(c.routes, dev)
			n++
		}
	}
	if n > 0 {
		c.updateCountLocked()
	}
	c.mu.Unlock()
	return n
}

func (c *routeCache) deleteByTemplate(code string) int {
	c.mu.Lock()
	n := 0
	for dev, e := range c.routes {
		if e.code == code {
			delete(c.routes, dev)
			n++
		}
	}
	if n > 0 {
		c.updateCountLocked()
	}
	c.mu.Unlock()
	return n
}

func (c *routeCache) clear() int {
	c.mu.Lock()
	n := len(c.routes)
	c.routes = make(map[string]*cacheEntry)
	c.updateCountLocked()
	c.mu.Unlock()
	return n
}

func (c *routeCache) updateCountLocked() {
	routesCount.Set(float64(len(c.routes)))
}

// sweepIdle 周期性清理空闲超时的条目（lookup 的惰性清理之外的兜底）。
func (c *routeCache) sweepIdle() {
	cutoff := time.Now().Add(-c.idleTTL).UnixNano()
	c.mu.RLock()
	expired := make([]string, 0, 16)
	for dev, e := range c.routes {
		if e.lastAccess.Load() < cutoff {
			expired = append(expired, dev)
		}
	}
	c.mu.RUnlock()
	if len(expired) == 0 {
		return
	}
	c.mu.Lock()
	for _, dev := range expired {
		if e, ok := c.routes[dev]; ok && e.lastAccess.Load() < cutoff {
			delete(c.routes, dev)
		}
	}
	c.updateCountLocked()
	c.mu.Unlock()
}

func (c *routeCache) stats() (count int, revision uint64, lastSync, lastResolve int64, idleTTL time.Duration) {
	c.mu.RLock()
	count = len(c.routes)
	c.mu.RUnlock()
	return count, c.revision.Load(), c.lastSyncUnix.Load(), c.lastResolveUnix.Load(), c.idleTTL
}

// ---------------------------------------------------------------------------
// 回源解析
// ---------------------------------------------------------------------------

// resolve 未命中时向上游查询设备路由：singleflight + 并发上限 + 负缓存 + 熔断。
func (c *routeCache) resolve(ctx context.Context, deviceID string) (string, bool) {
	if deviceID == "" || strings.TrimSpace(c.cfg.ResolveURL) == "" {
		routeLookups.WithLabelValues("miss", "none").Inc()
		return "", false
	}
	// 已在缓存中则直接返回（resolve 作为“查缓存或回源”的统一入口）。
	if code, ok := c.lookup(deviceID); ok {
		return code, true
	}
	now := time.Now()
	c.mu.RLock()
	exp, neg := c.negative[deviceID]
	c.mu.RUnlock()
	if neg && now.Before(exp) {
		routeLookups.WithLabelValues("miss", "negative").Inc()
		return "", false
	}
	if now.UnixNano() < c.circuitUntil.Load() {
		routeResolve.WithLabelValues("circuit_open").Inc()
		return "", false
	}

	// 同设备并发合并为一次上游请求
	c.mu.Lock()
	if call, ok := c.inflight[deviceID]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.code, call.ok
		case <-ctx.Done():
			routeResolve.WithLabelValues("timeout").Inc()
			return "", false
		}
	}
	call := &routeInflight{done: make(chan struct{})}
	c.inflight[deviceID] = call
	c.mu.Unlock()

	code, found := c.fetchResolve(ctx, deviceID)
	call.code, call.ok = code, found
	close(call.done)

	now = time.Now()
	c.mu.Lock()
	delete(c.inflight, deviceID)
	if !found {
		c.negative[deviceID] = now.Add(c.negTTL)
		c.trimNegativeLocked(now)
	}
	c.mu.Unlock()

	c.lastResolveUnix.Store(now.Unix())
	if found {
		c.put(deviceID, code, "resolve")
		routeLookups.WithLabelValues("miss", "upstream").Inc()
		return code, true
	}
	routeLookups.WithLabelValues("miss", "not_found").Inc()
	return "", false
}

func (c *routeCache) fetchResolve(ctx context.Context, deviceID string) (string, bool) {
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		routeResolve.WithLabelValues("timeout").Inc()
		return "", false
	}

	rctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	url := c.cfg.ResolveURL
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, url+sep+"device_id="+urlQueryEscape(deviceID), nil)
	if err != nil {
		c.noteFailure(err)
		routeResolve.WithLabelValues("error").Inc()
		return "", false
	}
	if c.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		c.noteFailure(err)
		routeResolve.WithLabelValues("error").Inc()
		return "", false
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusNotFound {
		c.noteSuccess()
		routeResolve.WithLabelValues("not_found").Inc()
		return "", false
	}
	if resp.StatusCode != http.StatusOK {
		c.noteFailure(fmt.Errorf("http %d", resp.StatusCode))
		routeResolve.WithLabelValues("error").Inc()
		return "", false
	}
	if code, ok := parseResolveBody(body); ok {
		c.noteSuccess()
		routeResolve.WithLabelValues("ok").Inc()
		return code, true
	}
	c.noteSuccess()
	routeResolve.WithLabelValues("not_found").Inc()
	return "", false
}

// parseResolveBody 兼容 {error_code,msg,body:{template_code}} 与扁平的 {template_code}。
func parseResolveBody(body []byte) (string, bool) {
	var env struct {
		ErrorCode int             `json:"error_code"`
		Body      json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(body, &env); err == nil && len(env.Body) > 0 {
		if env.ErrorCode != 0 {
			return "", false
		}
		var b struct {
			TemplateCode string `json:"template_code"`
		}
		if json.Unmarshal(env.Body, &b) == nil && strings.TrimSpace(b.TemplateCode) != "" {
			return strings.TrimSpace(b.TemplateCode), true
		}
	}
	var flat struct {
		TemplateCode string `json:"template_code"`
	}
	if json.Unmarshal(body, &flat) == nil && strings.TrimSpace(flat.TemplateCode) != "" {
		return strings.TrimSpace(flat.TemplateCode), true
	}
	return "", false
}

func (c *routeCache) noteSuccess() {
	c.failStreak.Store(0)
	c.lastError.Store("")
}

func (c *routeCache) noteFailure(err error) {
	c.lastError.Store(err.Error())
	streak := c.failStreak.Add(1)
	if streak >= circuitFailures {
		c.circuitUntil.Store(time.Now().Add(circuitCooldown).UnixNano())
		c.failStreak.Store(0)
		c.log.Warn("上游解析熔断", "cooldown", circuitCooldown, "err", err)
	}
	c.log.Warn("上游解析失败", "err", err)
}

// trimNegativeLocked 控制负缓存规模。
func (c *routeCache) trimNegativeLocked(now time.Time) {
	if len(c.negative) <= maxNegative {
		return
	}
	for k, exp := range c.negative {
		if now.After(exp) {
			delete(c.negative, k)
		}
	}
	if len(c.negative) > maxNegative {
		c.negative = make(map[string]time.Time)
	}
}

// ---------------------------------------------------------------------------
// 启动拉取与低频兜底刷新
// ---------------------------------------------------------------------------

// startBackground 启动时拉取全量快照，之后周期性兜底刷新，并每分钟清理空闲缓存。
func (c *routeCache) startBackground(ctx context.Context) {
	go func() {
		t := time.NewTicker(sweepInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c.sweepIdle()
			}
		}
	}()
	if strings.TrimSpace(c.cfg.RoutesURL) == "" {
		return
	}
	go func() {
		backoff := 2 * time.Second
		for {
			if err := c.pullOnce(ctx); err == nil {
				break
			} else {
				c.log.Warn("启动拉取路由失败，稍后重试", "err", err, "backoff", backoff)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < time.Minute {
				backoff *= 2
			}
		}
	}()
	go func() {
		t := time.NewTicker(c.interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := c.pullOnce(ctx); err != nil {
					c.log.Warn("兜底全量刷新失败", "err", err)
				}
			}
		}
	}()
}

func (c *routeCache) pullOnce(ctx context.Context) error {
	rev, routes, err := c.fetchAll(ctx)
	if err != nil {
		routeSyncs.WithLabelValues("pull", "error").Inc()
		return err
	}
	c.setAll(routes, rev)
	routeSyncs.WithLabelValues("pull", "ok").Inc()
	return nil
}

func (c *routeCache) fetchAll(ctx context.Context) (uint64, map[string]string, error) {
	rctx, cancel := context.WithTimeout(ctx, c.fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, c.cfg.RoutesURL, nil)
	if err != nil {
		return 0, nil, err
	}
	if c.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, bodyLimit+1))
	if err != nil {
		return 0, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return 0, nil, fmt.Errorf("上游返回 HTTP %d", resp.StatusCode)
	}
	return parseRoutesBody(body)
}

// parseRoutesBody 解析 {error_code,msg,body:{revision,routes:[...]}}。
func parseRoutesBody(body []byte) (uint64, map[string]string, error) {
	var env struct {
		ErrorCode int             `json:"error_code"`
		Msg       string          `json:"msg"`
		Body      json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return 0, nil, fmt.Errorf("解析上游快照失败: %w", err)
	}
	if env.ErrorCode != 0 {
		return 0, nil, fmt.Errorf("上游返回错误 %d: %s", env.ErrorCode, env.Msg)
	}
	if len(env.Body) == 0 {
		return 0, nil, errors.New("上游快照缺少 body")
	}
	var b routesBody
	if err := json.Unmarshal(env.Body, &b); err != nil {
		return 0, nil, fmt.Errorf("解析上游快照 body 失败: %w", err)
	}
	return b.Revision, indexRoutes(b.Routes), nil
}

// indexRoutes 把条目列表转为映射，跳过非法条目（不阻断整份快照）。
func indexRoutes(items []routeItem) map[string]string {
	m := make(map[string]string, len(items))
	for _, it := range items {
		dev := strings.TrimSpace(it.DeviceID)
		code := strings.TrimSpace(it.TemplateCode)
		if !validDeviceID(dev) || !validCode(code) {
			continue
		}
		m[dev] = code
	}
	return m
}

// ---------------------------------------------------------------------------
// HTTP 北向控制接口
// ---------------------------------------------------------------------------

type routeItem struct {
	DeviceID     string `json:"device_id"`
	TemplateCode string `json:"template_code"`
	TenantID     string `json:"tenant_id,omitempty"`
	PortalUUID   string `json:"portal_uuid,omitempty"`
}

type routesBody struct {
	Revision uint64      `json:"revision"`
	Routes   []routeItem `json:"routes"`
}

type invalidateRequest struct {
	DeviceIDs    []string `json:"device_ids"`
	TemplateCode string   `json:"template_code"`
	All          bool     `json:"all"`
}

func validDeviceID(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return false
		}
	}
	return true
}

// adminHandler 北向控制入口：仅本机监听，可选 Bearer Token。
func (s *Server) adminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/v1/status", s.handleAdminStatus)
	mux.HandleFunc("/internal/v1/routes/invalidate", s.handleInvalidate)
	mux.HandleFunc("/internal/v1/routes/", s.handleRouteOne)
	mux.HandleFunc("/healthz", s.handleHealthz)
	return s.adminAuth(mux)
}

func (s *Server) adminAuth(next http.Handler) http.Handler {
	token := strings.TrimSpace(s.cfg.Admin.Token)
	if token == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(got)), []byte(token)) != 1 {
			writeEnvelope(w, http.StatusUnauthorized, 401, "unauthorized", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleAdminStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeEnvelope(w, http.StatusMethodNotAllowed, 405, "method not allowed", nil)
		return
	}
	count, rev, lastSync, lastResolve, idleTTL := s.routes.stats()
	writeEnvelope(w, http.StatusOK, 0, "ok", map[string]any{
		"count":             count,
		"revision":          rev,
		"idle_ttl":          idleTTL.String(),
		"last_sync_at":      unixRFC3339(lastSync),
		"last_resolve_at":   unixRFC3339(lastResolve),
		"circuit_open":      time.Now().UnixNano() < s.routes.circuitUntil.Load(),
		"upstream_enabled":  strings.TrimSpace(s.cfg.Upstream.ResolveURL) != "",
		"refresh_enabled":   strings.TrimSpace(s.cfg.Upstream.RoutesURL) != "",
	})
}

// handleRouteOne GET 只查缓存（不触发回源）；DELETE 删除该设备缓存。
func (s *Server) handleRouteOne(w http.ResponseWriter, r *http.Request) {
	dev := strings.Trim(strings.TrimPrefix(r.URL.Path, "/internal/v1/routes/"), "/")
	if dev == "" {
		writeEnvelope(w, http.StatusBadRequest, 400, "缺少 device_id", nil)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if code, ok := s.routes.lookup(dev); ok {
			writeEnvelope(w, http.StatusOK, 0, "ok", map[string]any{
				"device_id": dev, "template_code": code,
			})
			return
		}
		writeEnvelope(w, http.StatusNotFound, 404, "缓存中不存在该设备", map[string]any{"device_id": dev})
	case http.MethodDelete:
		n := s.routes.delete(dev)
		routeInvalidations.WithLabelValues("device").Inc()
		s.log.Info("缓存失效", "scope", "device", "device_id", dev, "deleted", n)
		writeEnvelope(w, http.StatusOK, 0, "ok", map[string]any{"deleted": n})
	default:
		w.Header().Set("Allow", "GET, HEAD, DELETE")
		writeEnvelope(w, http.StatusMethodNotAllowed, 405, "method not allowed", nil)
	}
}

// handleInvalidate 批量失效：device_ids / template_code / all 三选一。
func (s *Server) handleInvalidate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeEnvelope(w, http.StatusMethodNotAllowed, 405, "method not allowed", nil)
		return
	}
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, bodyLimit+1))
	if err != nil {
		writeEnvelope(w, http.StatusBadRequest, 400, "读取请求体失败", nil)
		return
	}
	if len(body) > bodyLimit {
		writeEnvelope(w, http.StatusRequestEntityTooLarge, 413, "请求体过大", nil)
		return
	}
	var req invalidateRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeEnvelope(w, http.StatusBadRequest, 400, "请求体不是合法 JSON", nil)
		return
	}
	switch {
	case req.All:
		n := s.routes.clear()
		routeInvalidations.WithLabelValues("all").Inc()
		s.log.Info("缓存失效", "scope", "all", "deleted", n)
		writeEnvelope(w, http.StatusOK, 0, "ok", map[string]any{"deleted": n, "scope": "all"})
	case strings.TrimSpace(req.TemplateCode) != "":
		code := strings.TrimSpace(req.TemplateCode)
		if !validCode(code) {
			writeEnvelope(w, http.StatusBadRequest, 400, "template_code 非法", nil)
			return
		}
		n := s.routes.deleteByTemplate(code)
		routeInvalidations.WithLabelValues("template").Inc()
		s.log.Info("缓存失效", "scope", "template", "template_code", code, "deleted", n)
		writeEnvelope(w, http.StatusOK, 0, "ok", map[string]any{"deleted": n, "scope": "template"})
	case len(req.DeviceIDs) > 0:
		if len(req.DeviceIDs) > maxInvalidate {
			writeEnvelope(w, http.StatusBadRequest, 400, fmt.Sprintf("device_ids 超过上限 %d", maxInvalidate), nil)
			return
		}
		n := s.routes.deleteMany(req.DeviceIDs)
		routeInvalidations.WithLabelValues("devices").Inc()
		s.log.Info("缓存失效", "scope", "devices", "requested", len(req.DeviceIDs), "deleted", n)
		writeEnvelope(w, http.StatusOK, 0, "ok", map[string]any{"deleted": n, "scope": "devices"})
	default:
		writeEnvelope(w, http.StatusBadRequest, 400, "需指定 device_ids / template_code / all 之一", nil)
	}
}

func writeEnvelope(w http.ResponseWriter, status, code int, msg string, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error_code": code,
		"msg":        msg,
		"body":       body,
	})
}

func unixRFC3339(sec int64) string {
	if sec <= 0 {
		return ""
	}
	return time.Unix(sec, 0).Format(time.RFC3339)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// startAdmin 启动北向监听：支持 "127.0.0.1:19091" 与 "unix:/path"。
func (s *Server) startAdmin(ctx context.Context) {
	addr := strings.TrimSpace(s.cfg.Admin.Listen)
	if addr == "" {
		return
	}
	var ln net.Listener
	var err error
	if strings.HasPrefix(addr, "unix:") {
		sock := strings.TrimPrefix(addr, "unix:")
		_ = os.Remove(sock)
		ln, err = net.Listen("unix", sock)
		if err == nil {
			_ = os.Chmod(sock, 0o660)
		}
	} else {
		ln, err = net.Listen("tcp", addr)
	}
	if err != nil {
		s.log.Error("北向接口监听失败", "listen", addr, "err", err)
		return
	}
	s.log.Info("北向接口已启动", "listen", addr, "auth", s.cfg.Admin.Token != "")
	srv := &http.Server{Handler: s.adminHandler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		s.log.Error("北向接口退出", "err", err)
	}
}

// validateAdminConfig 拒绝把无鉴权的北向接口暴露到非本机 TCP。
func validateAdminConfig(cfg *Config) error {
	addr := strings.TrimSpace(cfg.Admin.Listen)
	if addr == "" || strings.HasPrefix(addr, "unix:") {
		return nil
	}
	if strings.TrimSpace(cfg.Admin.Token) != "" {
		return nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("admin.listen 格式非法: %w", err)
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.IsUnspecified() || !ip.IsLoopback() {
		return errors.New("admin.listen 绑定非本机地址时必须配置 admin.token")
	}
	return nil
}

// urlQueryEscape 避免额外引入 net/url 依赖的语义差异。
func urlQueryEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9',
			ch == '-', ch == '_', ch == '.', ch == '~':
			b.WriteByte(ch)
		default:
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}
