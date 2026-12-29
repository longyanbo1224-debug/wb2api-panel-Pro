// device_token_supplier.go 网关内置的设备令牌供给器（本机 Windows 部署用）。
//
// 上游 5.13.x 要求出站请求带 X-Device-Token（v3: 前缀，约 1.2KB），令牌由官方
// 桌面端 Turing SDK 向 tdid.m.qq.com 实时签发；官方 5.13.2 的软过期周期为
// DEFAULT_REFRESH_INTERVAL_MS=300000（5 分钟，后台刷新不阻塞请求，失败退避 30s→300s）。
// 静态落盘文件会过期，而外部计划任务在受限环境未必可用，因此网关可配置一个
// 刷新脚本，由进程内 goroutine 定期调用 node 执行并更新内存槽位，零外部依赖。
//
// 默认关闭（script 为空不启动），Docker/Alpine 部署不受影响。
package upstream

import (
	"context"
	"log"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	// defaultDeviceTokenRefresh 内置供给器默认刷新周期（与官方端 5 分钟软过期对齐）。
	defaultDeviceTokenRefresh = 5 * time.Minute
	deviceTokenScriptTimeout  = 60 * time.Second
)

type deviceTokenSlot struct {
	mu      sync.RWMutex
	token   string
	started bool
}

var dtSlot = &deviceTokenSlot{}

// StartDeviceTokenSupplier 启动后台令牌供给循环；script 或 out 为空时静默不启动。
// 重复调用幂等（进程内只起一个循环）。失败只记日志、保留旧令牌，不清空槽位。
func StartDeviceTokenSupplier(script, out string, interval time.Duration) {
	if strings.TrimSpace(script) == "" || strings.TrimSpace(out) == "" {
		return
	}
	if interval <= 0 {
		interval = defaultDeviceTokenRefresh
	}
	if !dtSlot.startOnce() {
		return
	}
	go deviceTokenSupplyLoop(script, out, interval)
}

var dtSlotStartMu sync.Mutex

func (s *deviceTokenSlot) startOnce() bool {
	dtSlotStartMu.Lock()
	defer dtSlotStartMu.Unlock()
	if s.started {
		return false
	}
	s.started = true
	return true
}

func deviceTokenSupplyLoop(script, out string, interval time.Duration) {
	refresh := func() {
		ctx, cancel := context.WithTimeout(context.Background(), deviceTokenScriptTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "node", script, out)
		b, err := cmd.CombinedOutput()
		if err != nil {
			msg := strings.TrimSpace(string(b))
			if len(msg) > 240 {
				msg = msg[:240]
			}
			log.Printf("device token supplier: 刷新失败: %v (%s)", err, msg)
			return
		}
		tok, err := readTrimmedFile(out, deviceTokenFileMaxLen)
		if err != nil || !strings.HasPrefix(strings.ToLower(tok), "v3:") {
			log.Printf("device token supplier: 令牌文件无效（len=%d）", len(tok))
			return
		}
		dtSlot.mu.Lock()
		dtSlot.token = tok
		dtSlot.mu.Unlock()
		log.Printf("device token supplier: 已刷新 X-Device-Token（len=%d）", len(tok))
	}
	refresh()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for range ticker.C {
		refresh()
	}
}

// suppliedDeviceToken 返回内存槽位中的当前令牌；未启动或未成功时为空。
func suppliedDeviceToken() string {
	dtSlot.mu.RLock()
	defer dtSlot.mu.RUnlock()
	return dtSlot.token
}
