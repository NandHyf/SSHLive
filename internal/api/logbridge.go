// 事件→日志桥:把连接池事件按 D5 定案口径映射为领域记录,交给 logging.Sink
// (ADR-0071 ④:logbridge 只发布事件给 Sink,不直接写库、不直接广播 log-append)。
// M10 以 connections.WithEmitter(api.LogBridge(sink, bus)) 装配;本包只做映射与原始事件转发。
package api

import (
	"encoding/json"
	"fmt"

	"sshlive/internal/connections"
	"sshlive/internal/events"
	"sshlive/internal/logging"
)

// LogBridge 返回注入连接池的事件回调(锁外触发,connections 保证)。
// 每个池事件双写总线:① 领域记录交 Sink(由 Sink 广播 log_appended);
// ② 原始事件原样转发(SSE devices-snapshot 的触发源,见 sse.go deviceEvents)。
// ADR-0069:task_registered 是通道级噪音,只转原始事件、不写日志;必须在 recordOf
// 之前分流,否则设备快照会断裂。
func LogBridge(sink *logging.Sink, bus *events.Bus) func(connections.Event) {
	return func(ev connections.Event) {
		if ev.Type == connections.EvTaskRegistered {
			bus.Publish(ev.Type, ev.DeviceKey, ev)
			return
		}
		rec, err := recordOf(ev)
		if err != nil {
			return // 词表外事件:忽略
		}
		sink.Emit(rec)
		bus.Publish(ev.Type, ev.DeviceKey, ev) // 原始设备事件(快照触发)
	}
}

// EmitRecord 把一条已构造好的领域记录交给 Sink(同步,返回 id)。
// 理想设计:deviceKey 作为总线信封的关联键显式交给 Sink。
// 实际实现:deviceKey 参数未被使用,Sink 从 rec.Addr 取关联键发布 log_appended。
func EmitRecord(sink *logging.Sink, deviceKey string, rec logging.Record) (int64, error) {
	id, err := sink.EmitSync(rec)
	return id, err
}

// EmitAppLog 写入一条应用事件日志并广播(logs 页「应用事件」分类,进程生命周期用)。
// summary 是英文原文,args 是与 i18n 模板共享的插值参数。
func EmitAppLog(sink *logging.Sink, level, eventType, summary string, args map[string]any) {
	_, _ = EmitRecord(sink, "", logging.Record{
		Source:    logging.SourceBackend,
		Category:  logging.CategoryApp,
		Level:     level,
		EventType: eventType,
		Summary:   summary,
		Args:      args,
	})
}

// recordOf 按 D5 定案映射(解读 1,ADR-0069 修订):每次尝试失败=1 条 error(failed 类);
// 每次进入重试=1 条 warning(retrying 类);主机连接状态切换=1 条 info(idle 类);
// 任务登记不落日志(LogBridge 已分流);正常停止=1 条 info(stopped 类)。
// level 只表严重度:info 覆盖各状态类,色条由前端按 category→tone 统一映射。
func recordOf(ev connections.Event) (logging.Record, error) {
	rec := logging.Record{
		Source: logging.SourceBackend,
		Addr:   ev.DeviceKey,
		Code:   ev.Code,
		Args:   ev.Args,
	}
	switch ev.Type {
	case connections.EvAttemptFailed:
		rec.Category, rec.Level, rec.EventType, rec.Summary =
			logging.CategoryFailed, logging.LevelError, "attempt_failed", ev.Message
	case connections.EvRetry:
		rec.Category, rec.Level, rec.EventType, rec.Summary =
			logging.CategoryRetrying, logging.LevelWarning, "retry", ev.Message
	case connections.EvDead:
		rec.Category, rec.Level, rec.EventType, rec.Summary =
			logging.CategoryFailed, logging.LevelError, "dead", ev.Message
	case connections.EvActive:
		summary := ev.Message
		if summary == "" {
			summary = "Connection established"
		}
		rec.Category, rec.Level, rec.EventType, rec.Summary =
			logging.CategoryIdle, logging.LevelInfo, "connected", summary
	case connections.EvDropped:
		rec.Category, rec.Level, rec.EventType, rec.Summary =
			logging.CategoryStopped, logging.LevelInfo, "dropped", ev.Message
	case connections.EvChannelReleased:
		summary := ev.Message
		if summary == "" {
			summary = "Channel released"
		}
		rec.Category, rec.Level, rec.EventType, rec.Summary =
			logging.CategoryIdle, logging.LevelInfo, "channel_released", summary
	default:
		return logging.Record{}, fmt.Errorf("未知事件类型 %q", ev.Type)
	}
	if ev.LogEventType != "" {
		rec.EventType = ev.LogEventType
	}

	// ref 关联标识(§13.7):device_key/connection_id/channel_id
	ref := map[string]any{}
	if ev.DeviceKey != "" {
		ref["device_key"] = ev.DeviceKey
	}
	if ev.ConnID != "" {
		ref["connection_id"] = ev.ConnID
	}
	if ev.ChannelID != 0 {
		ref["channel_id"] = ev.ChannelID
	}
	if len(ref) > 0 {
		if b, err := json.Marshal(ref); err == nil {
			rec.Ref = string(b)
		}
	}
	return rec, nil
}
