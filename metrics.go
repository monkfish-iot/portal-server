// SPDX-FileCopyrightText: 2026 MonkFish IoT
// SPDX-License-Identifier: Apache-2.0

// metrics.go —— portal-server 的 Prometheus 指标层：
// 指标定义 + /metrics 端点（默认仅 127.0.0.1 可访问，可配 whitelist/BasicAuth）
// + 入口页/静态资源打点辅助。

package main

import (
	"net"
	"net/http"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	registry = prometheus.NewRegistry()

	// entryRequests 入口页请求数。result=ok/template_not_found/error
	entryRequests = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "monkfish_portal_server_entry_requests_total",
			Help: "Portal entry page requests by result",
		},
		[]string{"result"},
	)
	// entryDuration 入口页处理耗时（含磁盘读取 + base 注入）
	entryDuration = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "monkfish_portal_server_entry_duration_seconds",
			Help:    "Portal entry page handling duration",
			Buckets: []float64{0.002, 0.005, 0.01, 0.05, 0.1},
		},
	)
	// staticRequests 静态资源请求数（/p/ 前缀，X-Accel 模式下应为 0）
	staticRequests = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "monkfish_portal_server_static_requests_total",
			Help: "Static asset requests by result",
		},
		[]string{"result"},
	)
	// templatesCount 磁盘上可用的模板数量（/metrics 刷新时更新）
	templatesCount = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "monkfish_portal_server_templates",
			Help: "Available portal templates on disk",
		},
	)
	// xAccelMode 1=X-Accel 模式开启，0=base 模式
	xAccelMode = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "monkfish_portal_server_x_accel_mode",
			Help: "1=X-Accel mode enabled, 0=base mode",
		},
	)
	// infoGauge 静态服务信息，恒为 1。version=进程版本
	infoGauge = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "monkfish_portal_server_info",
			Help: "Static service info (always 1)",
		},
		[]string{"version"},
	)
	// routeLookups 设备路由命中情况。result=hit/miss，source=memory/resolved/upstream/negative/none/not_found
	routeLookups = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "monkfish_portal_server_route_lookups_total",
			Help: "Device route lookups by result and source",
		},
		[]string{"result", "source"},
	)
	// routeResolve 回源解析结果。result=ok/not_found/error/timeout/circuit_open
	routeResolve = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "monkfish_portal_server_route_resolve_total",
			Help: "Upstream route resolve attempts by result",
		},
		[]string{"result"},
	)
	// routeSyncs 路由快照同步结果。source=push/pull，result=ok/skipped/error
	routeSyncs = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "monkfish_portal_server_route_syncs_total",
			Help: "Route snapshot syncs by source and result",
		},
		[]string{"source", "result"},
	)
	// routesCount 当前内存路由条数
	routesCount = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "monkfish_portal_server_routes",
			Help: "Device routes currently held in memory",
		},
	)
	// routesRevision 当前路由快照版本
	routesRevision = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "monkfish_portal_server_routes_revision",
			Help: "Current device route snapshot revision",
		},
	)
	// routeInvalidations 北向缓存失效调用次数。scope=device/devices/template/all
	routeInvalidations = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "monkfish_portal_server_route_invalidations_total",
			Help: "Cache invalidation calls by scope",
		},
		[]string{"scope"},
	)
)

func init() {
	registry.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	registry.MustRegister(collectors.NewGoCollector())
	registry.MustRegister(entryRequests, entryDuration, staticRequests,
		templatesCount, xAccelMode, infoGauge,
		routeLookups, routeResolve, routeSyncs, routesCount, routesRevision, routeInvalidations)
}

// SetInfo 启动时设置静态信息指标。
func SetInfo(version string, xAccel bool) {
	infoGauge.WithLabelValues(version).Set(1)
	if xAccel {
		xAccelMode.Set(1)
	} else {
		xAccelMode.Set(0)
	}
}

// metricsHandler 返回 /metrics 处理器：先刷新模板数量，再输出全部指标。
func (s *Server) metricsHandler() http.Handler {
	inner := promhttp.HandlerFor(registry, promhttp.HandlerOpts{
		ErrorHandling: promhttp.ContinueOnError,
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		templatesCount.Set(float64(len(s.listTemplates())))
		inner.ServeHTTP(w, r)
	})
}

// metricsACL 限制 /metrics 来源 IP。whitelist 为空时默认只允许本机
// （127.0.0.1 / ::1）。条目支持单 IP 与 CIDR。
func metricsACL(next http.Handler, whitelist []string) http.Handler {
	if len(whitelist) == 0 {
		whitelist = []string{"127.0.0.1", "::1"}
	}
	var nets []*net.IPNet
	for _, entry := range whitelist {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			if _, n, err := net.ParseCIDR(entry); err == nil {
				nets = append(nets, n)
			}
			continue
		}
		if ip := net.ParseIP(entry); ip != nil {
			mask := net.CIDRMask(128, 128)
			if ip.To4() != nil {
				mask = net.CIDRMask(32, 32)
			}
			nets = append(nets, &net.IPNet{IP: ip, Mask: mask})
		}
	}
	// 全部条目非法时回退仅本机，避免误放开
	if len(nets) == 0 {
		nets = append(nets, &net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(32, 32)})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		ip := net.ParseIP(host)
		if ip == nil {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		for _, n := range nets {
			if n.Contains(ip) {
				next.ServeHTTP(w, r)
				return
			}
		}
		http.Error(w, "forbidden", http.StatusForbidden)
	})
}

// metricsBasicAuth 可选的 Basic Auth 第二道闸（username/password 均非空时启用）。
func metricsBasicAuth(next http.Handler, user, pass string) http.Handler {
	if user == "" && pass == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != user || p != pass {
			w.Header().Set("WWW-Authenticate", `Basic realm="metrics"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
