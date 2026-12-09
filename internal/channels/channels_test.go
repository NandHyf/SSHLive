package channels

import (
	"fmt"
	"testing"
)

// D4:三段全空 → 英文占位文案且仍计入任务数(存在即计数)。
func TestTaskLabelPlaceholder(t *testing.T) {
	if got := (Task{}).Label(); got != "Unknown task (not reported)" {
		t.Errorf("空任务应显示占位文案, 得 %q", got)
	}
	if (Task{}).Known() {
		t.Error("空任务不应视为已上报")
	}
}

func TestTaskLabelJoin(t *testing.T) {
	cases := []struct {
		task Task
		want string
	}{
		{Task{AgentName: "DeepSeek Harness", TaskName: "代码审查", SessionID: "s-1"}, "DeepSeek Harness · 代码审查 · s-1"},
		{Task{AgentName: "ZCode"}, "ZCode"},
		{Task{SessionID: "s-9"}, "s-9"},
	}
	for _, c := range cases {
		if got := c.task.Label(); got != c.want {
			t.Errorf("Label(%+v) = %q, 期望 %q", c.task, got, c.want)
		}
		if !c.task.Known() {
			t.Errorf("非空任务应视为已上报: %+v", c.task)
		}
	}
}

func TestNextIDAndKey(t *testing.T) {
	a, b := NextID(), NextID()
	if b != a+1 {
		t.Errorf("ID 应严格自增: %d -> %d", a, b)
	}
	c := Channel{ID: a, ConnID: "192.168.3.2:9901#1", SlotIdx: 3}
	if want := fmt.Sprintf("ch%d@192.168.3.2:9901#1#%d", a, c.SlotIdx); c.Key() != want {
		t.Errorf("Key 格式不符: 得 %s, 期望 %s", c.Key(), want)
	}
}
