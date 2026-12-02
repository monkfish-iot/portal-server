// SPDX-FileCopyrightText: 2026 MonkFish IoT
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
}

func TestSetAllAndLookup(t *testing.T) {
	c := newRouteCache(UpstreamConfig{}, testLogger())
	c.setAll(map[string]string{"d1": "uuid/portal", "d2": "uuid2/portal"}, 7)
	if code, ok := c.lookup("d1"); !ok || code != "uuid/portal" {
		t.Fatalf("lookup d1: %q %v", code, ok)
	}
	if count, rev, _, _, _ := c.stats(); count != 2 || rev != 7 {
		t.Fatalf("stats: count=%d rev=%d", count, rev)
	}
	if _, ok := c.lookup("missing"); ok {
		t.Fatal("不存在的设备不应命中")
	}
}

func TestIdleAging(t *testing.T) {
	c := newRouteCache(UpstreamConfig{IdleTTL: "30ms"}, testLogger())
	c.put("dev", "uuid/portal", "resolve")
	if _, ok := c.lookup("dev"); !ok {
		t.Fatal("刚写入的缓存应命中")
	}
	time.Sleep(60 * time.Millisecond)
	if _, ok := c.lookup("dev"); ok {
		t.Fatal("空闲超时的缓存应被淘汰")
	}
}

func TestDeleteAndInvalidateByTemplate(t *testing.T) {
	c := newRouteCache(UpstreamConfig{}, testLogger())
	c.setAll(map[string]string{
		"a": "u1/portal",
		"b": "u1/portal",
		"c": "u2/portal",
	}, 1)

	if n := c.delete("a"); n != 1 {
		t.Fatalf("delete a = %d", n)
	}
	if n := c.delete("a"); n != 0 {
		t.Fatalf("重复 delete 应幂等, got %d", n)
	}
	if n := c.deleteByTemplate("u1/portal"); n != 1 {
		t.Fatalf("按模板删除 = %d", n)
	}
	if _, ok := c.lookup("b"); ok {
		t.Fatal("b 应被按模板删除")
	}
	if _, ok := c.lookup("c"); !ok {
		t.Fatal("c 不应被删除")
	}
	if n := c.clear(); n != 1 {
		t.Fatalf("clear = %d", n)
	}
}

func TestAdminDeleteAndInvalidate(t *testing.T) {
	c := newRouteCache(UpstreamConfig{}, testLogger())
	c.setAll(map[string]string{"dev-a": "u1/portal", "dev-b": "u1/portal"}, 1)
	s := &Server{cfg: &Config{}, log: testLogger(), routes: c}
	h := s.adminHandler()

	req := httptest.NewRequest(http.MethodDelete, "/internal/v1/routes/dev-a", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"deleted":1`) {
		t.Fatalf("删除失败: %d %s", rec.Code, rec.Body.String())
	}

	body := `{"template_code":"u1/portal"}`
	req = httptest.NewRequest(http.MethodPost, "/internal/v1/routes/invalidate", strings.NewReader(body))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"deleted":1`) {
		t.Fatalf("按模板失效失败: %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/internal/v1/routes/invalidate", strings.NewReader(`{}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("空参数应拒绝: %d", rec.Code)
	}
}

func TestAdminLookupDoesNotResolve(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"error_code": 0, "body": map[string]string{"template_code": "u/portal"}})
	}))
	defer up.Close()

	c := newRouteCache(UpstreamConfig{ResolveURL: up.URL}, testLogger())
	s := &Server{cfg: &Config{}, log: testLogger(), routes: c}

	req := httptest.NewRequest(http.MethodGet, "/internal/v1/routes/nope", nil)
	rec := httptest.NewRecorder()
	s.adminHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("未命中应 404: %d", rec.Code)
	}
	if hits.Load() != 0 {
		t.Fatal("北向查询不应触发回源")
	}
}

func TestAdminAuth(t *testing.T) {
	c := newRouteCache(UpstreamConfig{}, testLogger())
	s := &Server{cfg: &Config{Admin: AdminConfig{Token: "tk"}}, log: testLogger(), routes: c}

	req := httptest.NewRequest(http.MethodGet, "/internal/v1/status", nil)
	rec := httptest.NewRecorder()
	s.adminHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 token 应 401: %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/internal/v1/status", nil)
	req.Header.Set("Authorization", "Bearer tk")
	rec = httptest.NewRecorder()
	s.adminHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("token 正确应 200: %d %s", rec.Code, rec.Body.String())
	}
}

func TestResolveCachesUpstreamResult(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error_code": 0, "msg": "ok",
			"body": map[string]string{"template_code": "pu/portal"},
		})
	}))
	defer up.Close()

	c := newRouteCache(UpstreamConfig{ResolveURL: up.URL, Timeout: "1s"}, testLogger())
	code, ok := c.resolve(context.Background(), "dev-x")
	if !ok || code != "pu/portal" {
		t.Fatalf("回源失败: %q %v", code, ok)
	}
	if code, ok = c.resolve(context.Background(), "dev-x"); !ok || code != "pu/portal" {
		t.Fatalf("二次回源失败: %q %v", code, ok)
	}
	if _, ok := c.lookup("dev-x"); !ok {
		t.Fatal("回源结果应写入缓存")
	}
	if hits.Load() != 1 {
		t.Fatalf("回源结果未缓存，上游被调用 %d 次", hits.Load())
	}
}

func TestResolveNegativeCache(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer up.Close()

	c := newRouteCache(UpstreamConfig{ResolveURL: up.URL, NegativeTTL: "1m"}, testLogger())
	if _, ok := c.resolve(context.Background(), "missing"); ok {
		t.Fatal("不存在设备不应命中")
	}
	if _, ok := c.resolve(context.Background(), "missing"); ok {
		t.Fatal("不存在设备不应命中")
	}
	if hits.Load() != 1 {
		t.Fatalf("负缓存未生效，上游被调用 %d 次", hits.Load())
	}
}

func TestPullOncePopulatesCache(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error_code": 0, "msg": "ok",
			"body": map[string]any{
				"revision": 3,
				"routes": []map[string]string{
					{"device_id": "dev-a", "template_code": "u1/portal"},
					{"device_id": "bad/id", "template_code": "u2/portal"},
				},
			},
		})
	}))
	defer up.Close()

	c := newRouteCache(UpstreamConfig{RoutesURL: up.URL}, testLogger())
	if err := c.pullOnce(context.Background()); err != nil {
		t.Fatalf("拉取失败: %v", err)
	}
	if code, ok := c.lookup("dev-a"); !ok || code != "u1/portal" {
		t.Fatalf("拉取结果未生效: %q %v", code, ok)
	}
	if _, ok := c.lookup("bad/id"); ok {
		t.Fatal("非法 device_id 应被跳过")
	}
	if count, rev, _, _, _ := c.stats(); count != 1 || rev != 3 {
		t.Fatalf("stats: count=%d rev=%d", count, rev)
	}
}

func TestValidateAdminConfig(t *testing.T) {
	if err := validateAdminConfig(&Config{Admin: AdminConfig{Listen: "0.0.0.0:19091"}}); err == nil {
		t.Fatal("非本机监听且无 token 应报错")
	}
	if err := validateAdminConfig(&Config{Admin: AdminConfig{Listen: "127.0.0.1:19091"}}); err != nil {
		t.Fatalf("本机监听应允许: %v", err)
	}
	if err := validateAdminConfig(&Config{Admin: AdminConfig{Listen: "unix:/run/portal-server/admin.sock"}}); err != nil {
		t.Fatalf("Unix socket 应允许: %v", err)
	}
}
