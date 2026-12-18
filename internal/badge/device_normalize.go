package badge

import (
	"fmt"
	"strings"
	"time"
)

// onlineWindow 是"在线"的统一阈值（服务端算，前端不算）：最近心跳在 15 分钟内。
const onlineWindow = 15 * time.Minute

// HealthCheck 是统一健康检查里的单项（手表 / 工牌厂家检测都映射成这个形状）。
type HealthCheck struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	OK     *bool  `json:"ok,omitempty"`
	Value  string `json:"value,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// HealthSummary 是设备健康的统一输出形状。
type HealthSummary struct {
	State     string        `json:"state"`  // unknown/checking/healthy/warning/error
	Source    string        `json:"source"` // watch/vendor
	Checks    []HealthCheck `json:"checks"`
	CheckedAt *time.Time    `json:"checked_at,omitempty"`
}

// BindingSummary 是设备当前归属的统一输出形状。
type BindingSummary struct {
	Bound        bool    `json:"bound"`
	TenantID     *int64  `json:"tenant_id,omitempty"`
	TenantName   *string `json:"tenant_name,omitempty"`
	EmployeeID   *int64  `json:"employee_id,omitempty"`
	EmployeeName *string `json:"employee_name,omitempty"`
}

// CheckSummary 是检测流程的当前状态（pending 在跑 / passed / failed）。
type CheckSummary struct {
	State      string     `json:"state"` // idle / pending / passed / failed
	CommandID  *int64     `json:"command_id,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

func boolPtr(v bool) *bool { return &v }

// normalizeBadgeDeviceV2Fields 给设备补上服务端算好的规范字段（online/battery/health/binding/check）。
// 前端只用这些字段，不再自己按阈值或字段回退推导。
func normalizeBadgeDeviceV2Fields(item *BadgeDeviceV2) {
	if item == nil {
		return
	}
	if item.DeviceType == "" {
		item.DeviceType = "badge"
	}
	// online：最近心跳在 15 分钟内。
	if item.LastOnlineAt != nil && time.Since(*item.LastOnlineAt) <= onlineWindow {
		item.Online = true
	}
	item.LastSeenAt = item.LastOnlineAt
	// battery：只接受 0..100，其余当未知。
	if item.BatteryLevel != nil && *item.BatteryLevel >= 0 && *item.BatteryLevel <= 100 {
		b := *item.BatteryLevel
		item.Battery = &b
	}
	// binding：机构和员工都有才算已绑定。
	item.Binding = &BindingSummary{
		Bound:        item.CurrentTenantID != nil && item.CurrentEmployeeID != nil,
		TenantID:     item.CurrentTenantID,
		TenantName:   item.CurrentTenantName,
		EmployeeID:   item.CurrentEmployeeID,
		EmployeeName: item.CurrentEmployeeName,
	}
	// health：把两种来源映射成同一串 checks。
	item.Health = buildHealthSummary(item)
	// check：来自 health_check_result 的 pending，或最近结果。
	item.Check = buildCheckSummary(item)
}

func buildHealthSummary(item *BadgeDeviceV2) *HealthSummary {
	raw := item.HealthCheckResult
	h := &HealthSummary{State: "unknown", Source: "watch", Checks: []HealthCheck{}, CheckedAt: item.LastHealthCheckAt}
	if len(raw) == 0 {
		return h
	}
	if v, ok := raw["pending"].(bool); ok {
		if v {
			h.State = "checking"
			return h
		}
	}
	// 手表检测结果（{pass, checks:{...}}）优先，其次工牌厂家结果（device_exists/online/recording_test...）。
	if checks, ok := raw["checks"].(map[string]interface{}); ok {
		h.Source = "watch"
		pass, _ := raw["pass"].(bool)
		h.State = healthState(pass)
		add := func(key, label, mkey, valKey string) {
			if okv, ok := checks[mkey].(bool); ok {
				hc := HealthCheck{Key: key, Label: label, OK: boolPtr(okv)}
				if valKey != "" {
					if v, has := checks[valKey]; has && v != nil {
						hc.Value = fmt.Sprintf("%v", v)
					}
				}
				h.Checks = append(h.Checks, hc)
			}
		}
		add("online", "在线", "online", "")
		add("battery", "电量", "battery_ok", "battery")
		add("firmware", "固件", "firmware_ok", "firmware_version")
		add("recording_test", "录音测试", "recording_test_ok", "recording_test_status")
		return h
	}
	// 工牌厂家检测结果。
	h.Source = "vendor"
	if v, ok := raw["device_exists"].(bool); ok {
		h.Checks = append(h.Checks, HealthCheck{Key: "device_exists", Label: "厂家登记", OK: boolPtr(v)})
	}
	if v, ok := raw["online"].(bool); ok {
		h.Checks = append(h.Checks, HealthCheck{Key: "online", Label: "在线", OK: boolPtr(v)})
	}
	if rt, ok := raw["recording_test"].(map[string]interface{}); ok {
		start, _ := rt["start"].(bool)
		stop, _ := rt["stop"].(bool)
		callback, _ := rt["callback"].(bool)
		if _, has := rt["start"]; has {
			okv := start && stop && callback
			hc := HealthCheck{Key: "recording_test", Label: "录音测试", OK: boolPtr(okv)}
			if !okv {
				if e, has := raw["start_recording_error"].(string); has && e != "" {
					hc.Detail = e
				} else if e, has := raw["stop_recording_error"].(string); has && e != "" {
					hc.Detail = e
				}
			}
			h.Checks = append(h.Checks, hc)
		}
	}
	if rawHealth, ok := item.HealthHealthStatusString(); ok {
		h.State = rawHealth
	} else {
		h.State = "unknown"
	}
	return h
}

// HealthHealthStatusString 把 health_status 规范成健康状态值。
func (item *BadgeDeviceV2) HealthHealthStatusString() (string, bool) {
	switch strings.ToLower(strings.TrimSpace(item.HealthLevel)) {
	case "healthy":
		return "healthy", true
	case "warning":
		return "warning", true
	case "error":
		return "error", true
	}
	return "", false
}

func healthState(pass bool) string {
	if pass {
		return "healthy"
	}
	return "warning"
}

func buildCheckSummary(item *BadgeDeviceV2) *CheckSummary {
	c := &CheckSummary{State: "idle"}
	if len(item.HealthCheckResult) == 0 {
		return c
	}
	if v, ok := item.HealthCheckResult["pending"].(bool); ok && v {
		c.State = "pending"
		if idv, ok := item.HealthCheckResult["command_id"].(float64); ok {
			id := int64(idv)
			c.CommandID = &id
		}
		return c
	}
	if pass, ok := item.HealthCheckResult["pass"].(bool); ok {
		if pass {
			c.State = "passed"
		} else {
			c.State = "failed"
		}
	}
	return c
}
