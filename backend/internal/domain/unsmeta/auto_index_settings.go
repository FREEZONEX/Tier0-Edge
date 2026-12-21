package unsmeta

import (
	"context"
	"sync/atomic"
	"time"
)

// 自动索引开关（按租户）：off 不采集不执行，声明的普通索引按旧方式建；advise 只采集、只写建议；auto 采集、建议并执行。
const (
	AutoIndexModeOff    = "off"
	AutoIndexModeAdvise = "advise"
	AutoIndexModeAuto   = "auto"
)

// AutoIndexSettings 由 unsv2 在启动时注入；没有注入时一律 auto、Asia/Shanghai。
type AutoIndexSettings struct {
	// Mode 按租户号返回开关
	Mode func(tenant string) string
	// Location 按租户号返回施工窗口（当地 0–6 点）的时区
	Location func(tenant string) *time.Location
}

var autoIndexSettings atomic.Pointer[AutoIndexSettings]

// SetAutoIndexSettings 注入按租户的开关与时区
func SetAutoIndexSettings(settings AutoIndexSettings) { autoIndexSettings.Store(&settings) }

// AutoIndexModeOf 返回 ctx 所属租户的自动索引开关
func AutoIndexModeOf(ctx context.Context) string {
	return autoIndexModeForTenant("1")
}

func autoIndexModeForTenant(tenant string) string {
	if settings := autoIndexSettings.Load(); settings != nil && settings.Mode != nil {
		switch mode := settings.Mode(tenant); mode {
		case AutoIndexModeOff, AutoIndexModeAdvise, AutoIndexModeAuto:
			return mode
		}
	}
	return AutoIndexModeAuto
}

var defaultAutoIndexLocation = func() *time.Location {
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("Asia/Shanghai", 8*3600)
	}
	return location
}()

func autoIndexLocation(ctx context.Context) *time.Location {
	if settings := autoIndexSettings.Load(); settings != nil && settings.Location != nil {
		if location := settings.Location("1"); location != nil {
			return location
		}
	}
	return defaultAutoIndexLocation
}

// autoIndexNow 是顾问与统计用的时钟；测试用它加速 14 天、24 小时等规则
var autoIndexNow = time.Now

// SetAutoIndexClockForTest 替换顾问时钟，返回恢复函数；只给测试用
func SetAutoIndexClockForTest(now func() time.Time) func() {
	previous := autoIndexNow
	autoIndexNow = now
	return func() { autoIndexNow = previous }
}
